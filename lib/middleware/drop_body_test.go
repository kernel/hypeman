package middleware

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/kernel/hypeman/lib/oapi"
	nethttpmiddleware "github.com/oapi-codegen/nethttp-middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type countingBody struct {
	r    *bytes.Reader
	read int
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.read += n
	return n, err
}

func (b *countingBody) Close() error { return nil }

func TestDropUnauthenticatedBody(t *testing.T) {
	spec, err := oapi.GetSwagger()
	require.NoError(t, err)
	spec.Servers = nil

	verifier := newTestVerifier(t, testJWTSecret)
	handler := DropUnauthenticatedBody(verifier, nil)(
		nethttpmiddleware.OapiRequestValidatorWithOptions(spec, &nethttpmiddleware.Options{
			Options:              openapi3filter.Options{AuthenticationFunc: OapiAuthenticationFunc(verifier, nil)},
			ErrorHandlerWithOpts: OapiValidationErrorHandler,
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})),
	)

	payload := []byte(`{"name":"data","size_gb":1}`)
	tests := []struct {
		name       string
		auth       string
		wantStatus int
		wantRead   int
	}{
		{"no credentials", "", http.StatusUnauthorized, 0},
		{"invalid token", "Bearer not-a-jwt", http.StatusUnauthorized, 0},
		{"valid token", "Bearer " + generateUserToken(t, "user-1"), http.StatusOK, len(payload)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := &countingBody{r: bytes.NewReader(payload)}
			req := httptest.NewRequest(http.MethodPost, "/volumes", nil)
			req.Body = body
			req.Header.Set("Content-Type", "application/json")
			if tt.auth != "" {
				req.Header.Set("Authorization", tt.auth)
			}
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantRead, body.read)
		})
	}
}
