package config

import (
	"strings"
	"testing"
)

func TestValidatePeering(t *testing.T) {
	peering := func(addr string) PeeringConfig {
		return PeeringConfig{ListenAddress: addr, CertFile: "host.crt", KeyFile: "host.key", CAFile: "ca.pem", Peers: []string{"host-*.peer.example.internal"}}
	}
	withPeers := func(peers ...string) PeeringConfig {
		p := peering("10.0.0.5:4974")
		p.Peers = peers
		return p
	}
	for _, tt := range []struct {
		name    string
		peering PeeringConfig
		want    string
	}{
		{"disabled", PeeringConfig{}, ""},
		{"RFC 1918", peering("10.0.0.5:4974"), ""},
		{"shared address space", peering("100.64.1.2:4974"), ""},
		{"IPv6 unique local", peering("[fd00::5]:4974"), ""},
		{"loopback", peering("127.0.0.1:4974"), ""},
		{"dial only", peering(""), ""},
		{"wildcard", peering("0.0.0.0:4974"), "must be a private or loopback IP address"},
		{"all interfaces", peering(":4974"), "must be a private or loopback IP address"},
		{"public", peering("203.0.113.5:4974"), "must be a private or loopback IP address"},
		{"hostname", peering("peer.example.com:4974"), "must be a private or loopback IP address"},
		{"no port", peering("10.0.0.5"), "peering.listen_address"},
		{"without credentials", PeeringConfig{ListenAddress: "10.0.0.5:4974", Peers: []string{"a.peer.internal"}}, "are all required"},
		{"without peers", withPeers(), "are all required"},
		{"broad pattern", withPeers("*.internal"), "peering.peers[0]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.Peering = tt.peering
			err := cfg.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected error containing %q, got %v", tt.want, err)
			}
		})
	}
}
