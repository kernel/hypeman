package registry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/kernel/hypeman/lib/jwtauth"
	"github.com/kernel/hypeman/lib/tokenrevocation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

const testJWTSecret = "test-secret-key"

// generateRegistryToken creates a registry token with the given repos and scope
func generateRegistryToken(t *testing.T, buildID string, repos []string, scope string, ttl time.Duration) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":      "builder-" + buildID,
		"iat":      time.Now().Unix(),
		"exp":      time.Now().Add(ttl).Unix(),
		"iss":      "hypeman",
		"build_id": buildID,
		"repos":    repos,
		"scope":    scope,
	})
	tokenString, err := token.SignedString([]byte(testJWTSecret))
	require.NoError(t, err)
	return tokenString
}

func TestTokenHandler_BasicAuth(t *testing.T) {
	handler := NewTokenHandler(newTestVerifier(t, testJWTSecret), nil)

	t.Run("valid basic auth returns token", func(t *testing.T) {
		registryToken := generateRegistryToken(t, "build-123", []string{"builds/build-123"}, "push", time.Hour)
		basicAuth := base64.StdEncoding.EncodeToString([]byte(registryToken + ":"))

		req := httptest.NewRequest(http.MethodGet, "/v2/token?scope=repository:builds/build-123:push", nil)
		req.Header.Set("Authorization", "Basic "+basicAuth)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)

		var resp TokenResponse
		err := json.NewDecoder(rr.Body).Decode(&resp)
		require.NoError(t, err)
		assert.NotEmpty(t, resp.Token)
		assert.NotEmpty(t, resp.AccessToken)
	})

	t.Run("invalid basic auth returns 401", func(t *testing.T) {
		basicAuth := base64.StdEncoding.EncodeToString([]byte("invalid-token:"))

		req := httptest.NewRequest(http.MethodGet, "/v2/token?scope=repository:builds/build-123:push", nil)
		req.Header.Set("Authorization", "Basic "+basicAuth)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code)
	})
}

func TestTokenHandler_BearerAuth(t *testing.T) {
	handler := NewTokenHandler(newTestVerifier(t, testJWTSecret), nil)

	t.Run("valid bearer auth returns token", func(t *testing.T) {
		registryToken := generateRegistryToken(t, "build-456", []string{"builds/build-456"}, "push", time.Hour)

		req := httptest.NewRequest(http.MethodGet, "/v2/token?scope=repository:builds/build-456:push", nil)
		req.Header.Set("Authorization", "Bearer "+registryToken)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)

		var resp TokenResponse
		err := json.NewDecoder(rr.Body).Decode(&resp)
		require.NoError(t, err)
		assert.NotEmpty(t, resp.Token)
	})
}

func TestTokenHandler_ScopeValidation(t *testing.T) {
	handler := NewTokenHandler(newTestVerifier(t, testJWTSecret), nil)

	t.Run("scope not in token still returns token for mirror fallback", func(t *testing.T) {
		// Token allows builds/build-123, but request is for builds/other.
		// Token endpoint returns 200 anyway — access control is enforced
		// at the middleware layer. This enables BuildKit mirror fallback.
		registryToken := generateRegistryToken(t, "build-123", []string{"builds/build-123"}, "push", time.Hour)
		basicAuth := base64.StdEncoding.EncodeToString([]byte(registryToken + ":"))

		req := httptest.NewRequest(http.MethodGet, "/v2/token?scope=repository:builds/other:push", nil)
		req.Header.Set("Authorization", "Basic "+basicAuth)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
	})

	t.Run("push action with pull-only token still returns token for mirror fallback", func(t *testing.T) {
		// Token only has pull scope but requests push.
		// Token endpoint returns 200 anyway — access control is enforced
		// at the middleware layer.
		registryToken := generateRegistryToken(t, "build-123", []string{"builds/build-123"}, "pull", time.Hour)
		basicAuth := base64.StdEncoding.EncodeToString([]byte(registryToken + ":"))

		req := httptest.NewRequest(http.MethodGet, "/v2/token?scope=repository:builds/build-123:push", nil)
		req.Header.Set("Authorization", "Basic "+basicAuth)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
	})

	t.Run("pull action with push token is allowed", func(t *testing.T) {
		// Push scope includes pull
		registryToken := generateRegistryToken(t, "build-123", []string{"builds/build-123"}, "push", time.Hour)
		basicAuth := base64.StdEncoding.EncodeToString([]byte(registryToken + ":"))

		req := httptest.NewRequest(http.MethodGet, "/v2/token?scope=repository:builds/build-123:pull", nil)
		req.Header.Set("Authorization", "Basic "+basicAuth)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
	})
}

