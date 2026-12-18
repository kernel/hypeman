//go:build darwin

package providers

import (
	"testing"

	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuilderRegistryURLUsesDarwinEffectiveGateway(t *testing.T) {
	cfg := &config.Config{
		Network: config.NetworkConfig{
			BridgeName:    "vmbr0",
			SubnetCIDR:    "10.100.0.0/16",
			SubnetGateway: "10.100.0.1",
		},
	}
	networkManager := network.NewManager(paths.New(t.TempDir()), cfg, nil)

	for _, registryURL := range []string{"", "localhost:4973", "127.0.0.1:5000"} {
		resolved, err := builderRegistryURL(registryURL, networkManager)
		require.NoError(t, err)
		if registryURL == "127.0.0.1:5000" {
			assert.Equal(t, "192.168.64.1:5000", resolved)
		} else {
			assert.Equal(t, "192.168.64.1:4973", resolved)
		}
	}

	for registryURL, want := range map[string]bool{
		"192.168.64.1:4973":            true,
		"http://192.168.64.1:4973":     true,
		"10.0.0.1:4973":                false,
		"registry.example.com:443":     false,
		"https://registry.example.com": false,
	} {
		onNAT, err := registryOnDefaultNetwork(registryURL, networkManager)
		require.NoError(t, err)
		assert.Equal(t, want, onNAT, registryURL)
	}
}
