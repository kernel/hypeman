package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/accesstoken"
	"github.com/kernel/hypeman/lib/accesstoken/accesstokentest"
	"github.com/kernel/hypeman/lib/jwtauth"
	mw "github.com/kernel/hypeman/lib/middleware"
	"github.com/kernel/hypeman/lib/oapi"
	"github.com/kernel/hypeman/lib/peertls"
	"github.com/kernel/hypeman/lib/peertls/peertlstest"
	"github.com/kernel/hypeman/lib/registry"
	"github.com/kernel/hypeman/lib/registrytoken"
	"github.com/kernel/hypeman/lib/scopes"
	nethttpmiddleware "github.com/oapi-codegen/nethttp-middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func collectAuthModeMetric(t *testing.T, reader *sdkmetric.ManualReader) (string, int64) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "hypeman_auth_mode" {
				continue
			}
			gauge, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok)
			require.Len(t, gauge.DataPoints, 1)
			attr, ok := gauge.DataPoints[0].Attributes.Value("mode")
			require.True(t, ok)
			return attr.AsString(), gauge.DataPoints[0].Value
		}
	}
	t.Fatal("hypeman_auth_mode metric not found")
	return "", 0
}

func TestInitAuthStartupMatrixLogsAndMetric(t *testing.T) {
	authServer := accesstokentest.NewServer(t)

	for _, tc := range []struct {
		name         string
		cfg          *config.Config
		wantMode     jwtauth.AuthMode
		wantHMACKeys int
		wantAuthSrvs int
		wantErr      string
	}{
		{
			name: "secret_only",
			cfg: &config.Config{
				DataDir:   t.TempDir(),
				JwtSecret: "unique-random-primary",
			},
			wantMode:     jwtauth.AuthModeSecretOnly,
			wantHMACKeys: 1,
			wantAuthSrvs: 0,
		},
		{
			name: "oauth_and_secret",
			cfg: &config.Config{
				DataDir:                t.TempDir(),
				JwtSecret:              "unique-random-primary",
				JwtVerificationSecrets: []string{"unique-random-previous"},
				OAuth:                  authServer.Config,
			},
			wantMode:     jwtauth.AuthModeOAuthAndSecret,
			wantHMACKeys: 2,
			wantAuthSrvs: 1,
		},
		{
			name: "oauth_only",
			cfg: &config.Config{
				DataDir: t.TempDir(),
				OAuth:   authServer.Config,
			},
			wantMode:     jwtauth.AuthModeOAuthOnly,
			wantHMACKeys: 0,
			wantAuthSrvs: 1,
		},
		{
			name: "nothing_configured",
			cfg: &config.Config{
				DataDir: t.TempDir(),
			},
			wantErr: "JWT_SECRET must be a unique random value",
		},
		{
			name: "verification_keys_without_primary",
			cfg: &config.Config{
				DataDir:                t.TempDir(),
				JwtVerificationSecrets: []string{"unique-random-previous"},
				OAuth:                  authServer.Config,
			},
			wantErr: "jwt_verification_secrets requires jwt_secret",
		},
		{
			name: "weak_secret_with_oauth",
			cfg: &config.Config{
				DataDir:   t.TempDir(),
				JwtSecret: "dev-secret-change-me",
				OAuth:     authServer.Config,
			},
			wantErr: "JWT_SECRET must be a unique random value",
		},
		{
			name: "invalid_oauth_without_secret",
			cfg: &config.Config{
				DataDir: t.TempDir(),
				OAuth: accesstoken.Config{
					AuthorizationServers: []accesstoken.AuthorizationServer{
						{Issuer: "https://auth.example.test"},
					},
				},
			},
			wantErr: "invalid oauth configuration",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

			verifier, revoked, err := initAuth(tc.cfg, logger, provider.Meter("test"))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, verifier)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, verifier)
			require.NotNil(t, revoked)
			assert.Equal(t, tc.wantMode, verifier.Mode())
			assert.Equal(t, tc.wantHMACKeys, verifier.HMACKeyCount())

			mode, val := collectAuthModeMetric(t, reader)
			assert.Equal(t, string(tc.wantMode), mode)
			assert.Equal(t, int64(1), val)

			// Verify startup log records the effective mode and counts without any secret.
			var foundModeLog bool
			for _, line := range bytes.Split(bytes.TrimSpace(logBuf.Bytes()), []byte("\n")) {
				var entry map[string]any
				require.NoError(t, json.Unmarshal(line, &entry))
				if entry["msg"] == "API authentication mode configured" {
					foundModeLog = true
					assert.Equal(t, string(tc.wantMode), entry["mode"])
					assert.Equal(t, float64(tc.wantHMACKeys), entry["hmac_keys"])
					assert.Equal(t, float64(tc.wantAuthSrvs), entry["authorization_servers"])
				}
			}
			require.True(t, foundModeLog, "startup log must record effective auth mode; got:\n%s", logBuf.String())
			assert.NotContains(t, logBuf.String(), "unique-random-primary")
			assert.NotContains(t, logBuf.String(), "unique-random-previous")
		})
	}
}

