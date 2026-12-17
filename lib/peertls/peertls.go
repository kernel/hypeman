// Package peertls holds the mutual TLS credentials hypeman hosts use on the
// host-to-host peering channel, and the name patterns that decide which hosts
// are peers.
package peertls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// Credentials are this host's certificate, used both to serve and to dial peers,
// the CA that issues every peer's certificate, and the name patterns a peer's
// certificate must match. The certificate needs both the server and client
// authentication extended key usages.
type Credentials struct {
	certFile, keyFile string
	peers             *x509.CertPool
	patterns          []string

	mu      sync.Mutex
	cert    *tls.Certificate
	modTime [2]time.Time
}

// Load reads the certificate, key and peer CA. The certificate and key are read
// again when either file changes, so rotation needs no restart. patterns must
// already be valid; see ValidatePattern.
func Load(certFile, keyFile, caFile string, patterns []string) (*Credentials, error) {
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read peer CA: %w", err)
	}
	peers := x509.NewCertPool()
	if !peers.AppendCertsFromPEM(pem) {
		return nil, errors.New("peer CA file contains no certificates")
	}
	c := &Credentials{certFile: certFile, keyFile: keyFile, peers: peers, patterns: patterns}
	if _, err := c.certificate(); err != nil {
		return nil, err
	}
	return c, nil
}

// ServerConfig requires every client to present a certificate issued by the peer
// CA for a name that matches a peer pattern.
func (c *Credentials) ServerConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs:  c.peers,
		VerifyConnection: func(cs tls.ConnectionState) error {
			for _, name := range cs.PeerCertificates[0].DNSNames {
				if MatchPeer(c.patterns, name) {
					return nil
				}
			}
			return errors.New("peer certificate name matches no peer pattern")
		},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return c.certificate()
		},
	}
}

// ClientConfig trusts only servers whose certificate the peer CA issued for the
// dialed name, and refuses a dialed name that matches no peer pattern.
func (c *Credentials) ClientConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    c.peers,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if !MatchPeer(c.patterns, cs.ServerName) {
				return fmt.Errorf("%q matches no peer pattern", cs.ServerName)
			}
			return nil
		},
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

// ValidatePattern checks a peer name pattern. A pattern is a DNS name whose first
// label may hold one "*", which matches within that label only. A wildcard
// pattern needs at least two more labels, so "*" or "*.internal" is refused.
func ValidatePattern(pattern string) error {
	labels := strings.Split(pattern, ".")
	for i, label := range labels {
		valid := label != "" && len(label) <= 63 && label[0] != '-' && label[len(label)-1] != '-'
		for _, r := range label {
			valid = valid && (r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '*' && i == 0)
		}
		if !valid {
			return fmt.Errorf("invalid peer pattern %q: labels are lowercase letters, digits and hyphens, with \"*\" only in the first label", pattern)
		}
	}
	if stars := strings.Count(labels[0], "*"); stars > 1 || stars == 1 && len(labels) < 3 {
		return fmt.Errorf("invalid peer pattern %q: one \"*\" at most, followed by at least two labels", pattern)
	}
	return nil
}

// MatchPeer reports whether name matches one of patterns. Matching ignores case
// and a trailing dot.
func MatchPeer(patterns []string, name string) bool {
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	first, rest, _ := strings.Cut(name, ".")
	for _, pattern := range patterns {
		pFirst, pRest, _ := strings.Cut(pattern, ".")
		if pRest != rest {
			continue
		}
		prefix, suffix, wild := strings.Cut(pFirst, "*")
		if first == pFirst || wild && first != "" && len(first) >= len(prefix)+len(suffix) && strings.HasPrefix(first, prefix) && strings.HasSuffix(first, suffix) {
			return true
		}
	}
	return false
}
