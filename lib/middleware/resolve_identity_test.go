package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

// Instance routes that read only the ID must resolve through InstanceIdentity.
// The routes are registered inside r.Group, as in cmd/api/main.go, which is the
// wiring that makes chi set the route pattern before ResolveResource runs.
func TestResolveResourceUsesInstanceIdentityForIDOnlyRoutes(t *testing.T) {
	routes := map[string]bool{
		"DELETE /instances/{id}":                              true,
		"GET /instances/{id}/export":                          true,
		"POST /instances/{id}/restore":                        true,
		"POST /instances/{id}/fork":                           true,
		"POST /instances/{id}/snapshots/{snapshotId}/restore": true,
		"GET /instances/{id}":                                 false,
		"GET /instances/{id}/logs":                            false,
		"POST /instances/{id}/stop":                           false,
	}
	full, identity := &mockResolver{}, &mockResolver{}
	r := chi.NewRouter()
	r.Group(func(r chi.Router) {
		r.Use(ResolveResource(Resolvers{Instance: full, InstanceIdentity: identity}, func(w http.ResponseWriter, err error, lookup string) {
			w.WriteHeader(http.StatusNotFound)
		}))
		for route := range routes {
			method, pattern, _ := strings.Cut(route, " ")
			r.MethodFunc(method, pattern, func(http.ResponseWriter, *http.Request) {})
		}
	})
	for route, wantIdentity := range routes {
		method, pattern, _ := strings.Cut(route, " ")
		full.receivedName, identity.receivedName = "", ""
		path := strings.NewReplacer("{id}", "abc", "{snapshotId}", "s1").Replace(pattern)
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, path, nil))
		require.Equal(t, wantIdentity, identity.receivedName == "abc", route)
		require.Equal(t, !wantIdentity, full.receivedName == "abc", route)
	}
}
