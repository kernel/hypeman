package config

import (
	"strings"
	"testing"
)

func TestValidateStandbyTransfer(t *testing.T) {
	transfer := func(addr string) StandbyTransferConfig {
		return StandbyTransferConfig{ListenAddress: addr, CertFile: "host.crt", KeyFile: "host.key", CAFile: "peers.pem"}
	}
	for _, tt := range []struct {
		name     string
		transfer StandbyTransferConfig
		want     string
	}{
		{"disabled", StandbyTransferConfig{}, ""},
		{"RFC 1918", transfer("10.0.0.5:4974"), ""},
		{"shared address space", transfer("100.64.1.2:4974"), ""},
		{"IPv6 unique local", transfer("[fd00::5]:4974"), ""},
		{"loopback", transfer("127.0.0.1:4974"), ""},
		{"wildcard", transfer("0.0.0.0:4974"), "must be a private or loopback IP address"},
		{"all interfaces", transfer(":4974"), "must be a private or loopback IP address"},
		{"public", transfer("203.0.113.5:4974"), "must be a private or loopback IP address"},
		{"hostname", transfer("peer.example.com:4974"), "must be a private or loopback IP address"},
		{"no port", transfer("10.0.0.5"), "standby_transfer.listen_address"},
		{"without credentials", StandbyTransferConfig{ListenAddress: "10.0.0.5:4974"}, "cert_file, key_file and ca_file are required"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.StandbyTransfer = tt.transfer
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

func TestValidateStandbyImportNeedsTransferCredentials(t *testing.T) {
	cfg := defaultConfig()
	cfg.Instances.StandbyImportSources = []string{"https://peer.example.com:4974"}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "required with instances.standby_import_sources") {
		t.Fatalf("expected missing credentials error, got %v", err)
	}
	cfg.StandbyTransfer = StandbyTransferConfig{CertFile: "host.crt", KeyFile: "host.key", CAFile: "peers.pem"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
}