func TestInitAuthReflectsEnvOverrideInModeMetricAndLog(t *testing.T) {
	authServer := accesstokentest.NewServer(t)
	jwkJSON, err := json.Marshal(authServer.Config.AuthorizationServers[0].JWKS.Keys[0])
	require.NoError(t, err)

	yamlBody := fmt.Sprintf(`data_dir: %q
oauth:
  audiences:
    - %s
  authorization_servers:
    - issuer: %s
      jwks:
        type: inline
        keys:
          - %s
`, t.TempDir(), accesstokentest.Audience, accesstokentest.Issuer, string(jwkJSON))

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(yamlBody), 0o600))

	t.Setenv("JWT_VERIFICATION_SECRETS", "")
	t.Setenv("JWT_SECRET", "env-supplied-random-secret")

	cfg, err := config.Load(cfgPath)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	require.NoError(t, cfg.ValidateAuth())

	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	verifier, _, err := initAuth(cfg, logger, provider.Meter("test"))
	require.NoError(t, err)
	assert.Equal(t, jwtauth.AuthModeOAuthAndSecret, verifier.Mode())

	mode, val := collectAuthModeMetric(t, reader)
	assert.Equal(t, string(jwtauth.AuthModeOAuthAndSecret), mode)
	assert.Equal(t, int64(1), val)
	assert.Contains(t, logBuf.String(), `"mode":"oauth_and_secret"`)
	assert.NotContains(t, logBuf.String(), "env-supplied-random-secret")
}

