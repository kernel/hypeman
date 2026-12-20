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
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// TestSecretHostBehaviorUnchanged uses only the pre-existing exported API
// (NewVerifier, WithAccessTokens, WithRegistryGrants, ParseWithClaims,
// SecretSigned, IsAccessToken) so it compiles and passes identically on main
// and verifies that hosts with jwt_secret keep the same accepted tokens,
// rejections, and metrics.
func TestSecretHostBehaviorUnchanged(t *testing.T) {
	const (
		primary  = "host-primary-secret-value"
		fallback = "host-previous-secret-value"
	)

	signHS256 := func(secret string, header map[string]any) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": "operator",
			"exp": time.Now().Add(time.Hour).Unix(),
		})
		for k, v := range header {
			tok.Header[k] = v
		}
		raw, err := tok.SignedString([]byte(secret))
		require.NoError(t, err)
		return raw
	}

	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"sub": "operator",
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)

	server := accesstokentest.NewServer(t)
	validAccess := server.Token(t, accesstokentest.Claims("workload:ci", "instance:read"), nil)
	primaryTok := signHS256(primary, nil)
	fallbackTok := signHS256(fallback, nil)
	unknownTok := signHS256("other-secret", nil)
	emptyKeyTok := signHS256("", nil)
	spaceKeyTok := signHS256(" ", nil)
	hmacTypedAccess := signHS256(primary, map[string]any{"typ": "at+jwt"})

	grants := registrytoken.NewGrantStore()
	grant := grants.Issue("job-1", []registrytoken.RepoPermission{{Repo: "builds/job-1", Scope: "push"}}, time.Hour)

	collectValidations := func(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
		t.Helper()
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		require.Len(t, rm.ScopeMetrics, 1)
		require.Len(t, rm.ScopeMetrics[0].Metrics, 1)
		m := rm.ScopeMetrics[0].Metrics[0]
		require.Equal(t, "hypeman_jwt_validations_total", m.Name)
		out := map[string]int64{}
		for _, p := range m.Data.(metricdata.Sum[int64]).DataPoints {
			role, ok := p.Attributes.Value("key_role")
			require.True(t, ok)
			out[role.AsString()] = p.Value
		}
		return out
	}

	t.Run("secret only", func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })

		v, err := NewVerifier(primary, []string{fallback}, provider.Meter("test"))
		require.NoError(t, err)
		v = v.WithRegistryGrants(grants)

		assert.False(t, v.IsAccessToken(validAccess))

		for _, tok := range []string{primaryTok, fallbackTok} {
			claims := jwt.MapClaims{}
			parsed, err := v.ParseWithClaims(context.Background(), tok, claims)
			require.NoError(t, err)
			assert.True(t, SecretSigned(parsed))
			assert.Equal(t, "operator", claims["sub"])
		}

		for _, bad := range []string{validAccess, unknownTok, emptyKeyTok, spaceKeyTok, unsigned, "not-a-jwt", "", grant} {
			_, err := v.ParseWithClaims(context.Background(), bad, jwt.MapClaims{})
			require.Error(t, err)
		}

		assert.Equal(t, map[string]int64{"primary": 1, "fallback": 1}, collectValidations(t, reader))
	})

	t.Run("secret and oauth", func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })

		base, err := NewVerifier(primary, []string{fallback}, provider.Meter("test"))
		require.NoError(t, err)
		v := base.WithAccessTokens(server.Verifier(t)).WithRegistryGrants(grants)

		assert.True(t, v.IsAccessToken(validAccess))

		for _, tok := range []string{primaryTok, fallbackTok} {
			claims := jwt.MapClaims{}
			parsed, err := v.ParseWithClaims(context.Background(), tok, claims)
			require.NoError(t, err)
			assert.True(t, SecretSigned(parsed))
			assert.Equal(t, "operator", claims["sub"])
		}

		accessClaims := jwt.MapClaims{}
		parsed, err := v.ParseWithClaims(context.Background(), validAccess, accessClaims)
		require.NoError(t, err)
		assert.False(t, SecretSigned(parsed))
		assert.Equal(t, "workload:ci", accessClaims["sub"])
		assert.Equal(t, []any{"instance:read"}, accessClaims["permissions"])

		_, err = v.ParseWithClaims(context.Background(), hmacTypedAccess, jwt.MapClaims{})
		require.ErrorIs(t, err, accesstoken.ErrToken)

		for _, bad := range []string{unknownTok, emptyKeyTok, spaceKeyTok, unsigned, "not-a-jwt", "", grant} {
			_, err := v.ParseWithClaims(context.Background(), bad, jwt.MapClaims{})
			require.Error(t, err)
		}

		assert.Equal(t, map[string]int64{
			"primary":              1,
			"fallback":             1,
			"authorization_server": 1,
		}, collectValidations(t, reader))
	})
}
