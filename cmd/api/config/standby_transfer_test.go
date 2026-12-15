package config

import (
	"strings"
	"testing"
)

func TestValidateStandbyTransfer(t *testing.T) {
	files := StandbyTransferConfig{CertFile: "host.crt", KeyFile: "host.key", CAFile: "peers.pem"}
	for _, tt := range []struct {
		name     string
		transfer StandbyTransferConfig
		sources  []string
		want     string
	}{
		{"disabled", StandbyTransferConfig{}, nil, ""},
		{"listener", StandbyTransferConfig{ListenAddress: "10.0.0.5:4974", CertFile: files.CertFile, KeyFile: files.KeyFile, CAFile: files.CAFile}, nil, ""},
		{"importer", files, []string{"https://peer.example.com:4974"}, ""},
		{"listener without credentials", StandbyTransferConfig{ListenAddress: "10.0.0.5:4974"}, nil, "cert_file, key_file and ca_file are required"},
		{"importer without CA", StandbyTransferConfig{CertFile: "host.crt", KeyFile: "host.key"}, []string{"https://peer.example.com:4974"}, "cert_file, key_file and ca_file are required"},
		{"listener without port", StandbyTransferConfig{ListenAddress: "10.0.0.5", CertFile: files.CertFile, KeyFile: files.KeyFile, CAFile: files.CAFile}, nil, "standby_transfer.listen_address"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.StandbyTransfer = tt.transfer
			cfg.Instances.StandbyImportSources = tt.sources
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
