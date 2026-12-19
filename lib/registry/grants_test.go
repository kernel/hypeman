package registry

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/jwtauth"
	"github.com/kernel/hypeman/lib/middleware"
	"github.com/kernel/hypeman/lib/registrytoken"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestRegistryGrantParity(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer provider.Shutdown(t.Context())
	meter := provider.Meter("test")
	verifier, err := jwtauth.NewVerifier(testJWTSecret, nil, meter)
	require.NoError(t, err)
	callers, err := jwtauth.NewCallers(meter, jwtauth.CallersConfig{})
	require.NoError(t, err)
	grants := registrytoken.NewGrantStore()
	verifier = verifier.WithCallers(callers).WithRegistryGrants(grants)
	mux := http.NewServeMux()
	mux.Handle("/v2/token", NewTokenHandler(verifier, nil))
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "builder-job", middleware.GetUserIDFromContext(r.Context()))
		require.True(t, r.Header.Get("Authorization") == "")
		w.WriteHeader(http.StatusNoContent)
	})
	handler := middleware.JwtAuth(verifier, nil)(mux)
	access := []registrytoken.RepoPermission{{Repo: "builds/job", Scope: "push"}, {Repo: "cache/global/base", Scope: "pull"}}
	grant := grants.Issue("job", access, time.Hour)
	external, err := registrytoken.NewGenerator(testJWTSecret).GenerateToken("job", access, time.Hour)
	require.NoError(t, err)
	const exchange = "/v2/token?scope=repository:builds/job:push,pull"
	const manifest = "/v2/builds/job/manifests/latest"
	for _, token := range []string{grant, external} {
		for _, mode := range []string{"bearer", "username", "identitytoken"} {
			for _, tc := range []struct {
				method, path string
				status       int
			}{
				{"GET", exchange, 200},
				{"GET", "/v2/token?scope=repository:builds/other:pull", 200},
				{"GET", "/v2/", 204},
				{"PUT", manifest, 204},
				{"GET", manifest, 204},
				{"POST", "/v2/builds/job/blobs/uploads/", 204},
				{"HEAD", "/v2/cache/global/base/manifests/latest", 204},
				{"PUT", "/v2/cache/global/base/manifests/latest", 401},
				{"GET", "/v2/builds/other/manifests/latest", 502},
				{"PUT", "/v2/builds/other/manifests/latest", 401},
			} {
				req := httptest.NewRequest(tc.method, tc.path, nil)
				switch mode {
				case "username":
					req.SetBasicAuth(token, "")
				case "identitytoken":
					req.SetBasicAuth("", token)
				default:
					req.Header.Set("Authorization", "Bearer "+token)
				}
				rr := httptest.NewRecorder()
				handler.ServeHTTP(rr, req)
				require.Equal(t, tc.status, rr.Code, "%s %s %s", mode, tc.method, tc.path)
				if tc.status == 200 {
					var response TokenResponse
					require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &response))
					require.True(t, token == response.Token && token == response.AccessToken)
				}
			}
		}
	}
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	counts := map[string]int64{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			for _, p := range m.Data.(metricdata.Sum[int64]).DataPoints {
				counts[m.Name] += p.Value
			}
		}
	}
	require.Equal(t, int64(21), counts["hypeman_registry_grant_requests_total"])
	require.Equal(t, int64(21), counts["hypeman_secret_token_requests_total"])
	grants.RevokeBuild("job")
	for _, token := range []string{grant, grants.Issue("job", access, -time.Second), registrytoken.NewGrantStore().Issue("job", access, time.Hour), grant + ".invalid.jwt"} {
		for _, path := range []string{exchange, manifest} {
			req := httptest.NewRequest("GET", path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			require.Equal(t, http.StatusUnauthorized, rr.Code)
			require.NotEmpty(t, rr.Header().Get("WWW-Authenticate"))
		}
	}
}
