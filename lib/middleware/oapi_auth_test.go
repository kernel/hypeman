package middleware

import (
	"bytes"
	"context"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/golang-jwt/jwt/v5"
	"github.com/kernel/hypeman/lib/accesstoken/accesstokentest"
	"github.com/kernel/hypeman/lib/jwtauth"
	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/oapi"
	"github.com/kernel/hypeman/lib/scopes"
	"github.com/kernel/hypeman/lib/tokenrevocation"
	nethttpmiddleware "github.com/oapi-codegen/nethttp-middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testJWTSecret = "test-secret-key-for-testing"

// generateUserToken creates a valid user JWT token
func generateUserToken(t *testing.T, userID string) string {
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": userID,
		"iat": time.Now().Unix(),
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	tokenString, err := token.SignedString([]byte(testJWTSecret))
	require.NoError(t, err)
	return tokenString
}

// generateRegistryToken creates a registry token (like those given to builder VMs)
func generateRegistryToken(t *testing.T, buildID string) string {
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":      "builder-" + buildID,
		"iat":      time.Now().Unix(),
		"exp":      time.Now().Add(time.Hour).Unix(),
		"iss":      "hypeman",
		"build_id": buildID,
		"repos":    []string{"builds/" + buildID},
		"scope":    "push",
	})
	tokenString, err := token.SignedString([]byte(testJWTSecret))
	require.NoError(t, err)
	return tokenString
}

// generateRepoAccessOnlyToken creates a secret-signed token carrying only
// repo_access (no build_id, no builder- subject, no legacy repos/scope).
func generateRepoAccessOnlyToken(t *testing.T, sub string, repoAccess any) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":         sub,
		"iat":         time.Now().Unix(),
		"exp":         time.Now().Add(time.Hour).Unix(),
		"repo_access": repoAccess,
	})
	tokenString, err := token.SignedString([]byte(testJWTSecret))
	require.NoError(t, err)
	return tokenString
}

