package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

// Instance routes that read only the ID must resolve through InstanceIdentity.
// The routes are registered inside r.Group, as in cmd/api/main.go, which is the
// wiring that makes chi set the route pattern before ResolveResource runs.
func TestResolveResourceUsesInstanceIdentityForIDOnlyRoutes(t *testing.T) {
	full := &mockResolver{}
	identity := &mockResolver{}
	r := chi.NewRouter()
	ok := func(w http.ResponseWriter, _ *http.Request) {}
	r.Group(func(r chi.Router) {
		r.Use(ResolveResource(Resolvers{Instance: full, InstanceIdentity: identity}, func(w http.ResponseWriter, err error, lookup string) {
			w.WriteHeader(http.StatusNotFound)
		}))
		r.Get("/instances/{id}", ok)
		r.Delete("/instances/{id}", ok)
		r.Get("/instances/{id}/export", ok)
		r.Get("/instances/{id}/logs", ok)
		r.Post("/instances/{id}/restore", ok)
		r.Post("/instances/{id}/fork", ok)
		r.Post("/instances/{id}/stop", ok)
		r.Post("/instances/{id}/snapshots/{snapshotId}/restore", ok)
	})

	cases := []struct {
		method, path string
		identity     bool
	}{
		{http.MethodDelete, "/instances/abc", true},
		{http.MethodGet, "/instances/abc/export", true},
		{http.MethodPost, "/instances/abc/restore", true},
		{http.MethodPost, "/instances/abc/fork", true},
		{http.MethodPost, "/instances/abc/snapshots/snap1/restore", true},
		{http.MethodGet, "/instances/abc", false},
		{http.MethodGet, "/instances/abc/logs", false},
		{http.MethodPost, "/instances/abc/stop", false},
	}
	for _, tc := range cases {
		full.receivedName, identity.receivedName = "", ""
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tc.method, tc.path, nil))
		if tc.identity {
			require.Equal(t, "abc", identity.receivedName, "%s %s", tc.method, tc.path)
			require.Empty(t, full.receivedName, "%s %s", tc.method, tc.path)
		} else {
			require.Equal(t, "abc", full.receivedName, "%s %s", tc.method, tc.path)
			require.Empty(t, identity.receivedName, "%s %s", tc.method, tc.path)
		}
	}
}
