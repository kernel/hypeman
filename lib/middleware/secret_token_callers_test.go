package middleware

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/kernel/hypeman/lib/accesstoken/accesstokentest"
	"github.com/kernel/hypeman/lib/jwtauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

type peerConn struct {
	net.Conn
	addr net.Addr
}

func (c peerConn) RemoteAddr() net.Addr { return c.addr }

func withPeer(r *http.Request, peer string) *http.Request {
	addr := net.TCPAddrFromAddrPort(netip.MustParseAddrPort(peer))
	return r.WithContext(jwtauth.ConnContext(r.Context(), peerConn{addr: addr}))
}

func secretTokenRequests(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	counts := map[string]int64{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "hypeman_secret_token_requests_total" {
				continue
			}
			for _, point := range m.Data.(metricdata.Sum[int64]).DataPoints {
				kind, _ := point.Attributes.Value("kind")
				source, _ := point.Attributes.Value("source")
				subject, _ := point.Attributes.Value("subject")
				counts[kind.AsString()+"/"+source.AsString()+"/"+subject.AsString()] = point.Value
			}
		}
	}
	return counts
}

func TestSecretSignedTokenCallers(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	server := accesstokentest.NewServer(t)
	verifier, err := jwtauth.NewVerifier(testJWTSecret, nil, provider.Meter("test"))
	require.NoError(t, err)
	callers, err := jwtauth.NewCallers(provider.Meter("test"), jwtauth.CallersConfig{
		GuestNetworks: []netip.Prefix{netip.MustParsePrefix("10.100.0.0/16")},
		Details:       true,
	})
	require.NoError(t, err)
	verifier = verifier.WithAccessTokens(server.Verifier(t)).WithCallers(callers)

	handler := JwtAuth(verifier, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	serve := func(peer, path, token string) int {
		req := withPeer(httptest.NewRequest(http.MethodGet, path, nil), peer)
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr.Code
	}

	user := generateUserToken(t, "metro")
	scoped := generateScopedToken(t, "ci", []string{"instance:read"})
	builder := generateRegistryToken(t, "build1")
	access := server.Token(t, accesstokentest.Claims("federation:ci", "*"), nil)

	require.Equal(t, http.StatusOK, serve("127.0.0.1:5000", "/instances", user))
	require.Equal(t, http.StatusOK, serve("198.51.100.1:5000", "/instances", scoped))
	require.Equal(t, http.StatusOK, serve("198.51.100.1:5000", "/v2/", user), "a user token on the registry is counted once")
	require.Equal(t, http.StatusOK, serve("198.51.100.3:5000", "/v2", user), "bare /v2 is the registry root")
	require.Equal(t, http.StatusOK, serve("10.100.0.5:5000", "/v2/builds/build1/manifests/latest", builder))
	require.Equal(t, http.StatusOK, serve("198.51.100.4:5000", "/v2", builder), "a builder token on bare /v2 is counted once")
	require.Equal(t, http.StatusOK, serve("127.0.0.1:5000", "/instances", access))
	require.Equal(t, http.StatusUnauthorized, serve("127.0.0.1:5000", "/instances", builder), "a rejected token is not counted")

	// The OpenAPI routes authenticate through OapiAuthenticationFunc.
	input := newBearerAuthInput(t, user)
	*input.RequestValidationInput.Request = *withPeer(input.RequestValidationInput.Request, "198.51.100.2:5000")
	require.NoError(t, OapiAuthenticationFunc(verifier, nil)(context.Background(), input))

	rejected := withPeer(httptest.NewRequest(http.MethodGet, "/instances", nil), "198.51.100.2:5000")
	rejected.Header.Set("Authorization", "Bearer "+generateRepoAccessOnlyToken(t))
	rr := httptest.NewRecorder()
	validatedAPI(t, verifier).ServeHTTP(rr, rejected)
	assert.Equal(t, http.StatusUnauthorized, rr.Code, "GET /instances must reject repo_access tokens")

	// A request with a body is authenticated by DropUnauthenticatedBody first,
	// and OapiAuthenticationFunc reuses that result.
	body := DropUnauthenticatedBody(verifier, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		input := newBearerAuthInput(t, user)
		input.RequestValidationInput.Request = r
		require.NoError(t, OapiAuthenticationFunc(verifier, nil)(r.Context(), input))
	}))
	req := withPeer(httptest.NewRequest(http.MethodPost, "/instances", strings.NewReader("{}")), "10.100.0.9:5000")
	req.Header.Set("Authorization", "Bearer "+user)
	body.ServeHTTP(httptest.NewRecorder(), req)

	assert.Equal(t, map[string]int64{
		"api/guest/metro":          1,
		"api/loopback/metro":       1,
		"api/remote/ci":            1,
		"registry/remote/metro":    2,
		"builder/guest/builder-*":  1,
		"builder/remote/builder-*": 1,
		"api/remote/metro":         1,
	}, secretTokenRequests(t, reader))
}

func TestSecretSignedTokenCallersWithoutRecorder(t *testing.T) {
	handler := JwtAuth(newTestVerifier(t, testJWTSecret), nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/instances", nil)
	req.Header.Set("Authorization", "Bearer "+generateUserToken(t, "user"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
}