func TestJwtAuth_RejectsRegistryTokens(t *testing.T) {
	// Create a simple handler that returns 200 if auth passes
	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// Wrap with JwtAuth middleware
	handler := JwtAuth(newTestVerifier(t, testJWTSecret), nil)(nextHandler)

	t.Run("valid user token is accepted", func(t *testing.T) {
		userToken := generateUserToken(t, "user-123")

		req := httptest.NewRequest(http.MethodGet, "/instances", nil)
		req.Header.Set("Authorization", "Bearer "+userToken)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code, "user token should be accepted")
	})

	t.Run("registry token with repos claim is rejected", func(t *testing.T) {
		registryToken := generateRegistryToken(t, "build-abc123")

		req := httptest.NewRequest(http.MethodGet, "/instances", nil)
		req.Header.Set("Authorization", "Bearer "+registryToken)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code, "registry token should be rejected")
		assert.Contains(t, rr.Body.String(), "invalid token type")
	})

	t.Run("token with only builder- prefix is rejected", func(t *testing.T) {
		// A token that has builder- prefix but no other registry claims
		// This could be crafted by an attacker who knows the pattern
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": "builder-malicious-build",
			"iat": time.Now().Unix(),
			"exp": time.Now().Add(time.Hour).Unix(),
		})
		tokenString, err := token.SignedString([]byte(testJWTSecret))
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/instances", nil)
		req.Header.Set("Authorization", "Bearer "+tokenString)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code, "builder- prefix token should be rejected")
		assert.Contains(t, rr.Body.String(), "invalid token type")
	})

	t.Run("token with scope claim is rejected", func(t *testing.T) {
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub":   "some-user",
			"iat":   time.Now().Unix(),
			"exp":   time.Now().Add(time.Hour).Unix(),
			"scope": "push",
		})
		tokenString, err := token.SignedString([]byte(testJWTSecret))
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/instances", nil)
		req.Header.Set("Authorization", "Bearer "+tokenString)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code, "token with scope claim should be rejected")
	})

	t.Run("token with build_id claim is rejected", func(t *testing.T) {
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub":      "some-user",
			"iat":      time.Now().Unix(),
			"exp":      time.Now().Add(time.Hour).Unix(),
			"build_id": "some-build",
		})
		tokenString, err := token.SignedString([]byte(testJWTSecret))
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/instances", nil)
		req.Header.Set("Authorization", "Bearer "+tokenString)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code, "token with build_id claim should be rejected")
	})

	t.Run("token with only repo_access claim is rejected as a user token", func(t *testing.T) {
		verifier := newTestVerifier(t, testJWTSecret)
		oapiHandler := validatedAPI(t, verifier)
		pullOnly := generateRepoAccessOnlyToken(t, "some-user", []RepoPermission{{Repo: "builds/b1", Scope: "pull"}})
		emptyAccess := generateRepoAccessOnlyToken(t, "some-user", []RepoPermission{})
		malformedAccess := generateRepoAccessOnlyToken(t, "some-user", "not-a-list")

		// OpenAPI routes (GET without body and POST with body through DropUnauthenticatedBody).
		for name, tokenString := range map[string]string{
			"nonempty":  pullOnly,
			"empty":     emptyAccess,
			"malformed": malformedAccess,
		} {
			req := httptest.NewRequest(http.MethodGet, "/instances", nil)
			req.Header.Set("Authorization", "Bearer "+tokenString)
			rr := httptest.NewRecorder()
			oapiHandler.ServeHTTP(rr, req)
			assert.Equal(t, http.StatusUnauthorized, rr.Code, "OpenAPI GET /instances (%s)", name)
			assert.Contains(t, rr.Body.String(), "invalid token type", "OpenAPI GET /instances (%s)", name)

			postReq := httptest.NewRequest(http.MethodPost, "/volumes", strings.NewReader(`{"name":"v1","size_gb":1}`))
			postReq.Header.Set("Content-Type", "application/json")
			postReq.Header.Set("Authorization", "Bearer "+tokenString)
			postRR := httptest.NewRecorder()
			oapiHandler.ServeHTTP(postRR, postReq)
			assert.Equal(t, http.StatusUnauthorized, postRR.Code, "OpenAPI POST /volumes (%s)", name)
			assert.Contains(t, postRR.Body.String(), "invalid token type", "OpenAPI POST /volumes (%s)", name)
		}

		// exec and cp routes authenticate through JwtAuth.
		for _, path := range []string{"/instances/inst-1/exec", "/instances/inst-1/cp"} {
			for name, tokenString := range map[string]string{
				"nonempty":  pullOnly,
				"empty":     emptyAccess,
				"malformed": malformedAccess,
			} {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Header.Set("Authorization", "Bearer "+tokenString)
				rr := httptest.NewRecorder()
				handler.ServeHTTP(rr, req)
				assert.Equal(t, http.StatusUnauthorized, rr.Code, "%s (%s)", path, name)
				assert.Contains(t, rr.Body.String(), "invalid token type", "%s (%s)", path, name)
			}
		}

		// Registry paths: must not fall back to user-token authentication.
		for _, tc := range []struct {
			name, method, path, token string
			want                      int
		}{
			{"write to disallowed repo", http.MethodPut, "/v2/other-repo/manifests/latest", pullOnly, http.StatusUnauthorized},
			{"delete disallowed repo", http.MethodDelete, "/v2/other-repo/manifests/latest", pullOnly, http.StatusUnauthorized},
			{"write with pull-only repo_access", http.MethodPut, "/v2/builds/b1/manifests/latest", pullOnly, http.StatusUnauthorized},
			{"read with empty repo_access", http.MethodGet, "/v2/test-image/manifests/latest", emptyAccess, http.StatusUnauthorized},
			{"write with empty repo_access", http.MethodPut, "/v2/test-image/manifests/latest", emptyAccess, http.StatusUnauthorized},
			{"read with malformed repo_access", http.MethodGet, "/v2/test-image/manifests/latest", malformedAccess, http.StatusUnauthorized},
			{"allowed read still works as registry token", http.MethodGet, "/v2/builds/b1/manifests/latest", pullOnly, http.StatusOK},
		} {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			assert.Equal(t, tc.want, rr.Code, tc.name)
			if tc.want == http.StatusUnauthorized {
				assert.Contains(t, rr.Header().Get("WWW-Authenticate"), "/v2/token", tc.name)
			}
		}
	})
}

