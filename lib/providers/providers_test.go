package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	snapshotstore "github.com/kernel/hypeman/lib/snapshot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotDefaultsFromConfigDisabledReturnsNilCompression(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Snapshot: config.SnapshotConfig{
			CompressionDefault: config.SnapshotCompressionDefaultConfig{
				Enabled:   false,
				Algorithm: "lz4",
				Level:     intPtr(7),
			},
		},
	}

	defaults := snapshotDefaultsFromConfig(cfg)
	assert.Nil(t, defaults.Compression)
}

func TestSnapshotDefaultsFromConfigPreservesLevelForLZ4(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Snapshot: config.SnapshotConfig{
			CompressionDefault: config.SnapshotCompressionDefaultConfig{
				Enabled:   true,
				Algorithm: "lz4",
				Level:     intPtr(7),
			},
		},
	}

	defaults := snapshotDefaultsFromConfig(cfg)
	require.NotNil(t, defaults.Compression)
	assert.True(t, defaults.Compression.Enabled)
	assert.Equal(t, snapshotstore.SnapshotCompressionAlgorithmLz4, defaults.Compression.Algorithm)
	require.NotNil(t, defaults.Compression.Level)
	assert.Equal(t, 7, *defaults.Compression.Level)
}

func TestSnapshotDefaultsFromConfigKeepsZstdLevel(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Snapshot: config.SnapshotConfig{
			CompressionDefault: config.SnapshotCompressionDefaultConfig{
				Enabled:   true,
				Algorithm: "zstd",
				Level:     intPtr(5),
			},
		},
	}

	defaults := snapshotDefaultsFromConfig(cfg)
	require.NotNil(t, defaults.Compression)
	require.NotNil(t, defaults.Compression.Level)
	assert.Equal(t, 5, *defaults.Compression.Level)
}

func TestBuilderRegistryURLRewritesLoopbackSpellings(t *testing.T) {
	cfg := &config.Config{Network: config.NetworkConfig{SubnetCIDR: "10.100.0.0/16"}}
	networkManager := network.NewManager(paths.New(t.TempDir()), cfg, nil)
	defaultNetwork, err := networkManager.EffectiveDefaultNetwork()
	require.NoError(t, err)
	gateway := defaultNetwork.Gateway

	for registryURL, want := range map[string]string{
		"":                          gateway + ":4973",
		"localhost:5000":            gateway + ":5000",
		"127.0.0.1:4973":            gateway + ":4973",
		"[::1]:4973":                gateway + ":4973",
		"http://localhost:4973":     gateway + ":4973",
		"http://[::1]:4973":         gateway + ":4973",
		"https://localhost:4973":    "https://localhost:4973",
		"registry.example.com:4973": "registry.example.com:4973",
	} {
		resolved, err := builderRegistryURL(registryURL, networkManager)
		require.NoError(t, err)
		assert.Equal(t, want, resolved, registryURL)
	}
}

// config.Load cannot import lib/network, so check that both agree on the gateway.
func TestRegistryAtDefaultGatewayDerivesInsecure(t *testing.T) {
	for name, networkYAML := range map[string]string{
		"default subnet":  "",
		"custom subnet":   "network:\n  subnet_cidr: 172.30.5.0/24\n",
		"unmasked subnet": "network:\n  subnet_cidr: 172.30.5.9/24\n",
		"custom gateway":  "network:\n  subnet_cidr: 172.30.5.0/24\n  subnet_gateway: 172.30.5.254\n",
	} {
		t.Run(name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "config.yaml")
			load := func(registryURL string) *config.Config {
				yaml := networkYAML + "registry:\n  url: \"" + registryURL + "\"\n"
				require.NoError(t, os.WriteFile(cfgPath, []byte(yaml), 0600))
				cfg, err := config.Load(cfgPath)
				require.NoError(t, err)
				return cfg
			}
			networkManager := network.NewManager(paths.New(t.TempDir()), load(""), nil)
			defaultNetwork, err := networkManager.EffectiveDefaultNetwork()
			require.NoError(t, err)
			gateway := defaultNetwork.Gateway

			assert.True(t, load(gateway+":4973").Registry.Insecure)
			assert.True(t, load("http://"+gateway+":4973").Registry.Insecure)
			assert.False(t, load("https://"+gateway+":4973").Registry.Insecure)
			assert.False(t, load(gateway+":5000").Registry.Insecure)
		})
	}
}

func intPtr(v int) *int {
	return &v
}

func TestBuilderRegistryURLForCustomPort(t *testing.T) {
	cfg := &config.Config{
		Port: "8080",
		Network: config.NetworkConfig{
			SubnetCIDR: "10.100.0.0/16",
		},
	}
	networkManager := network.NewManager(paths.New(t.TempDir()), cfg, nil)
	defaultNet, err := networkManager.EffectiveDefaultNetwork()
	require.NoError(t, err)

	resolved, err := builderRegistryURLForPort("", "8080", networkManager)
	require.NoError(t, err)
	assert.Equal(t, defaultNet.Gateway+":8080", resolved)
}

// The URL builders receive and registry.insecure must describe the same registry.
func TestBuilderRegistryURLAgreesWithDerivedInsecure(t *testing.T) {
	for name, tt := range map[string]struct {
		yaml     string
		want     string
		insecure bool
	}{
		"empty url with specific listen_address": {"listen_address: 10.0.0.5\nregistry:\n  url: \"\"\n", "10.0.0.5:4973", true},
		"mixed-case http loopback":               {"registry:\n  url: HTTP://localhost:4973\n", "10.100.0.1:4973", true},
		"mixed-case http external":               {"registry:\n  url: Http://registry.example.com:5000\n", "http://registry.example.com:5000", true},
		"mixed-case https loopback":              {"registry:\n  url: HTTPS://localhost:4973\n", "https://localhost:4973", false},
	} {
		t.Run(name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "config.yaml")
			yaml := "network:\n  subnet_cidr: 10.100.0.0/16\n" + tt.yaml
			require.NoError(t, os.WriteFile(cfgPath, []byte(yaml), 0600))
			cfg, err := config.Load(cfgPath)
			require.NoError(t, err)
			networkManager := network.NewManager(paths.New(t.TempDir()), cfg, nil)
			defaultNetwork, err := networkManager.EffectiveDefaultNetwork()
			require.NoError(t, err)

			resolved, err := builderRegistryURLForPort(cfg.Registry.URL, cfg.Port, networkManager)
			require.NoError(t, err)
			// The macOS gateway is fixed and ignores subnet_cidr.
			want := strings.Replace(tt.want, "10.100.0.1", defaultNetwork.Gateway, 1)
			assert.Equal(t, want, resolved)
			assert.Equal(t, tt.insecure, cfg.Registry.Insecure)
		})
	}
}

func TestBuilderRegistryURLRewritesMixedCaseScheme(t *testing.T) {
	cfg := &config.Config{Network: config.NetworkConfig{SubnetCIDR: "10.100.0.0/16"}}
	networkManager := network.NewManager(paths.New(t.TempDir()), cfg, nil)
	defaultNetwork, err := networkManager.EffectiveDefaultNetwork()
	require.NoError(t, err)

	resolved, err := builderRegistryURL("HTTP://localhost:4973", networkManager)
	require.NoError(t, err)
	assert.Equal(t, defaultNetwork.Gateway+":4973", resolved)
}
