package main

import (
	"context"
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

func TestPeerServerRequiresPeerCertificate(t *testing.T) {
	require.Nil(t, newPeerServer(config.PeeringConfig{}, func(chi.Router) {}), "no listener without listen_address")

	dir := t.TempDir()
	ca := peertlstest.NewCA(t, dir, "peers")
	serverCert, serverKey := ca.Issue(t, dir, "source.peer.test", 2)
	peers := []string{"*.peer.test"}
	require.Nil(t, newPeerServer(config.PeeringConfig{
		ListenAddress: "127.0.0.1:0", CertFile: serverCert, KeyFile: ca.File, CAFile: ca.File, Peers: peers,
	}, func(chi.Router) {}), "invalid credentials disable the listener instead of failing startup")
	srv := newPeerServer(config.PeeringConfig{
		ListenAddress: "127.0.0.1:0", CertFile: serverCert, KeyFile: serverKey, CAFile: ca.File, Peers: peers,
	}, func(r chi.Router) {
		r.Get("/instances/{id}/export", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	})
	require.NotNil(t, srv)
	ln, err := net.Listen("tcp", srv.Addr)
	require.NoError(t, err)
	go srv.ServeTLS(ln, "", "")
	t.Cleanup(func() { srv.Close() })
	addr := ln.Addr().String()
	get := func(cfg *tls.Config) (*http.Response, error) {
		dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, DialContext: dial, ForceAttemptHTTP2: true}, Timeout: 5 * time.Second}
		return client.Get("https://source.peer.test/instances/abc/export")
	}
	pem, err := os.ReadFile(ca.File)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(pem))
	_, err = get(&tls.Config{RootCAs: roots})
	require.Error(t, err, "a client without a peer certificate is refused")

	clientCert, clientKey := ca.Issue(t, dir, "target.peer.test", 3)
	client, err := peertls.Load(clientCert, clientKey, ca.File, peers)
	require.NoError(t, err)
	resp, err := get(client.ClientConfig())
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Equal(t, 1, resp.ProtoMajor, "peering serves HTTP/1.1 even to a client that offers HTTP/2")
}