func TestExtractRepoFromPath(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		expected string
	}{
		// Simple repository names
		{
			name:     "simple repo with manifests",
			path:     "/v2/test-alpine/manifests/latest",
			expected: "test-alpine",
		},
		{
			name:     "simple repo with blobs",
			path:     "/v2/test-alpine/blobs/sha256:abc123",
			expected: "test-alpine",
		},
		{
			name:     "simple repo with uploads",
			path:     "/v2/test-alpine/blobs/uploads/uuid-here",
			expected: "test-alpine",
		},

		// Nested repository names (like builds/abc123)
		{
			name:     "nested repo with manifests",
			path:     "/v2/builds/abc123/manifests/latest",
			expected: "builds/abc123",
		},
		{
			name:     "nested repo with blobs",
			path:     "/v2/builds/abc123/blobs/sha256:def456",
			expected: "builds/abc123",
		},
		{
			name:     "nested repo with uploads",
			path:     "/v2/builds/abc123/blobs/uploads/uuid-here",
			expected: "builds/abc123",
		},

		// Base path (no repo)
		{
			name:     "base path",
			path:     "/v2/",
			expected: "",
		},

		// Edge cases
		{
			name:     "repo named manifests-test",
			path:     "/v2/manifests-test/manifests/latest",
			expected: "manifests-test",
		},
		{
			name:     "repo named blobs-data",
			path:     "/v2/blobs-data/blobs/sha256:abc",
			expected: "blobs-data",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := extractRepoFromPath(tt.path)
			assert.Equal(t, tt.expected, result, "extractRepoFromPath(%q)", tt.path)
		})
	}
}

func TestJwtAuth_TokenEndpointBypass(t *testing.T) {
	// Create a handler that returns 200 if the request gets through
	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("token endpoint reached"))
	})

	handler := JwtAuth(newTestVerifier(t, testJWTSecret), nil)(nextHandler)

	t.Run("token endpoint passes through without auth", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v2/token?scope=repository:builds/abc:push", nil)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Contains(t, rr.Body.String(), "token endpoint reached")
	})

	t.Run("token endpoint with trailing slash passes through", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v2/token/", nil)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
	})
}

func TestJwtAuth_RegistryPathAcceptsUserTokens(t *testing.T) {
	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		w.Header().Set("X-User-ID", GetUserIDFromContext(r.Context()))
		if scopes.HasFullAccess(r.Context()) {
			w.Header().Set("X-Access", "full")
		} else {
			w.Header().Set("X-Access", "scoped")
		}
		w.WriteHeader(http.StatusOK)
	})

	handler := JwtAuth(newTestVerifier(t, testJWTSecret), nil)(nextHandler)

	t.Run("regular user token is accepted for registry write path", func(t *testing.T) {
		token := generateUserToken(t, "user-registry-write")

		req := httptest.NewRequest(http.MethodPut, "/v2/test-image/manifests/latest", nil)
		req.Header.Set("Authorization", "Bearer "+token)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "user-registry-write", rr.Header().Get("X-User-ID"))
		assert.Equal(t, "full", rr.Header().Get("X-Access"))
	})

	t.Run("scoped user token is accepted for registry read path", func(t *testing.T) {
		token := generateScopedToken(t, "user-registry-read", []string{"image:read"})

		req := httptest.NewRequest(http.MethodGet, "/v2/test-image/manifests/latest", nil)
		req.Header.Set("Authorization", "Bearer "+token)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "user-registry-read", rr.Header().Get("X-User-ID"))
		assert.Equal(t, "scoped", rr.Header().Get("X-Access"))
	})
}

