package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/oapi"
	"github.com/stretchr/testify/require"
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
