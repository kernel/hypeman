//go:build darwin && arm64

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kernel/hypeman/lib/oapi"
	"github.com/stretchr/testify/require"
)

func TestFirecrackerDarwinRejectsMediatedEgress(t *testing.T) {
	handler := oapi.Handler(oapi.NewStrictHandler(newTestService(t), nil))
	body := `{"name":"fc-egress","image":"alpine:latest","hypervisor":"firecracker","network":{"enabled":true,"egress":{"enabled":true}}}`
	req := httptest.NewRequest(http.MethodPost, "/instances", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	require.Equal(t, http.StatusBadRequest, resp.Code, resp.Body.String())
	require.Contains(t, resp.Body.String(), "network.egress requires a host-routable guest address")
}