// The registry holds an access token to its permissions. A token signed with
// the server's secret pushes and pulls whatever its permissions, as before.
func TestJwtAuth_RegistryPermissions(t *testing.T) {
	server := accesstokentest.NewServer(t)
	verifier := newTestVerifier(t, testJWTSecret).WithAccessTokens(server.Verifier(t))
	handler := JwtAuth(verifier, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	accessToken := func(scope string) string {
		return server.Token(t, accesstokentest.Claims("federation:ci", scope), nil)
	}
	const ok, denied = http.StatusOK, http.StatusForbidden
	for _, tt := range []struct {
		name, token      string
		pull, push, drop int
	}{
		{"secret token with full access", generateUserToken(t, "user"), ok, ok, ok},
		{"secret token scoped to other resources", generateScopedToken(t, "user", []string{"instance:read"}), ok, ok, ok},
		{"access token with image:read", accessToken("image:read"), ok, denied, denied},
		{"access token with image:write", accessToken("image:write"), denied, ok, denied},
		{"access token with image:delete", accessToken("image:delete"), denied, denied, ok},
		{"access token with the wildcard", accessToken("*"), ok, ok, ok},
		{"access token scoped to other resources", accessToken("instance:read"), denied, denied, denied},
	} {
		for method, want := range map[string]int{http.MethodGet: tt.pull, http.MethodPut: tt.push, http.MethodDelete: tt.drop} {
			req := httptest.NewRequest(method, "/v2/test-image/manifests/latest", nil)
			req.Header.Set("Authorization", "Bearer "+tt.token)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			assert.Equal(t, want, rr.Code, "%s: %s", tt.name, method)
			if want == denied {
				assert.Contains(t, rr.Body.String(), `"code":"DENIED"`)
			}
		}
	}
}

func TestJwtAuth_RegistryRoot(t *testing.T) {
	server := accesstokentest.NewServer(t)
	verifier := newTestVerifier(t, testJWTSecret).WithAccessTokens(server.Verifier(t))
	revokedToken := generateUserToken(t, "revoked")
	revoked, err := tokenrevocation.New([]string{tokenrevocation.Hash(revokedToken)})
	require.NoError(t, err)
	handler := JwtAuth(verifier, revoked)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isRegistryPath(r.URL.Path) && r.Header.Get("Authorization") != "" {
			t.Error("registry handler should not receive credentials")
		}
		w.WriteHeader(http.StatusOK)
	}))
	spec, err := oapi.GetSwagger()
	require.NoError(t, err)
	spec.Servers = nil
	apiHandler := DropUnauthenticatedBody(verifier, revoked)(
		nethttpmiddleware.OapiRequestValidatorWithOptions(spec, &nethttpmiddleware.Options{
			Options:              openapi3filter.Options{AuthenticationFunc: OapiAuthenticationFunc(verifier, revoked)},
			ErrorHandlerWithOpts: OapiValidationErrorHandler,
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })),
	)
	builder := generateRegistryToken(t, "test")
	repoAccessOnly := generateRepoAccessOnlyToken(t, "repo-user", []RepoPermission{{Repo: "builds/test", Scope: "pull"}})
	emptyRepoAccess := generateRepoAccessOnlyToken(t, "repo-empty", []RepoPermission{})
	user := generateUserToken(t, "user")
	reader := server.Token(t, accesstokentest.Claims("reader", "image:read"), nil)
	writer := server.Token(t, accesstokentest.Claims("writer", "image:write"), nil)
	basic := func(token string) string {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(token+":"))
	}
	const ok, unauthorized, denied = http.StatusOK, http.StatusUnauthorized, http.StatusForbidden
	for _, tt := range []struct {
		name, method, auth string
		want, wantAPI      int
	}{
		{"anonymous", http.MethodGet, "", unauthorized, unauthorized},
		{"invalid", http.MethodGet, "Bearer invalid", unauthorized, unauthorized},
		{"revoked", http.MethodGet, "Bearer " + revokedToken, unauthorized, unauthorized},
		{"user", http.MethodGet, "Bearer " + user, ok, ok},
		{"user basic", http.MethodGet, basic(user), ok, unauthorized},
		{"builder", http.MethodGet, "Bearer " + builder, ok, unauthorized},
		{"builder put", http.MethodPut, "Bearer " + builder, ok, unauthorized},
		{"builder basic", http.MethodGet, basic(builder), ok, unauthorized},
		{"builder basic put", http.MethodPut, basic(builder), ok, unauthorized},
		{"repo_access only", http.MethodGet, "Bearer " + repoAccessOnly, ok, unauthorized},
		{"repo_access empty", http.MethodGet, "Bearer " + emptyRepoAccess, unauthorized, unauthorized},
		{"reader", http.MethodGet, "Bearer " + reader, ok, ok},
		{"reader basic", http.MethodGet, basic(reader), ok, unauthorized},
		{"reader put", http.MethodPut, "Bearer " + reader, denied, ok},
		{"reader delete", http.MethodDelete, "Bearer " + reader, denied, ok},
		{"writer get", http.MethodGet, "Bearer " + writer, denied, ok},
		{"unrelated scope", http.MethodGet, "Bearer " + server.Token(t, accesstokentest.Claims("other", "instance:read"), nil), denied, ok},
	} {
		results := map[string]*httptest.ResponseRecorder{}
		for _, path := range []string{"/v2", "/v2/"} {
			req := httptest.NewRequest(tt.method, path, nil)
			if tt.auth != "" {
				req.Header.Set("Authorization", tt.auth)
			}
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			results[path] = rr
			assert.Equal(t, tt.want, rr.Code, "%s: %s %s", tt.name, tt.method, path)
			switch tt.want {
			case unauthorized:
				assert.Contains(t, rr.Header().Get("WWW-Authenticate"), "/v2/token")
			case denied:
				assert.Contains(t, rr.Body.String(), `"code":"DENIED"`)
			}
		}
		bare, slash := results["/v2"], results["/v2/"]
		assert.Equal(t, slash.Code, bare.Code, "%s: %s /v2 and /v2/ differ", tt.name, tt.method)
		assert.Equal(t, slash.Header().Get("WWW-Authenticate"), bare.Header().Get("WWW-Authenticate"), "%s: %s", tt.name, tt.method)
		assert.Equal(t, slash.Body.String(), bare.Body.String(), "%s: %s", tt.name, tt.method)

		// Verify behavior on an API route (both OpenAPI and JwtAuth non-registry routes).
		for label, api := range map[string]http.Handler{"oapi": apiHandler, "jwtauth": handler} {
			apiReq := httptest.NewRequest(http.MethodGet, "/instances", nil)
			if tt.auth != "" {
				apiReq.Header.Set("Authorization", tt.auth)
			}
			apiRR := httptest.NewRecorder()
			api.ServeHTTP(apiRR, apiReq)
			assert.Equal(t, tt.wantAPI, apiRR.Code, "%s: %s GET /instances", tt.name, label)
		}
	}
}

