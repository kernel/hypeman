package jwtauth

import (
	"context"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/kernel/hypeman/lib/accesstoken"
	"github.com/kernel/hypeman/lib/accesstoken/accesstokentest"
	"github.com/kernel/hypeman/lib/registrytoken"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestNewVerifierWithConfigMatrix(t *testing.T) {
	server := accesstokentest.NewServer(t)
	enabledOAuth := server.Verifier(t)
	disabledOAuth, err := accesstoken.New(accesstoken.Config{}, nil, nil)
	require.NoError(t, err)
	meter := noop.NewMeterProvider().Meter("test")

	t.Run("secret only", func(t *testing.T) {
		v, err := NewVerifierWithConfig(VerifierConfig{
			SigningSecret: "unique-random-primary",
		}, meter)
		require.NoError(t, err)
		assert.Equal(t, AuthModeSecretOnly, v.Mode())
		assert.Equal(t, 1, v.HMACKeyCount())
	})

	t.Run("secret with verification keys", func(t *testing.T) {
		v, err := NewVerifierWithConfig(VerifierConfig{
			SigningSecret:       "unique-random-primary",
			VerificationSecrets: []string{"unique-random-previous"},
		}, meter)
		require.NoError(t, err)
		assert.Equal(t, AuthModeSecretOnly, v.Mode())
		assert.Equal(t, 2, v.HMACKeyCount())
	})

	t.Run("oauth and secret", func(t *testing.T) {
		v, err := NewVerifierWithConfig(VerifierConfig{
			SigningSecret: "unique-random-primary",
			AccessTokens:  enabledOAuth,
		}, meter)
		require.NoError(t, err)
		assert.Equal(t, AuthModeOAuthAndSecret, v.Mode())
		assert.Equal(t, 1, v.HMACKeyCount())
	})

	t.Run("oauth only", func(t *testing.T) {
		v, err := NewVerifierWithConfig(VerifierConfig{
			AccessTokens: enabledOAuth,
		}, meter)
		require.NoError(t, err)
		assert.Equal(t, AuthModeOAuthOnly, v.Mode())
		assert.Equal(t, 0, v.HMACKeyCount())
	})

	for _, tc := range []struct {
		name string
		cfg  VerifierConfig
		want string
	}{
		{
			name: "nothing configured",
			cfg:  VerifierConfig{},
			want: "JWT_SECRET must be a unique random value",
		},
		{
			name: "disabled oauth without secret",
			cfg:  VerifierConfig{AccessTokens: disabledOAuth},
			want: "JWT_SECRET must be a unique random value",
		},
		{
			name: "verification keys without primary and no oauth",
			cfg:  VerifierConfig{VerificationSecrets: []string{"unique-random-old"}},
			want: "jwt_verification_secrets requires jwt_secret",
		},
		{
			name: "verification keys without primary with oauth",
			cfg:  VerifierConfig{VerificationSecrets: []string{"unique-random-old"}, AccessTokens: enabledOAuth},
			want: "jwt_verification_secrets requires jwt_secret",
		},
		{
			name: "weak verification key without primary",
			cfg:  VerifierConfig{VerificationSecrets: []string{"dev-secret-change-me"}, AccessTokens: enabledOAuth},
			want: "entry 0",
		},
		{
			name: "weak primary secret without oauth",
			cfg:  VerifierConfig{SigningSecret: "dev-secret-change-me"},
			want: "JWT_SECRET must be a unique random value",
		},
		{
			name: "weak primary secret with oauth",
			cfg:  VerifierConfig{SigningSecret: "dev-secret-change-me", AccessTokens: enabledOAuth},
			want: "JWT_SECRET must be a unique random value",
		},
		{
			name: "whitespace primary secret with oauth",
			cfg:  VerifierConfig{SigningSecret: "   ", AccessTokens: enabledOAuth},
			want: "JWT_SECRET must be a unique random value",
		},
		{
			name: "single-space primary secret with oauth",
			cfg:  VerifierConfig{SigningSecret: " ", AccessTokens: enabledOAuth},
			want: "JWT_SECRET must be a unique random value",
		},
		{
			name: "single-space verification secret with primary",
			cfg:  VerifierConfig{SigningSecret: "unique-random-primary", VerificationSecrets: []string{" "}},
			want: "entry 0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := NewVerifierWithConfig(tc.cfg, meter)
			require.Nil(t, v)
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "unique-random-old")
			assert.NotContains(t, err.Error(), "dev-secret-change-me")
		})
	}
}

