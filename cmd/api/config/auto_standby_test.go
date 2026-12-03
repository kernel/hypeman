package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAutoStandbyMaxHold(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration // zero expects a validation error
	}{
		{"10s", 10 * time.Second}, // default
		{"30s", 30 * time.Second},
		{"", 0},
		{"invalid", 0},
		{"0", 0},
		{"-1s", 0},
	} {
		t.Run(tc.value, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.AutoStandby.MaxHold = tc.value
			err := cfg.Validate()
			if tc.want != 0 {
				if err != nil || cfg.AutoStandby.MaxHoldDuration != tc.want {
					t.Fatalf("max_hold = %s, error = %v", cfg.AutoStandby.MaxHoldDuration, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "auto_standby.max_hold") {
				t.Fatalf("expected auto_standby.max_hold validation error, got %v", err)
			}
		})
	}
	if got := defaultConfig().AutoStandby.MaxHold; got != "10s" {
		t.Fatalf("expected default auto_standby.max_hold 10s, got %q", got)
	}
}

func TestLoadAutoStandbyMaxHoldOverrides(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("auto_standby:\n  max_hold: 20s\n"), 0600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	for _, tc := range []struct {
		env  string
		want string
	}{{"", "20s"}, {"45s", "45s"}} {
		t.Run(tc.want, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv("AUTO_STANDBY__MAX_HOLD", tc.env)
			}
			cfg, err := Load(cfgPath)
			if err != nil {
				t.Fatalf("load config: %v", err)
			}
			if cfg.AutoStandby.MaxHold != tc.want {
				t.Fatalf("expected auto_standby.max_hold %q, got %q", tc.want, cfg.AutoStandby.MaxHold)
			}
		})
	}
}
