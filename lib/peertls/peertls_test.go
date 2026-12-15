package peertls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	file string
}

func newTestCA(t *testing.T, dir, name string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	file := filepath.Join(dir, name+".pem")
	require.NoError(t, os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	return testCA{cert, key, file}
}

// issue writes a certificate for host that is valid for both server and client use.
func (ca testCA) issue(t *testing.T, dir, host string, serial int64) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{host}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	certFile, keyFile = filepath.Join(dir, host+".crt"), filepath.Join(dir, host+".key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600))
	return certFile, keyFile
}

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
	ca, other := newTestCA(t, dir, "peers"), newTestCA(t, dir, "other")
	serverCert, serverKey := ca.issue(t, dir, "source", 2)
	clientCert, clientKey := ca.issue(t, dir, "target", 3)
	server := load(t, serverCert, serverKey, ca.file)
	client := load(t, clientCert, clientKey, ca.file)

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
		otherCert, otherKey := other.issue(t, dir, "intruder", 4)
		_, err := get(url, load(t, otherCert, otherKey, ca.file).ClientConfig())
		require.Error(t, err)
	})
	t.Run("server certificate from another CA", func(t *testing.T) {
		_, err := get(url, load(t, clientCert, clientKey, other.file).ClientConfig())
		require.Error(t, err)
	})
}

func TestCertificateReload(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t, dir, "peers")
	certFile, keyFile := ca.issue(t, dir, "host", 2)
	c := load(t, certFile, keyFile, ca.file)
	first, err := c.certificate()
	require.NoError(t, err)

	ca.issue(t, dir, "host", 3)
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