func TestOAuthOnlyRejectsNonAccessTokens(t *testing.T) {
	server := accesstokentest.NewServer(t)
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })

	verifier, err := NewVerifierWithConfig(VerifierConfig{
		AccessTokens: server.Verifier(t),
	}, provider.Meter("test"))
	require.NoError(t, err)
	require.Equal(t, AuthModeOAuthOnly, verifier.Mode())
	require.Zero(t, verifier.HMACKeyCount())

	// Valid authorization-server access token is accepted.
	accessClaims := accesstokentest.Claims("workload:ci", "instance:read image:read")
	accessToken := server.Token(t, accessClaims, nil)
	got := jwt.MapClaims{}
	parsed, err := verifier.ParseWithClaims(context.Background(), accessToken, got)
	require.NoError(t, err)
	require.True(t, parsed.Valid)
	assert.False(t, SecretSigned(parsed))
	assert.Equal(t, "workload:ci", got["sub"])
	assert.Equal(t, []any{"instance:read", "image:read"}, got["permissions"])

	// Secret-signed HMAC tokens (HS256, HS384, HS512) are rejected.
	for _, method := range []*jwt.SigningMethodHMAC{jwt.SigningMethodHS256, jwt.SigningMethodHS384, jwt.SigningMethodHS512} {
		tok, err := jwt.NewWithClaims(method, jwt.MapClaims{
			"sub": "admin",
			"exp": time.Now().Add(time.Hour).Unix(),
		}).SignedString([]byte("some-secret"))
		require.NoError(t, err)
		_, err = verifier.ParseWithClaims(context.Background(), tok, jwt.MapClaims{})
		require.ErrorContains(t, err, "JWT secret not configured")
	}

	// Empty-key and single-space-key HMAC tokens are rejected (both regular JWT and typ=at+jwt).
	for _, key := range []string{"", " "} {
		tokJWT := hmacToken(t, key, nil)
		_, err = verifier.ParseWithClaims(context.Background(), tokJWT, jwt.MapClaims{})
		require.ErrorContains(t, err, "JWT secret not configured")

		tokAccess := hmacToken(t, key, map[string]any{"typ": "at+jwt"})
		_, err = verifier.ParseWithClaims(context.Background(), tokAccess, jwt.MapClaims{})
		require.ErrorIs(t, err, accesstoken.ErrToken)
	}

	// Malformed and empty tokens are rejected.
	for _, raw := range []string{"", "not-a-jwt", "a.b.c"} {
		_, err = verifier.ParseWithClaims(context.Background(), raw, jwt.MapClaims{})
		require.ErrorContains(t, err, "JWT secret not configured")
	}

	// Unsigned alg=none tokens are rejected (both regular JWT and typ=at+jwt).
	unsignedJWT, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"sub": "admin",
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)
	_, err = verifier.ParseWithClaims(context.Background(), unsignedJWT, jwt.MapClaims{})
	require.ErrorContains(t, err, "JWT secret not configured")

	unsignedAccessTok := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"iss":       accesstokentest.Issuer,
		"sub":       "admin",
		"client_id": "client",
		"jti":       "jti-none",
		"aud":       accesstokentest.Audience,
		"iat":       time.Now().Unix(),
		"exp":       time.Now().Add(time.Hour).Unix(),
		"scope":     "instance:read",
	})
	unsignedAccessTok.Header["typ"] = "at+jwt"
	unsignedAccess, err := unsignedAccessTok.SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)
	_, err = verifier.ParseWithClaims(context.Background(), unsignedAccess, jwt.MapClaims{})
	require.ErrorIs(t, err, accesstoken.ErrToken)

	// Builder grant tokens are rejected on ParseWithClaims.
	grants := registrytoken.NewGrantStore()
	grant := grants.Issue("job-1", []registrytoken.RepoPermission{{Repo: "builds/job-1", Scope: "push"}}, time.Hour)
	_, err = verifier.WithRegistryGrants(grants).ParseWithClaims(context.Background(), grant, jwt.MapClaims{})
	require.ErrorContains(t, err, "not a JWT")

	// Only authorization_server validation was counted; zero primary/fallback validations.
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 1)
	m := rm.ScopeMetrics[0].Metrics[0]
	assert.Equal(t, "hypeman_jwt_validations_total", m.Name)
	sum := m.Data.(metricdata.Sum[int64])
	require.Len(t, sum.DataPoints, 1)
	role, ok := sum.DataPoints[0].Attributes.Value("key_role")
	require.True(t, ok)
	assert.Equal(t, "authorization_server", role.AsString())
	assert.Equal(t, int64(1), sum.DataPoints[0].Value)
}

func TestRegisterModeMetric(t *testing.T) {
	server := accesstokentest.NewServer(t)

	for _, tc := range []struct {
		name     string
		cfg      VerifierConfig
		wantMode AuthMode
	}{
		{
			name:     "secret_only",
			cfg:      VerifierConfig{SigningSecret: "unique-random-primary"},
			wantMode: AuthModeSecretOnly,
		},
		{
			name:     "oauth_and_secret",
			cfg:      VerifierConfig{SigningSecret: "unique-random-primary", AccessTokens: server.Verifier(t)},
			wantMode: AuthModeOAuthAndSecret,
		},
		{
			name:     "oauth_only",
			cfg:      VerifierConfig{AccessTokens: server.Verifier(t)},
			wantMode: AuthModeOAuthOnly,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
			meter := provider.Meter("test")

			v, err := NewVerifierWithConfig(tc.cfg, meter)
			require.NoError(t, err)
			require.Equal(t, tc.wantMode, v.Mode())
			require.NoError(t, v.RegisterModeMetric(meter))

			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(context.Background(), &rm))
			var found bool
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					if m.Name != "hypeman_auth_mode" {
						continue
					}
					found = true
					gauge, ok := m.Data.(metricdata.Gauge[int64])
					require.True(t, ok)
					require.Len(t, gauge.DataPoints, 1)
					assert.Equal(t, int64(1), gauge.DataPoints[0].Value)
					assert.Equal(t, 1, gauge.DataPoints[0].Attributes.Len())
					modeAttr, ok := gauge.DataPoints[0].Attributes.Value("mode")
					require.True(t, ok)
					assert.Equal(t, string(tc.wantMode), modeAttr.AsString())
				}
			}
			require.True(t, found, "hypeman_auth_mode gauge must be exported")
		})
	}
}