func TestJwtAuth_RegistryUnauthorizedResponse(t *testing.T) {
	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	handler := JwtAuth(newTestVerifier(t, testJWTSecret), nil)(nextHandler)

	t.Run("registry 401 includes WWW-Authenticate header", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v2/builds/abc123/manifests/latest", nil)
		req.Host = "localhost:8080"

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code)

		// Check WWW-Authenticate header - we use Bearer token flow so BuildKit
		// calls /v2/token with credentials from docker config.json to get a token
		// The scheme matches the incoming request (HTTP in tests, so http://)
		wwwAuth := rr.Header().Get("WWW-Authenticate")
		assert.Contains(t, wwwAuth, "Bearer")
		assert.Contains(t, wwwAuth, `realm="http://localhost:8080/v2/token"`)
		assert.Contains(t, wwwAuth, `service="hypeman"`)
	})

	t.Run("registry 401 response is OCI Distribution format", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v2/builds/abc123/blobs/sha256:abc", nil)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code)
		assert.Contains(t, rr.Body.String(), `"code":"UNAUTHORIZED"`)
		assert.Contains(t, rr.Body.String(), `"message":"authentication required"`)
	})
}

func TestJwtAuth_RequiresAuthorization(t *testing.T) {
	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	handler := JwtAuth(newTestVerifier(t, testJWTSecret), nil)(nextHandler)

	t.Run("missing authorization header is rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/instances", nil)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code)
		assert.Contains(t, rr.Body.String(), "authorization header required")
	})

	t.Run("invalid token format is rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/instances", nil)
		req.Header.Set("Authorization", "Basic abc123")

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code)
		assert.Contains(t, rr.Body.String(), "invalid authorization header format")
	})

	t.Run("expired token is rejected", func(t *testing.T) {
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": "user-123",
			"iat": time.Now().Add(-2 * time.Hour).Unix(),
			"exp": time.Now().Add(-1 * time.Hour).Unix(), // Expired
		})
		tokenString, err := token.SignedString([]byte(testJWTSecret))
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/instances", nil)
		req.Header.Set("Authorization", "Bearer "+tokenString)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code)
		assert.Contains(t, rr.Body.String(), "invalid token")
	})

	t.Run("wrong secret is rejected", func(t *testing.T) {
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": "user-123",
			"iat": time.Now().Unix(),
			"exp": time.Now().Add(time.Hour).Unix(),
		})
		tokenString, err := token.SignedString([]byte("wrong-secret"))
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/instances", nil)
		req.Header.Set("Authorization", "Bearer "+tokenString)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code)
		assert.Contains(t, rr.Body.String(), "invalid token")
	})
}

