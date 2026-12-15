package peertls

import (
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/peertls/peertlstest"
	"github.com/stretchr/testify/require"
)

func load(t *testing.T, certFile, keyFile, caFile string) *Credentials {
	t.Helper()
	c, err := Load(certFile, keyFile, caFile)
	require.NoError(t, err)
	return c
}

// serve runs handler the way the transfer listener does: the certificate comes
// only from the server config.
func serve(t *testing.T, c *Credentials, handler http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{Handler: handler, TLSConfig: c.ServerConfig()}
	go srv.ServeTLS(ln, "", "")
	t.Cleanup(func() { srv.Close() })
	return "https://" + ln.Addr().String()
}

func get(url string, cfg *tls.Config) (*http.Response, error) {
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 5 * time.Second}
	return client.Get(url)
}

func TestMutualTLS(t *testing.T) {
	dir := t.TempDir()
	ca, other := peertlstest.NewCA(t, dir, "peers"), peertlstest.NewCA(t, dir, "other")
	serverCert, serverKey := ca.Issue(t, dir, "source", 2)
	clientCert, clientKey := ca.Issue(t, dir, "target", 3)
	server := load(t, serverCert, serverKey, ca.File)
	client := load(t, clientCert, clientKey, ca.File)

	peer := make(chan string, 1)
	url := serve(t, server, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer <- r.TLS.PeerCertificates[0].Subject.CommonName
	}))

	resp, err := get(url, client.ClientConfig())
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, "target", <-peer)

	t.Run("client without certificate", func(t *testing.T) {
		_, err := get(url, &tls.Config{RootCAs: client.peers, MinVersion: tls.VersionTLS13})
		require.Error(t, err)
	})
	t.Run("client certificate from another CA", func(t *testing.T) {
		otherCert, otherKey := other.Issue(t, dir, "intruder", 4)
		_, err := get(url, load(t, otherCert, otherKey, ca.File).ClientConfig())
		require.Error(t, err)
	})
	t.Run("server certificate from another CA", func(t *testing.T) {
		_, err := get(url, load(t, clientCert, clientKey, other.File).ClientConfig())
		require.Error(t, err)
	})
}

func TestCertificateReload(t *testing.T) {
	dir := t.TempDir()
	ca := peertlstest.NewCA(t, dir, "peers")
	certFile, keyFile := ca.Issue(t, dir, "host", 2)
	c := load(t, certFile, keyFile, ca.File)
	first, err := c.certificate()
	require.NoError(t, err)

	ca.Issue(t, dir, "host", 3)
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
