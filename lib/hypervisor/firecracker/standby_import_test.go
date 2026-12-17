package firecracker

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/stretchr/testify/require"
)

func writeState(t *testing.T, stage string, paths ...string) {
	t.Helper()
	body := []byte(strings.Join(paths, "\x00"))
	state := snapshotStatePath(filepath.Join(stage, "snapshots", "snapshot-latest"))
	require.NoError(t, os.MkdirAll(filepath.Dir(state), 0700))
	require.NoError(t, os.WriteFile(state, binary.LittleEndian.AppendUint64(body, firecrackerSnapshotCRC64(body)), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(stage, restoreMetadataFile), []byte(`{}`), 0600))
}

// An unjailed import must refuse a state that still names paths absent on this
// host after the data directory is rebased.
func TestRebaseStandbyImportChecksTargetDisks(t *testing.T) {
	cfg := hypervisor.VMConfig{
		VsockSocket: "/var/lib/hypemaN/guests/abc/vsock.sock",
		Disks: []hypervisor.DiskConfig{
			{Path: "/var/lib/hypemaN/images/content/aa/rootfs.erofs"},
			{Path: "/var/lib/hypemaN/guests/abc/overlay.raw"},
		},
	}
	stage := t.TempDir()
	writeState(t, stage, "/var/lib/hypeman/images/content/aa/rootfs.erofs", "/var/lib/hypeman/guests/abc/overlay.raw")
	require.NoError(t, RebaseStandbyImport(stage, "/var/lib/hypeman", "/var/lib/hypemaN", false, cfg))

	stage = t.TempDir()
	writeState(t, stage, "/var/lib/hypeman/images/legacy/rootfs.erofs", "/var/lib/hypeman/guests/abc/overlay.raw")
	require.ErrorContains(t, RebaseStandbyImport(stage, "/var/lib/hypeman", "/var/lib/hypemaN", false, cfg), "does not reference target disk")
}
