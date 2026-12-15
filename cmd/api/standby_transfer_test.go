package main

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/peertls"
	"github.com/kernel/hypeman/lib/peertls/peertlstest"
	"github.com/stretchr/testify/require"
)

func TestStandbyTransferServerRequiresPeerCertificate(t *testing.T) {
	srv, err := newStandbyTransferServer(config.StandbyTransferConfig{}, func(chi.Router) {})
	require.NoError(t, err)
	require.Nil(t, srv, "no listener without listen_address")

	dir := t.TempDir()
	ca := peertlstest.NewCA(t, dir, "peers")
	serverCert, serverKey := ca.Issue(t, dir, "source", 2)
	srv, err = newStandbyTransferServer(config.StandbyTransferConfig{
		ListenAddress: "127.0.0.1:0", CertFile: serverCert, KeyFile: serverKey, CAFile: ca.File,
	}, func(r chi.Router) {
		r.Get("/instances/{id}/export", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	})
	require.NoError(t, err)
	ln, err := net.Listen("tcp", srv.Addr)
	require.NoError(t, err)
	go srv.ServeTLS(ln, "", "")
	t.Cleanup(func() { srv.Close() })
	url := "https://" + ln.Addr().String() + "/instances/abc/export"

	get := func(cfg *tls.Config) (*http.Response, error) {
		return (&http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 5 * time.Second}).Get(url)
	}
	pem, err := os.ReadFile(ca.File)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(pem))
	_, err = get(&tls.Config{RootCAs: roots})
	require.Error(t, err, "a client without a peer certificate is refused")

	clientCert, clientKey := ca.Issue(t, dir, "target", 3)
	client, err := peertls.Load(clientCert, clientKey, ca.File)
	require.NoError(t, err)
	resp, err := get(client.ClientConfig())
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
}