// generateScopedToken creates a user JWT token with specific permission scopes.
func generateScopedToken(t *testing.T, userID string, perms []string) string {
	claims := jwt.MapClaims{
		"sub":         userID,
		"iat":         time.Now().Unix(),
		"exp":         time.Now().Add(time.Hour).Unix(),
		"permissions": perms,
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenString, err := token.SignedString([]byte(testJWTSecret))
	require.NoError(t, err)
	return tokenString
}

func TestJwtAuth_ScopedPermissions(t *testing.T) {
	// Handler that checks what permissions are in the context
	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		perms := scopes.GetPermissions(r.Context())
		if perms == nil {
			w.Header().Set("X-Perms", "full-access")
		} else {
			w.Header().Set("X-Perms", "scoped")
		}
		w.WriteHeader(http.StatusOK)
	})

	handler := JwtAuth(newTestVerifier(t, testJWTSecret), nil)(nextHandler)

	t.Run("legacy token without permissions has full access", func(t *testing.T) {
		token := generateUserToken(t, "user-123")

		req := httptest.NewRequest(http.MethodGet, "/instances", nil)
		req.Header.Set("Authorization", "Bearer "+token)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "full-access", rr.Header().Get("X-Perms"))
	})

	t.Run("scoped token has permissions in context", func(t *testing.T) {
		token := generateScopedToken(t, "user-456", []string{"instance:read", "image:read"})

		req := httptest.NewRequest(http.MethodGet, "/instances", nil)
		req.Header.Set("Authorization", "Bearer "+token)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "scoped", rr.Header().Get("X-Perms"))
	})

	t.Run("wildcard scope token has permissions in context", func(t *testing.T) {
		token := generateScopedToken(t, "user-789", []string{"*"})

		req := httptest.NewRequest(http.MethodGet, "/instances", nil)
		req.Header.Set("Authorization", "Bearer "+token)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "scoped", rr.Header().Get("X-Perms"))
	})

	t.Run("malformed permissions claim denies all", func(t *testing.T) {
		// Create a token where permissions is a string instead of an array
		claims := jwt.MapClaims{
			"sub":         "user-bad",
			"iat":         time.Now().Unix(),
			"exp":         time.Now().Add(time.Hour).Unix(),
			"permissions": "not-an-array",
		}
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		tokenString, err := token.SignedString([]byte(testJWTSecret))
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/instances", nil)
		req.Header.Set("Authorization", "Bearer "+tokenString)

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		// Should be scoped with empty permissions (not full-access)
		assert.Equal(t, "scoped", rr.Header().Get("X-Perms"))

		// Verify it actually denies access
		ctx := scopes.ContextWithPermissions(req.Context(), []scopes.Scope{})
		assert.False(t, scopes.HasScope(ctx, scopes.InstanceRead))
	})
}

// newBearerAuthInput creates an openapi3filter.AuthenticationInput for a bearer
// token request, suitable for testing OapiAuthenticationFunc.
func newBearerAuthInput(t *testing.T, token string) *openapi3filter.AuthenticationInput {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/instances", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	return &openapi3filter.AuthenticationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{
			Request: req,
		},
		SecurityScheme: &openapi3.SecurityScheme{
			Type:   "http",
			Scheme: "bearer",
		},
	}
}

