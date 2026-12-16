package peertls

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/peertls/peertlstest"
	"github.com/stretchr/testify/require"
)

var patterns = []string{"*.peer.test"}

func load(t *testing.T, certFile, keyFile, caFile string) *Credentials {
	t.Helper()
	c, err := Load(certFile, keyFile, caFile, patterns)
	require.NoError(t, err)
	return c
}

// serve runs handler the way the peering listener does: the certificate comes
// only from the server config. It returns the listener address.
func serve(t *testing.T, c *Credentials, handler http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{Handler: handler, TLSConfig: c.ServerConfig()}
	go srv.ServeTLS(ln, "", "")
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

// get requests https://host/ and connects to addr, so the TLS server name is host.
func get(addr, host string, cfg *tls.Config) (*http.Response, error) {
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, DialContext: dial}, Timeout: 5 * time.Second}
	return client.Get("https://" + host + "/")
}

func TestMutualTLS(t *testing.T) {
	dir := t.TempDir()
	ca, other := peertlstest.NewCA(t, dir, "peers"), peertlstest.NewCA(t, dir, "other")
	serverCert, serverKey := ca.Issue(t, dir, "source.peer.test", 2)
	clientCert, clientKey := ca.Issue(t, dir, "target.peer.test", 3)
	server := load(t, serverCert, serverKey, ca.File)
	client := load(t, clientCert, clientKey, ca.File)

	peer := make(chan string, 1)
	addr := serve(t, server, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer <- r.TLS.PeerCertificates[0].Subject.CommonName
	}))

	resp, err := get(addr, "source.peer.test", client.ClientConfig())
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, "target.peer.test", <-peer)

	// A server the CA issued for a name outside the patterns, so only the client's
	// pattern check can refuse it.
	outsideServerCert, outsideServerKey := ca.Issue(t, dir, "source.other.test", 6)
	outsideAddr := serve(t, load(t, outsideServerCert, outsideServerKey, ca.File), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	for name, tc := range map[string]struct {
		addr, host string
		cfg        func() *tls.Config
	}{
		"client without certificate": {addr, "source.peer.test", func() *tls.Config {
			return &tls.Config{RootCAs: client.peers, MinVersion: tls.VersionTLS13}
		}},
		"client certificate from another CA": {addr, "source.peer.test", func() *tls.Config {
			otherCert, otherKey := other.Issue(t, dir, "intruder.peer.test", 4)
			return load(t, otherCert, otherKey, ca.File).ClientConfig()
		}},
		"client certificate name outside the peer patterns": {addr, "source.peer.test", func() *tls.Config {
			outsideCert, outsideKey := ca.Issue(t, dir, "guest.other.test", 5)
			return load(t, outsideCert, outsideKey, ca.File).ClientConfig()
		}},
		"server certificate from another CA": {addr, "source.peer.test", func() *tls.Config {
			return load(t, clientCert, clientKey, other.File).ClientConfig()
		}},
		"dialed name outside the peer patterns": {outsideAddr, "source.other.test", client.ClientConfig},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := get(tc.addr, tc.host, tc.cfg())
			require.Error(t, err)
		})
	}
}

func TestPeerPatterns(t *testing.T) {
	for _, bad := range []string{"*", "*.internal", "a*b*.peer.test", "host.*.test", "Host.peer.test", "-a.peer.test", "a..test", ""} {
		require.Error(t, ValidatePattern(bad), bad)
	}
	pats := []string{"site-a-host-*.peer.example.internal", "lone.example.internal"}
	for _, p := range pats {
		require.NoError(t, ValidatePattern(p))
	}
	for name, want := range map[string]bool{
		"site-a-host-1.peer.example.internal":   true,
		"SITE-A-HOST-22.peer.example.internal.": true,
		"lone.example.internal":                 true,
		"site-b-host-1.peer.example.internal":   false,
		"x.site-a-host-1.peer.example.internal": false,
		"site-a-host-1.other.example.internal":  false,
		"lone2.example.internal":                false,
		"":                                      false,
	} {
		require.Equal(t, want, MatchPeer(pats, name), name)
	}
}

func TestCertificateReload(t *testing.T) {
	dir := t.TempDir()
	ca := peertlstest.NewCA(t, dir, "peers")
	certFile, keyFile := ca.Issue(t, dir, "host.peer.test", 2)
	c := load(t, certFile, keyFile, ca.File)
	first, err := c.certificate()
	require.NoError(t, err)

	ca.Issue(t, dir, "host.peer.test", 3)
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(certFile, later, later))
	rotated, err := c.certificate()
	require.NoError(t, err)
	require.NotEqual(t, first.Leaf.SerialNumber, rotated.Leaf.SerialNumber)

	require.NoError(t, os.WriteFile(certFile, []byte("partial"), 0600))
	require.NoError(t, os.Chtimes(certFile, later.Add(time.Minute), later.Add(time.Minute)))
	kept, err := c.certificate()
	require.NoError(t, err)
	require.Equal(t, rotated, kept, "a bad rotation keeps the previous certificate")
}
