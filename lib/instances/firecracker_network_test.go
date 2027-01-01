package instances

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// firecrackerRxLimit returns the bandwidth bucket size of the VM's network
// interface receive limiter, as reported by the Firecracker API.
func firecrackerRxLimit(t *testing.T, socketPath string) int64 {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
		DisableKeepAlives: true,
	}}
	resp, err := client.Get("http://localhost/vm/config")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var cfg struct {
		NetworkInterfaces []struct {
			RxRateLimiter *struct {
				Bandwidth *struct {
					Size int64 `json:"size"`
				} `json:"bandwidth"`
			} `json:"rx_rate_limiter"`
		} `json:"network-interfaces"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&cfg))
	require.Len(t, cfg.NetworkInterfaces, 1)
	limiter := cfg.NetworkInterfaces[0].RxRateLimiter
	if limiter == nil || limiter.Bandwidth == nil {
		return 0
	}
	return limiter.Bandwidth.Size
}
