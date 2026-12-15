// Package peertls holds the mutual TLS credentials hypeman hosts use for
// host-to-host standby transfers.
package peertls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// Credentials are this host's certificate, used both to serve and to dial peers,
// and the CA that issues every peer's certificate. The certificate needs both the
// server and client authentication extended key usages.
type Credentials struct {
	certFile, keyFile string
	peers             *x509.CertPool

	mu      sync.Mutex
	cert    *tls.Certificate
	modTime [2]time.Time
}

// Load reads the certificate, key and peer CA. The certificate and key are read
// again when either file changes, so rotation needs no restart.
func Load(certFile, keyFile, caFile string) (*Credentials, error) {
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read peer CA: %w", err)
	}
	peers := x509.NewCertPool()
	if !peers.AppendCertsFromPEM(pem) {
		return nil, errors.New("peer CA file contains no certificates")
	}
	c := &Credentials{certFile: certFile, keyFile: keyFile, peers: peers}
	if _, err := c.certificate(); err != nil {
		return nil, err
	}
	return c, nil
}

// ServerConfig requires every client to present a certificate issued by the peer CA.
func (c *Credentials) ServerConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs:  c.peers,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return c.certificate()
		},
	}
}

// ClientConfig trusts only servers whose certificate the peer CA issued.
func (c *Credentials) ClientConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    c.peers,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return c.certificate()
		},
	}
}

// certificate returns the current key pair. A reload that fails, such as one
// that reads a half-written file, keeps serving the previous key pair.
func (c *Credentials) certificate() (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var modTime [2]time.Time
	for i, name := range []string{c.certFile, c.keyFile} {
		info, err := os.Stat(name)
		if err != nil {
			if c.cert != nil {
				return c.cert, nil
			}
			return nil, fmt.Errorf("stat peer certificate: %w", err)
		}
		modTime[i] = info.ModTime()
	}
	if c.cert != nil && modTime == c.modTime {
		return c.cert, nil
	}
	cert, err := tls.LoadX509KeyPair(c.certFile, c.keyFile)
	if err != nil {
		if c.cert != nil {
			return c.cert, nil
		}
		return nil, fmt.Errorf("load peer certificate: %w", err)
	}
	c.cert, c.modTime = &cert, modTime
	return c.cert, nil
}