func TestTokenHandler_NoAuth(t *testing.T) {
	handler := NewTokenHandler(newTestVerifier(t, testJWTSecret), nil)

	t.Run("no auth returns 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v2/token?scope=repository:builds/build-123:push", nil)
		req.RemoteAddr = "10.102.0.5:12345"

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code)
	})

	t.Run("no auth returns WWW-Authenticate header for Basic auth challenge", func(t *testing.T) {
		// This test verifies that anonymous token requests get a proper auth challenge.
		// BuildKit needs this header to know it should retry with credentials.
		req := httptest.NewRequest(http.MethodGet, "/v2/token?scope=repository:cache/org-123:pull", nil)
		req.RemoteAddr = "172.30.0.5:12345"

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code)

		// Verify WWW-Authenticate header is present and correct
		wwwAuth := rr.Header().Get("WWW-Authenticate")
		assert.NotEmpty(t, wwwAuth, "WWW-Authenticate header should be present on 401")
		assert.Contains(t, wwwAuth, "Basic", "should challenge with Basic auth")
		assert.Contains(t, wwwAuth, `realm="hypeman"`, "should include realm")
	})
}

func TestTokenHandler_ExpiredToken(t *testing.T) {
	handler := NewTokenHandler(newTestVerifier(t, testJWTSecret), nil)

	t.Run("expired token returns 401", func(t *testing.T) {
		expiredToken := generateRegistryToken(t, "build-123", []string{"builds/build-123"}, "push", -time.Hour)
		basicAuth := base64.StdEncoding.EncodeToString([]byte(expiredToken + ":"))

		req := httptest.NewRequest(http.MethodGet, "/v2/token?scope=repository:builds/build-123:push", nil)
		req.Header.Set("Authorization", "Basic "+basicAuth)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code)
	})
}

func TestTokenHandler_RevokedToken(t *testing.T) {
	revokedToken := generateRegistryToken(t, "build-123", []string{"builds/build-123"}, "push", time.Hour)
	revoked, err := tokenrevocation.New([]string{tokenrevocation.Hash(revokedToken)})
	require.NoError(t, err)
	handler := NewTokenHandler(newTestVerifier(t, testJWTSecret), revoked)

	req := httptest.NewRequest(http.MethodGet, "/v2/token?scope=repository:builds/build-123:push", nil)
	req.Header.Set("Authorization", "Bearer "+revokedToken)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusUnauthorized, rr.Code)
}

func TestParseScope(t *testing.T) {
	tests := []struct {
		scope           string
		expectedRepo    string
		expectedActions []string
	}{
		{
			scope:           "repository:builds/abc123:push",
			expectedRepo:    "builds/abc123",
			expectedActions: []string{"push"},
		},
		{
			scope:           "repository:builds/abc123:push,pull",
			expectedRepo:    "builds/abc123",
			expectedActions: []string{"push", "pull"},
		},
		{
			scope:           "repository:myimage:pull",
			expectedRepo:    "myimage",
			expectedActions: []string{"pull"},
		},
		{
			scope:           "invalid",
			expectedRepo:    "",
			expectedActions: nil,
		},
		{
			scope:           "",
			expectedRepo:    "",
			expectedActions: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.scope, func(t *testing.T) {
			repo, actions := parseScope(tt.scope)
			assert.Equal(t, tt.expectedRepo, repo)
			assert.Equal(t, tt.expectedActions, actions)
		})
	}
}

func TestTokenHandler_RejectsEmptySecret(t *testing.T) {
	forged, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "attacker",
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(""))
	require.NoError(t, err)

	handler := NewTokenHandler(&jwtauth.Verifier{}, nil)
	_, _, err = handler.validateJWT(context.Background(), forged)
	assert.Error(t, err)
}

func TestTokenHandler_RecordsSecretSignedCallers(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	verifier, err := jwtauth.NewVerifier(testJWTSecret, nil, provider.Meter("test"))
	require.NoError(t, err)
	callers, err := jwtauth.NewCallers(provider.Meter("test"), jwtauth.CallersConfig{Details: true})
	require.NoError(t, err)
	handler := NewTokenHandler(verifier.WithCallers(callers), nil)

	user, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "ci", "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(testJWTSecret))
	require.NoError(t, err)
	repoAccessOnly, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":         "pusher",
		"exp":         time.Now().Add(time.Hour).Unix(),
		"repo_access": []map[string]string{{"repo": "builds/build-789", "scope": "pull"}},
	}).SignedString([]byte(testJWTSecret))
	require.NoError(t, err)
	for _, token := range []string{
		generateRegistryToken(t, "build-123", []string{"builds/build-123"}, "push", time.Hour),
		repoAccessOnly,
		user,
		// A build_id with no repository list is not a registry-scoped token.
		generateRegistryToken(t, "build-456", nil, "", time.Hour),
		"not-a-token",
	} {
		req := httptest.NewRequest(http.MethodGet, "/v2/token", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}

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
				subject, _ := point.Attributes.Value("subject")
				counts[kind.AsString()+"/"+subject.AsString()] = point.Value
			}
		}
	}
	assert.Equal(t, map[string]int64{"builder/builder-*": 1, "builder/pusher": 1, "registry/ci": 1, "registry/builder-*": 1}, counts)
}
