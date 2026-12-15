package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/golang-jwt/jwt/v5"
	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/jwtauth"
	mw "github.com/kernel/hypeman/lib/middleware"
	"github.com/kernel/hypeman/lib/oapi"
	"github.com/kernel/hypeman/lib/scopes"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
)

type blockedStandbyExporter struct {
	instances.Manager
	ctx context.Context
}

func (m blockedStandbyExporter) ExportStandby(_ context.Context, _ string, stream func(context.Context, instances.StandbyStream) error) error {
	return stream(m.ctx, func(w io.Writer, begin func() error) error {
		if err := begin(); err != nil {
			return err
		}
		data := make([]byte, 1<<20)
		for {
			// Intentionally don't check context here: an in-progress socket write
			// must be interrupted even when the client is not reading the body.
			if _, err := w.Write(data); err != nil {
				return err
			}
		}
	})
}

func TestStandbyExportCancellationUnblocksResponse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service := &ApiService{InstanceManager: blockedStandbyExporter{ctx: ctx}}
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		resp, _ := service.ExportInstance(r.Context(), oapi.ExportInstanceRequestObject{Id: "test"})
		if err := resp.VisitExportInstanceResponse(w); err != nil {
			t.Errorf("export response: %v", err)
		}
	}))
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	resp, err := client.Get(server.URL)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not release the export response")
	}
}

type completeStandbyExporter struct{ instances.Manager }

func (m completeStandbyExporter) ExportStandby(ctx context.Context, _ string, stream func(context.Context, instances.StandbyStream) error) error {
	return stream(ctx, func(w io.Writer, begin func() error) error {
		if err := begin(); err != nil {
			return err
		}
		_, err := io.WriteString(w, "archive")
		return err
	})
}

func TestStandbyExportRequiresExplicitScopeAndAudits(t *testing.T) {
	const secret = "standby-export-test-secret"
	verifier, err := jwtauth.NewVerifier(secret, nil, noop.NewMeterProvider().Meter("test"))
	require.NoError(t, err)
	var logs bytes.Buffer
	service := &ApiService{InstanceManager: completeStandbyExporter{}}
	router := chi.NewRouter()
	router.With(StandbyExportAuditContext(slog.New(slog.NewJSONHandler(&logs, nil))), chimw.RealIP,
		mw.JwtAuth(verifier, nil), scopes.Middleware()).Get("/instances/{id}/export", func(w http.ResponseWriter, r *http.Request) {
		response, err := service.ExportInstance(r.Context(), oapi.ExportInstanceRequestObject{Id: chi.URLParam(r, "id")})
		require.NoError(t, err)
		require.NoError(t, response.VisitExportInstanceResponse(w))
	})

	for _, tc := range []struct {
		name        string
		permissions []string
		status      int
	}{
		{"legacy", nil, http.StatusForbidden},
		{"wildcard", []string{"*"}, http.StatusForbidden},
		{"instance write", []string{"instance:write"}, http.StatusForbidden},
		{"explicit export", []string{"instance:export"}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			claims := jwt.MapClaims{"sub": "destination-peer", "exp": time.Now().Add(time.Hour).Unix()}
			if tc.permissions != nil {
				claims["permissions"] = tc.permissions
			}
			token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, "/instances/test/export", nil)
			req.RemoteAddr = "192.0.2.1:1234"
			req.Header.Set("X-Forwarded-For", "192.0.2.2")
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code)
			if w.Code != http.StatusOK {
				require.Empty(t, logs.String())
				return
			}
			var record map[string]any
			require.NoError(t, json.Unmarshal(logs.Bytes(), &record))
			require.Equal(t, "192.0.2.1:1234", record["peer_addr"])
			require.Equal(t, "destination-peer", record["token_subject"])
			require.Equal(t, "test", record["instance_id"])
			require.Equal(t, float64(len("archive")), record["bytes"])
			require.Equal(t, "completed", record["outcome"])
			require.NotContains(t, logs.String(), token)
		})
	}
}
