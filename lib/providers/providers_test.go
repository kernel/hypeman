package providers

import (
	"os"
	"testing"

	"github.com/kernel/hypeman/cmd/api/config"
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

func intPtr(v int) *int {
	return &v
}

func TestInstanceManagerCleansInterruptedSnapshotRestore(t *testing.T) {
	p := paths.New(t.TempDir())
	stage := paths.New(p.SnapshotRestoreStagingDir())
	for _, dir := range []*paths.Paths{p, stage} {
		require.NoError(t, os.MkdirAll(dir.InstanceDir("instance"), 0755))
		require.NoError(t, os.WriteFile(dir.InstanceOverlay("instance"), []byte("disk"), 0600))
	}
	cfg := &config.Config{}
	cfg.Limits.MaxOverlaySize = "1GB"
	cfg.Network.MacOSSubnetCIDR = "192.0.2.0/24"
	_, err := ProvideInstanceManager(p, cfg, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.NoDirExists(t, p.SnapshotRestoreStagingDir())
	require.FileExists(t, p.InstanceOverlay("instance"))
}