func TestOapiAuthenticationFunc_ScopedPermissions(t *testing.T) {
	authFunc := OapiAuthenticationFunc(newTestVerifier(t, testJWTSecret), nil)

	t.Run("legacy token without permissions has full access", func(t *testing.T) {
		token := generateUserToken(t, "user-100")
		input := newBearerAuthInput(t, token)

		err := authFunc(context.Background(), input)
		require.NoError(t, err)

		// After auth, context should have no permissions (full access)
		ctx := input.RequestValidationInput.Request.Context()
		assert.True(t, scopes.HasFullAccess(ctx))
		assert.True(t, scopes.HasScope(ctx, scopes.InstanceRead))
		assert.True(t, scopes.HasScope(ctx, scopes.InstanceDelete))
	})

	t.Run("scoped token stores permissions in context", func(t *testing.T) {
		token := generateScopedToken(t, "user-200", []string{"instance:read", "image:read"})
		input := newBearerAuthInput(t, token)

		err := authFunc(context.Background(), input)
		require.NoError(t, err)

		ctx := input.RequestValidationInput.Request.Context()
		assert.False(t, scopes.HasFullAccess(ctx))
		assert.True(t, scopes.HasScope(ctx, scopes.InstanceRead))
		assert.True(t, scopes.HasScope(ctx, scopes.ImageRead))
		assert.False(t, scopes.HasScope(ctx, scopes.InstanceWrite))
		assert.False(t, scopes.HasScope(ctx, scopes.BuildRead))
	})

	t.Run("wildcard scoped token grants all", func(t *testing.T) {
		token := generateScopedToken(t, "user-300", []string{"*"})
		input := newBearerAuthInput(t, token)

		err := authFunc(context.Background(), input)
		require.NoError(t, err)

		ctx := input.RequestValidationInput.Request.Context()
		assert.True(t, scopes.HasScope(ctx, scopes.InstanceRead))
		assert.True(t, scopes.HasScope(ctx, scopes.BuildDelete))
	})

	t.Run("malformed permissions claim denies all", func(t *testing.T) {
		claims := jwt.MapClaims{
			"sub":         "user-400",
			"iat":         time.Now().Unix(),
			"exp":         time.Now().Add(time.Hour).Unix(),
			"permissions": "not-an-array",
		}
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		tokenString, err := token.SignedString([]byte(testJWTSecret))
		require.NoError(t, err)

		input := newBearerAuthInput(t, tokenString)
		err = authFunc(context.Background(), input)
		require.NoError(t, err)

		ctx := input.RequestValidationInput.Request.Context()
		assert.False(t, scopes.HasFullAccess(ctx))
		assert.False(t, scopes.HasScope(ctx, scopes.InstanceRead))
	})
}

func TestValidateTokens_RejectEmptySecret(t *testing.T) {
	forged, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "attacker",
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(""))
	require.NoError(t, err)

	_, _, err = validateUserToken(context.Background(), forged, &jwtauth.Verifier{}, nil)
	assert.Error(t, err)

	_, err = validateRegistryToken(context.Background(), forged, &jwtauth.Verifier{}, nil, "/v2/", http.MethodGet)
	assert.Error(t, err)
}

