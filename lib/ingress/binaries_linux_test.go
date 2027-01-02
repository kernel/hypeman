package ingress

import (
	"context"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEmbeddedCaddyAcceptsGeneratedConfig(t *testing.T) {
	generator, p, cleanup := setupTestGenerator(t)
	defer cleanup()
	generator.acme = ACMEConfig{
		Email: "admin@example.com", DNSProvider: DNSProviderCloudflare,
		CloudflareAPIToken: "0123456789012345678901234567890123456789",
	}
	ingresses := []Ingress{{
		ID:   "ing-1",
		Name: "ing-1",
		Rules: []IngressRule{{
			Match:  IngressMatch{Hostname: "{instance}.example.com", Port: 443},
			Target: IngressTarget{Instance: "{instance}", Port: 8080},
			TLS:    true,
		}},
	}}
	require.NoError(t, generator.WriteConfig(context.Background(), ingresses))

	caddy, err := GetCaddyBinaryPath(p)
	require.NoError(t, err)
	output, err := exec.Command(caddy, "validate", "--config", p.CaddyConfig()).CombinedOutput()
	require.NoError(t, err, "%s", output)
}