func TestOAuthOnlyEnforcedAcrossAllRoutes(t *testing.T) {
	authServer := accesstokentest.NewServer(t)
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	logger := slog.New(slog.DiscardHandler)

	cfg := &config.Config{
		DataDir: t.TempDir(),
		OAuth:   authServer.Config,
	}
	jwtVerifier, revokedTokens, err := initAuth(cfg, logger, provider.Meter("test"))
	require.NoError(t, err)
	require.Equal(t, jwtauth.AuthModeOAuthOnly, jwtVerifier.Mode())
	require.Zero(t, jwtVerifier.HMACKeyCount())

	grants := registrytoken.NewGrantStore()
	registryVerifier := jwtVerifier.WithRegistryGrants(grants)
	tokenHandler := registry.NewTokenHandler(registryVerifier, revokedTokens)

	spec, err := oapi.GetSwagger()
	require.NoError(t, err)
	spec.Servers = nil

	// Mirror cmd/api/main.go's route and middleware wiring for all route classes.
	r := chi.NewRouter()

	r.With(
		mw.InjectLogger(logger),
		mw.JwtAuth(jwtVerifier, revokedTokens),
		scopes.RequireScope(scopes.InstanceWrite),
	).Get("/instances/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	r.With(
		mw.InjectLogger(logger),
		mw.JwtAuth(jwtVerifier, revokedTokens),
		scopes.RequireScope(scopes.InstanceWrite),
	).Get("/instances/{id}/cp", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	r.Route("/v2", func(r chi.Router) {
		r.Use(mw.InjectLogger(logger))
		r.Use(mw.JwtAuth(registryVerifier, revokedTokens))
		r.Get("/token", tokenHandler.ServeHTTP)
		r.HandleFunc("/*", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
	})

	r.Group(func(r chi.Router) {
		r.Use(mw.InjectLogger(logger))
		validatorOptions := &nethttpmiddleware.Options{
			Options: openapi3filter.Options{
				AuthenticationFunc: mw.OapiAuthenticationFunc(jwtVerifier, revokedTokens),
			},
			ErrorHandlerWithOpts: mw.OapiValidationErrorHandler,
		}
		r.Use(mw.DropUnauthenticatedBody(jwtVerifier, revokedTokens))
		r.Use(nethttpmiddleware.OapiRequestValidatorWithOptions(spec, validatorOptions))
		r.Use(scopes.Middleware())
		r.Post("/images", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
		})
		r.Get("/instances/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
	})

	// Construct rejected tokens: secret-signed, empty-key-signed (JWT & at+jwt), alg=none (JWT & at+jwt).
	signHMAC := func(secret string, header map[string]any, extraClaims map[string]any) string {
		claims := jwt.MapClaims{
			"sub":         "legacy-admin",
			"exp":         time.Now().Add(time.Hour).Unix(),
			"permissions": []string{"*", "instance:export"},
		}
		for k, v := range extraClaims {
			claims[k] = v
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		for k, v := range header {
			tok.Header[k] = v
		}
		raw, err := tok.SignedString([]byte(secret))
		require.NoError(t, err)
		return raw
	}
	signNone := func(typ string) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
			"iss":         accesstokentest.Issuer,
			"sub":         "unsigned-admin",
			"client_id":   "client",
			"jti":         "jti-none",
			"aud":         accesstokentest.Audience,
			"iat":         time.Now().Unix(),
			"exp":         time.Now().Add(time.Hour).Unix(),
			"scope":       "* instance:export",
			"permissions": []string{"*", "instance:export"},
		})
		if typ != "" {
			tok.Header["typ"] = typ
		}
		raw, err := tok.SignedString(jwt.UnsafeAllowNoneSignatureType)
		require.NoError(t, err)
		return raw
	}

	secretSigned := signHMAC("former-host-secret", nil, nil)
	formerVerificationSecret := signHMAC("former-verification-secret", nil, nil)
	secretRegistry, err := registrytoken.NewGenerator("former-host-secret").GenerateToken(
		"job-1",
		[]registrytoken.RepoPermission{{Repo: "builds/job-1", Scope: "push"}},
		time.Hour,
	)
	require.NoError(t, err)
	emptyKeyJWT := signHMAC("", nil, nil)
	emptyKeyAccess := signHMAC("", map[string]any{"typ": "at+jwt"}, map[string]any{
		"iss":       accesstokentest.Issuer,
		"client_id": "client",
		"jti":       "jti-empty",
		"aud":       accesstokentest.Audience,
		"iat":       time.Now().Unix(),
		"scope":     "* instance:export",
	})
	singleSpaceKeyJWT := signHMAC(" ", nil, nil)
	singleSpaceKeyAccess := signHMAC(" ", map[string]any{"typ": "at+jwt"}, map[string]any{
		"iss":       accesstokentest.Issuer,
		"client_id": "client",
		"jti":       "jti-space",
		"aud":       accesstokentest.Audience,
		"iat":       time.Now().Unix(),
		"scope":     "* instance:export",
	})
	unsignedJWT := signNone("")
	unsignedAccess := signNone("at+jwt")

	rejectedTokens := []struct {
		name  string
		token string
	}{
		{"secret_signed", secretSigned},
		{"former_verification_secret", formerVerificationSecret},
		{"secret_signed_registry", secretRegistry},
		{"empty_key_jwt", emptyKeyJWT},
		{"empty_key_at_jwt", emptyKeyAccess},
		{"single_space_key_jwt", singleSpaceKeyJWT},
		{"single_space_key_at_jwt", singleSpaceKeyAccess},
		{"alg_none_jwt", unsignedJWT},
		{"alg_none_at_jwt", unsignedAccess},
		{"malformed_opaque", "not-a-jwt"},
		{"malformed_three_part", "a.b.c"},
	}

	// Valid OAuth access tokens with specific scopes.
	apiToken := authServer.Token(t, accesstokentest.Claims("workload:api", "image:write instance:read instance:write"), nil)
	readOnlyToken := authServer.Token(t, accesstokentest.Claims("workload:ro", "image:read instance:read"), nil)
	registryFullToken := authServer.Token(t, accesstokentest.Claims("workload:reg", "image:read image:write image:delete"), nil)
	exportToken := authServer.Token(t, accesstokentest.Claims("workload:transfer", "instance:export"), nil)

	// Process-local builder grant.
	builderGrant := grants.Issue("job-1", []registrytoken.RepoPermission{
		{Repo: "builds/job-1", Scope: "push"},
		{Repo: "cache/global/base", Scope: "pull"},
	}, time.Hour)

	// 1. API (OpenAPI Bearer), streaming (/logs), and upgrade (/exec, /cp) routes.
	for _, ep := range []struct {
		name       string
		method     string
		path       string
		body       string
		wantStatus int
	}{
		{"api_post_images", http.MethodPost, "/images", `{"name":"docker.io/library/alpine:latest"}`, http.StatusCreated},
		{"streaming_logs", http.MethodGet, "/instances/inst-1/logs", "", http.StatusOK},
		{"upgrade_exec", http.MethodGet, "/instances/inst-1/exec", "", http.StatusNoContent},
		{"upgrade_cp", http.MethodGet, "/instances/inst-1/cp", "", http.StatusNoContent},
	} {
		t.Run(ep.name, func(t *testing.T) {
			// Valid OAuth access token is accepted.
			req := httptest.NewRequest(ep.method, ep.path, bytes.NewBufferString(ep.body))
			if ep.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			req.Header.Set("Authorization", "Bearer "+apiToken)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			require.Equal(t, ep.wantStatus, rec.Code, rec.Body.String())

			// Missing credential is rejected with 401.
			req = httptest.NewRequest(ep.method, ep.path, bytes.NewBufferString(ep.body))
			if ep.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec = httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			require.Equal(t, http.StatusUnauthorized, rec.Code, "no credential on %s", ep.name)

			// All non-OAuth tokens and builder grants are rejected with 401.
			for _, bad := range append(rejectedTokens, struct{ name, token string }{"builder_grant", builderGrant}) {
				req := httptest.NewRequest(ep.method, ep.path, bytes.NewBufferString(ep.body))
				if ep.body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				req.Header.Set("Authorization", "Bearer "+bad.token)
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				require.Equal(t, http.StatusUnauthorized, rec.Code, "%s on %s", bad.name, ep.name)
			}
		})
	}

	// 2. Registry routes (/v2/token and /v2/...) with Bearer, Basic username, and Basic password (identitytoken).
	setAuth := func(req *http.Request, mode, tok string) {
		switch mode {
		case "bearer":
			req.Header.Set("Authorization", "Bearer "+tok)
		case "basic_user":
			req.SetBasicAuth(tok, "")
		case "basic_pass":
			req.SetBasicAuth("", tok)
		}
	}

	for _, authMode := range []string{"bearer", "basic_user", "basic_pass"} {
		t.Run("registry_"+authMode, func(t *testing.T) {
			for _, ep := range []struct {
				method, path string
				wantStatus   int
			}{
				{http.MethodGet, "/v2/token?scope=repository:builds/job-1:push,pull", http.StatusOK},
				{http.MethodGet, "/v2/", http.StatusNoContent},
				{http.MethodGet, "/v2/builds/job-1/manifests/latest", http.StatusNoContent},
				{http.MethodPut, "/v2/builds/job-1/manifests/latest", http.StatusNoContent},
				{http.MethodDelete, "/v2/builds/job-1/manifests/latest", http.StatusNoContent},
			} {
				// Valid OAuth access token with image scopes succeeds.
				req := httptest.NewRequest(ep.method, ep.path, nil)
				setAuth(req, authMode, registryFullToken)
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				require.Equal(t, ep.wantStatus, rec.Code, "%s %s %s", authMode, ep.method, ep.path)

				// Missing credential fails with 401 and WWW-Authenticate.
				req = httptest.NewRequest(ep.method, ep.path, nil)
				rec = httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				require.Equal(t, http.StatusUnauthorized, rec.Code, "no credential %s %s", ep.method, ep.path)
				require.NotEmpty(t, rec.Header().Get("WWW-Authenticate"))

				// Every rejected token fails with 401 and WWW-Authenticate.
				for _, bad := range rejectedTokens {
					req := httptest.NewRequest(ep.method, ep.path, nil)
					setAuth(req, authMode, bad.token)
					rec := httptest.NewRecorder()
					r.ServeHTTP(rec, req)
					require.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s %s %s", authMode, bad.name, ep.method, ep.path)
					require.NotEmpty(t, rec.Header().Get("WWW-Authenticate"))
				}
			}

			// OAuth access token missing write scope gets 403 on PUT.
			req := httptest.NewRequest(http.MethodPut, "/v2/builds/job-1/manifests/latest", nil)
			setAuth(req, authMode, readOnlyToken)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			require.Equal(t, http.StatusForbidden, rec.Code)

			// Builder grant still works on /v2/token and allowed registry paths.
			for _, ep := range []struct {
				method, path string
				wantStatus   int
			}{
				{http.MethodGet, "/v2/token?scope=repository:builds/job-1:push,pull", http.StatusOK},
				{http.MethodGet, "/v2/", http.StatusNoContent},
				{http.MethodPut, "/v2/builds/job-1/manifests/latest", http.StatusNoContent},
				{http.MethodGet, "/v2/cache/global/base/manifests/latest", http.StatusNoContent},
				{http.MethodPut, "/v2/cache/global/base/manifests/latest", http.StatusUnauthorized},
				{http.MethodGet, "/v2/builds/other/manifests/latest", http.StatusBadGateway},
			} {
				req := httptest.NewRequest(ep.method, ep.path, nil)
				setAuth(req, authMode, builderGrant)
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				require.Equal(t, ep.wantStatus, rec.Code, "grant %s %s %s", authMode, ep.method, ep.path)
			}
		})
	}

	// 3. Standby export route on real mTLS peering listener (newPeerServer).
	t.Run("standby_export_mtls", func(t *testing.T) {
		certDir := t.TempDir()
		ca := peertlstest.NewCA(t, certDir, "peer-ca")
		srcCert, srcKey := ca.Issue(t, certDir, "source.example.test", 2)
		dstCert, dstKey := ca.Issue(t, certDir, "dest.example.test", 3)
		peers := []string{"*.example.test"}

		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })

		peerSrv := newPeerServer(config.PeeringConfig{
			ListenAddress: ln.Addr().String(),
			CertFile:      srcCert,
			KeyFile:       srcKey,
			CAFile:        ca.File,
			Peers:         peers,
		}, func(r chi.Router) {
			r.Use(mw.InjectLogger(logger))
			r.With(
				mw.JwtAuth(jwtVerifier, revokedTokens),
				scopes.RequireScope(scopes.InstanceExport),
			).Get("/instances/{id}/export", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
		})
		require.NotNil(t, peerSrv)
		go func() { _ = peerSrv.ServeTLS(ln, "", "") }()
		t.Cleanup(func() { _ = peerSrv.Close() })

		dstCreds, err := peertls.Load(dstCert, dstKey, ca.File, peers)
		require.NoError(t, err)
		transport := &http.Transport{
			TLSClientConfig: dstCreds.ClientConfig(),
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
			},
		}
		t.Cleanup(transport.CloseIdleConnections)
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		exportURL := "https://source.example.test/instances/inst-1/export"

		// Valid OAuth access token with instance:export succeeds over mTLS.
		req, err := http.NewRequest(http.MethodGet, exportURL, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+exportToken)
		resp, err := client.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		// Without a peer client certificate, TLS rejects the connection even with a valid token.
		caPEM, err := os.ReadFile(ca.File)
		require.NoError(t, err)
		roots := x509.NewCertPool()
		require.True(t, roots.AppendCertsFromPEM(caPEM))
		noCertTransport := &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "source.example.test"},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
			},
		}
		t.Cleanup(noCertTransport.CloseIdleConnections)
		noCertClient := &http.Client{Transport: noCertTransport, Timeout: 5 * time.Second}
		req, err = http.NewRequest(http.MethodGet, exportURL, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+exportToken)
		_, err = noCertClient.Do(req)
		require.Error(t, err, "peering listener must reject a client without a peer certificate")

		// Missing Authorization header over mTLS is rejected with 401.
		req, err = http.NewRequest(http.MethodGet, exportURL, nil)
		require.NoError(t, err)
		resp, err = client.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode)

		// Valid OAuth access token without instance:export is forbidden (403).
		req, err = http.NewRequest(http.MethodGet, exportURL, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+apiToken)
		resp, err = client.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, http.StatusForbidden, resp.StatusCode)

		// Every non-OAuth token and builder grant is rejected with 401 over mTLS.
		for _, bad := range append(rejectedTokens, struct{ name, token string }{"builder_grant", builderGrant}) {
			req, err := http.NewRequest(http.MethodGet, exportURL, nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+bad.token)
			resp, err := client.Do(req)
			require.NoError(t, err)
			resp.Body.Close()
			require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "standby export must reject %s", bad.name)
		}
	})
}