func TestAuthLogsOmitCredential(t *testing.T) {
	var logs bytes.Buffer
	ctx := logger.AddToContext(context.Background(), slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	handler := JwtAuth(newTestVerifier(t, testJWTSecret), nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	token := generateUserToken(t, "log-user")

	// A header without a scheme starts with the credential, and one with words
	// after it puts the credential where a scheme belongs.
	for _, path := range []string{"/v2/", "/instances"} {
		for header, status := range map[string]int{
			token:             http.StatusUnauthorized,
			token + " extra":  http.StatusUnauthorized,
			"Bearer " + token: http.StatusOK,
		} {
			req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
			req.Header.Set("Authorization", header)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			assert.Equal(t, status, rr.Code, path)
		}
	}
	assert.Contains(t, logs.String(), "registry request with auth header")
	assert.Contains(t, logs.String(), "unsupported authorization scheme")
	assert.NotContains(t, strings.ToLower(logs.String()), strings.ToLower(token))
}

func TestRevokedTokensAreRejected(t *testing.T) {
	revokedToken := generateUserToken(t, "revoked-user")
	activeToken := generateUserToken(t, "active-user")
	revokedRegistryToken := generateRegistryToken(t, "build-revoked")
	revoked, err := tokenrevocation.New([]string{
		tokenrevocation.Hash(revokedToken),
		tokenrevocation.Hash(revokedRegistryToken),
	})
	require.NoError(t, err)

	handler := JwtAuth(newTestVerifier(t, testJWTSecret), revoked)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	serve := func(path, authHeader string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", authHeader)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	t.Run("JwtAuth rejects revoked user token", func(t *testing.T) {
		assert.Equal(t, http.StatusUnauthorized, serve("/instances", "Bearer "+revokedToken).Code)
		assert.Equal(t, http.StatusOK, serve("/instances", "Bearer "+activeToken).Code)
	})

	t.Run("JwtAuth rejects revoked tokens on registry paths", func(t *testing.T) {
		basic := func(token string) string {
			return "Basic " + base64.StdEncoding.EncodeToString([]byte(token+":"))
		}
		assert.Equal(t, http.StatusUnauthorized, serve("/v2/builds/build-revoked/manifests/latest", basic(revokedRegistryToken)).Code)
		assert.Equal(t, http.StatusUnauthorized, serve("/v2/", "Bearer "+revokedToken).Code)
		assert.Equal(t, http.StatusOK, serve("/v2/", "Bearer "+activeToken).Code)
	})

	t.Run("OapiAuthenticationFunc rejects revoked user token", func(t *testing.T) {
		authFunc := OapiAuthenticationFunc(newTestVerifier(t, testJWTSecret), revoked)
		assert.Error(t, authFunc(context.Background(), newBearerAuthInput(t, revokedToken)))
		assert.NoError(t, authFunc(context.Background(), newBearerAuthInput(t, activeToken)))
	})
}

// An authorization server's access token authenticates like a token signed
// with the server's secret: its scope is the permissions list, and its
// subject is the user.
func TestJwtAuth_AccessTokens(t *testing.T) {
	server := accesstokentest.NewServer(t)
	verifier := newTestVerifier(t, testJWTSecret).WithAccessTokens(server.Verifier(t))
	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-User-ID", GetUserIDFromContext(r.Context()))
		w.Header().Set("X-Full-Access", fmt.Sprint(scopes.HasFullAccess(r.Context())))
		w.Header().Set("X-Instance-Read", fmt.Sprint(scopes.HasScope(r.Context(), scopes.InstanceRead)))
		w.Header().Set("X-Instance-Write", fmt.Sprint(scopes.HasScope(r.Context(), scopes.InstanceWrite)))
		w.WriteHeader(http.StatusOK)
	})
	revoked := server.Token(t, accesstokentest.Claims("revoked", "*"), nil)
	digest := sha256.Sum256([]byte(revoked))
	revocations, err := tokenrevocation.New([]string{hex.EncodeToString(digest[:])})
	require.NoError(t, err)
	handler := JwtAuth(verifier, revocations)(nextHandler)
	serve := func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	rr := serve("/instances", server.Token(t, accesstokentest.Claims("federation:ci", "instance:read"), nil))
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "federation:ci", rr.Header().Get("X-User-ID"))
	assert.Equal(t, "false", rr.Header().Get("X-Full-Access"))
	assert.Equal(t, "true", rr.Header().Get("X-Instance-Read"))
	assert.Equal(t, "false", rr.Header().Get("X-Instance-Write"))

	// Full access is the wildcard scope, never the absence of a scope.
	rr = serve("/instances", server.Token(t, accesstokentest.Claims("admin", "*"), nil))
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "true", rr.Header().Get("X-Full-Access"))
	unscoped := accesstokentest.Claims("user", "")
	delete(unscoped, "scope")
	rr = serve("/instances", server.Token(t, unscoped, nil))
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "false", rr.Header().Get("X-Full-Access"))
	assert.Equal(t, "false", rr.Header().Get("X-Instance-Read"))

	// The registry accepts it with the scope the request needs.
	rr = serve("/v2/test-image/manifests/latest", server.Token(t, accesstokentest.Claims("federation:ci", "image:read"), nil))
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "federation:ci", rr.Header().Get("X-User-ID"))

	// The other token with the same ECDSA signature is revoked with it.
	separator := strings.LastIndexByte(revoked, '.')
	signature, err := base64.RawURLEncoding.DecodeString(revoked[separator+1:])
	require.NoError(t, err)
	s := new(big.Int).SetBytes(signature[32:])
	new(big.Int).Sub(elliptic.P256().Params().N, s).FillBytes(signature[32:])
	revokedTwin := revoked[:separator+1] + base64.RawURLEncoding.EncodeToString(signature)
	_, err = server.Verifier(t).Verify(context.Background(), revokedTwin)
	require.NoError(t, err, "it must verify, otherwise the test proves nothing")

	for name, token := range map[string]string{
		"revoked":      revoked,
		"revoked twin": revokedTwin,
		"other audience": func() string {
			claims := accesstokentest.Claims("user", "*")
			claims["aud"] = "other"
			return server.Token(t, claims, nil)
		}(),
		"builder subject": server.Token(t, accesstokentest.Claims("builder-abc", "*"), nil),
		"signed with the secret": func() string {
			token := jwt.NewWithClaims(jwt.SigningMethodHS256, accesstokentest.Claims("admin", "*"))
			token.Header["typ"] = "at+jwt"
			raw, err := token.SignedString([]byte(testJWTSecret))
			require.NoError(t, err)
			return raw
		}(),
	} {
		assert.Equal(t, http.StatusUnauthorized, serve("/instances", token).Code, name)
	}
}
