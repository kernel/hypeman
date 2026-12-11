package middleware

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/kernel/hypeman/lib/accesstoken/accesstokentest"
	"github.com/kernel/hypeman/lib/jwtauth"
	"github.com/kernel/hypeman/lib/oapi"
	nethttpmiddleware "github.com/oapi-codegen/nethttp-middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// validatedAPI is the API's authentication chain in front of a handler that
// answers 204.
func validatedAPI(t *testing.T, verifier *jwtauth.Verifier) http.Handler {
	t.Helper()
	spec, err := oapi.GetSwagger()
	require.NoError(t, err)
	spec.Servers = nil
	return DropUnauthenticatedBody(verifier, nil)(
		nethttpmiddleware.OapiRequestValidatorWithOptions(spec, &nethttpmiddleware.Options{
			Options:              openapi3filter.Options{AuthenticationFunc: OapiAuthenticationFunc(verifier, nil)},
			ErrorHandlerWithOpts: OapiValidationErrorHandler,
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })),
	)
}

// The validator's rejections keep the statuses and messages they had when
// OapiErrorHandler was its ErrorHandler.
func TestOapiValidationErrorHandler(t *testing.T) {
	handler := validatedAPI(t, newTestVerifier(t, testJWTSecret))
	valid := "Bearer " + generateUserToken(t, "user-1")
	tests := []struct {
		name, method, path, auth, body string
		wantStatus                     int
		wantBody                       string
	}{
		{"unknown route", http.MethodGet, "/nope", valid, "", http.StatusNotFound,
			`{"code":"Not Found","message":"no matching operation was found"}`},
		{"wrong method", http.MethodPut, "/instances", valid, "", http.StatusMethodNotAllowed,
			`{"code":"Method Not Allowed","message":"method not allowed"}`},
		{"invalid body", http.MethodPost, "/volumes", valid, `{"size_gb":"x"}`, http.StatusBadRequest,
			`{"code":"Bad Request","message":"request body has an error: doesn't match schema #/components/schemas/CreateVolumeRequest: Error at "/size_gb": value must be an integer"}`},
		{"no credentials", http.MethodGet, "/instances", "", "", http.StatusUnauthorized,
			`{"code":"Unauthorized","message":"security requirements failed: authorization header required"}`},
		{"invalid token", http.MethodGet, "/instances", "Bearer not-a-jwt", "", http.StatusUnauthorized,
			`{"code":"Unauthorized","message":"security requirements failed: invalid token"}`},
		{"registry token", http.MethodGet, "/instances", "Bearer " + generateRegistryToken(t, "build-1"), "", http.StatusUnauthorized,
			`{"code":"Unauthorized","message":"security requirements failed: invalid token type"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			if tt.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			if tt.auth != "" {
				req.Header.Set("Authorization", tt.auth)
			}
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantBody, rec.Body.String())
		})
	}
}

// An access token's verification stops when the request's context ends. That
// is the client going away, not a refused token.
func TestCanceledTokenCheckIsNotUnauthorized(t *testing.T) {
	server := accesstokentest.NewServer(t)
	verifier := newTestVerifier(t, testJWTSecret).WithAccessTokens(server.Verifier(t))
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	handlers := map[string]http.Handler{
		"validator": validatedAPI(t, verifier),
		"JwtAuth":   JwtAuth(verifier, nil)(next),
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	valid := server.Token(t, accesstokentest.Claims("federation:ci", "*"), nil)
	otherAudience := accesstokentest.Claims("federation:ci", "*")
	otherAudience["aud"] = "other"

	tests := []struct {
		name, path, token string
		ctx               context.Context
		wantStatus        int
	}{
		{"valid token", "/instances", valid, context.Background(), http.StatusNoContent},
		{"valid token, client gone", "/instances", valid, canceled, statusClientClosedRequest},
		{"registry, client gone", "/v2/test-image/manifests/latest", valid, canceled, statusClientClosedRequest},
		{"refused token", "/instances", server.Token(t, otherAudience, nil), context.Background(), http.StatusUnauthorized},
		// It names no known issuer, which is settled before any key is looked up.
		{"malformed token, client gone", "/instances", "not-a-jwt", canceled, http.StatusUnauthorized},
	}
	for name, handler := range handlers {
		for _, tt := range tests {
			if name == "validator" && strings.HasPrefix(tt.path, "/v2/") {
				continue
			}
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, tt.path, nil).WithContext(tt.ctx)
				req.Header.Set("Authorization", "Bearer "+tt.token)
				rec := httptest.NewRecorder()

				handler.ServeHTTP(rec, req)

				assert.Equal(t, tt.wantStatus, rec.Code)
				if tt.wantStatus == statusClientClosedRequest {
					assert.JSONEq(t, `{"code":"client_closed_request","message":"request canceled"}`, rec.Body.String())
				}
			})
		}
	}
}

// The validator reads the whole body before it authenticates, and reports a
// body it could not read as a failed security requirement.
func TestClientLeavingMidBodyIsNotUnauthorized(t *testing.T) {
	handler := validatedAPI(t, newTestVerifier(t, testJWTSecret))
	status := make(chan int, 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		status <- rec.Code
	}))
	defer api.Close()

	send := func(token string) int {
		conn, err := net.Dial("tcp", api.Listener.Addr().String())
		require.NoError(t, err)
		// One byte of a body announced as 64, then the connection closes.
		_, err = fmt.Fprintf(conn, "POST /volumes HTTP/1.1\r\nHost: hypeman\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: 64\r\n\r\n{", token)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		return <-status
	}

	assert.Equal(t, statusClientClosedRequest, send(generateUserToken(t, "user-1")))
	// A refused token's body is dropped unread, so it is still refused.
	assert.Equal(t, http.StatusUnauthorized, send("not-a-jwt"))
}

// An access token on a registry path is verified as a user token only, not
// first as a registry token and then again.
func TestJwtAuthVerifiesARegistryAccessTokenOnce(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	server := accesstokentest.NewServer(t)
	verifier, err := jwtauth.NewVerifier(testJWTSecret, nil, provider.Meter("test"))
	require.NoError(t, err)
	verifier = verifier.WithAccessTokens(server.Verifier(t))
	handler := JwtAuth(verifier, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))

	req := httptest.NewRequest(http.MethodGet, "/v2/test-image/manifests/latest", nil)
	req.Header.Set("Authorization", "Bearer "+server.Token(t, accesstokentest.Claims("federation:ci", "image:read"), nil))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var metrics metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &metrics))
	require.Len(t, metrics.ScopeMetrics, 1)
	require.Len(t, metrics.ScopeMetrics[0].Metrics, 1)
	sum, ok := metrics.ScopeMetrics[0].Metrics[0].Data.(metricdata.Sum[int64])
	require.True(t, ok)
	require.Len(t, sum.DataPoints, 1)
	assert.Equal(t, int64(1), sum.DataPoints[0].Value)
}
