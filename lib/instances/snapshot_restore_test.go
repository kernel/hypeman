package instances

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestRestoreSnapshotPreservesGuestOnCopyFailure(t *testing.T) {
	m, _ := setupTestManager(t)
	const id = "restore-failure"
	createStoppedSnapshotSourceFixture(t, m, id, id, m.defaultHypervisor)
	snap, err := m.CreateSnapshot(t.Context(), id, CreateSnapshotRequest{Kind: SnapshotKindStopped})
	require.NoError(t, err)
	overlay := m.paths.InstanceOverlay(id)
	require.NoError(t, os.WriteFile(overlay, []byte("newer data"), 0644))
	original, err := os.ReadFile(m.paths.InstanceMetadata(id))
	require.NoError(t, err)

	// A late copy failure, even as root, after both metadata and overlay were copied.
	payload := m.paths.SnapshotGuestDir(snap.Id)
	bad := filepath.Join(payload, "zzz-fifo")
	require.NoError(t, unix.Mkfifo(bad, 0600))
	_, err = m.RestoreSnapshot(t.Context(), id, snap.Id, RestoreSnapshotRequest{})
	require.ErrorContains(t, err, "unsupported file type")
	data, err := os.ReadFile(overlay)
	require.NoError(t, err)
	require.Equal(t, "newer data", string(data))
	got, err := os.ReadFile(m.paths.InstanceMetadata(id))
	require.NoError(t, err)
	require.Equal(t, original, got)
	entries, err := os.ReadDir(m.paths.SnapshotRestoreStagingDir())
	require.NoError(t, err)
	require.Empty(t, entries)

	require.NoError(t, os.Remove(bad))
	_, err = m.RestoreSnapshot(t.Context(), id, snap.Id, RestoreSnapshotRequest{})
	require.NoError(t, err)
	data, err = os.ReadFile(overlay)
	require.NoError(t, err)
	require.Equal(t, "overlay", string(data))
}

func TestRestoreSnapshotRejectsMissingOverlay(t *testing.T) {
	m, _ := setupTestManager(t)
	const id = "incomplete-snapshot"
	createStoppedSnapshotSourceFixture(t, m, id, id, m.defaultHypervisor)
	snap, err := m.CreateSnapshot(t.Context(), id, CreateSnapshotRequest{Kind: SnapshotKindStopped})
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(m.paths.SnapshotGuestDir(snap.Id), "overlay.raw")))
	_, err = m.RestoreSnapshot(t.Context(), id, snap.Id, RestoreSnapshotRequest{})
	require.Error(t, err)
	require.FileExists(t, m.paths.InstanceOverlay(id))
}

func TestRestoreSnapshotRejectsIncompleteCheckpointBeforeSwap(t *testing.T) {
	m, _ := setupTestManager(t)
	const id = "standby-source"
	// Exercise the file checks even on hosts that cannot launch Firecracker.
	m.vmStarters[hypervisor.TypeFirecracker] = concurrentForkPrepareTestStarter{}
	createStandbySnapshotSourceFixture(t, m, id, id, hypervisor.TypeFirecracker)
	writeGuestFiles(t, m.paths.InstanceSnapshotLatest(id), map[string]string{"memory": "saved memory"})
	snap, err := m.CreateSnapshot(t.Context(), id, CreateSnapshotRequest{Kind: SnapshotKindStandby})
	require.NoError(t, err)
	payload := m.paths.SnapshotGuestDir(snap.Id)
	require.NoError(t, os.WriteFile(m.paths.InstanceOverlay(id), []byte("newer data"), 0644))
	requireRejected := func(message string) {
		t.Helper()
		for _, target := range []State{StateStandby, StateRunning} {
			_, err := m.RestoreSnapshot(t.Context(), id, snap.Id, RestoreSnapshotRequest{TargetState: target})
			require.ErrorContains(t, err, message)
			data, err := os.ReadFile(m.paths.InstanceOverlay(id))
			require.NoError(t, err)
			require.Equal(t, "newer data", string(data))
			require.FileExists(t, filepath.Join(m.paths.InstanceSnapshotLatest(id), "memory"))
		}
	}
	// Firecracker keeps its restore metadata beside the snapshots directory.
	writeGuestFiles(t, payload, map[string]string{"firecracker-config.json": ""})
	requireRejected("firecracker restore metadata")
	writeGuestFiles(t, payload, map[string]string{"firecracker-config.json": "{}"})
	require.NoError(t, os.Remove(filepath.Join(payload, "snapshots", "snapshot-latest", "memory")))
	requireRejected("memory")
	// A disk-only restore does not consume the missing RAM.
	stopped, err := m.RestoreSnapshot(t.Context(), id, snap.Id, RestoreSnapshotRequest{TargetState: StateStopped})
	require.NoError(t, err)
	require.Equal(t, StateStopped, stopped.State)
}

func TestStagedCheckpointRequiresBackendFiles(t *testing.T) {
	for _, tc := range []struct {
		backend hypervisor.Type
		files   map[string]string
	}{
		{hypervisor.TypeFirecracker, map[string]string{"state": "state", "memory": "memory"}},
		{hypervisor.TypeCloudHypervisor, map[string]string{"config.json": "{}", "state.json": "{}", "memory-ranges.zst": "compressed"}},
		{hypervisor.TypeQEMU, map[string]string{"qemu-config.json": "{}", "memory.lz4": "compressed"}},
		{hypervisor.TypeQEMUMicroVM, map[string]string{"qemu-config.json": "{}", "memory": "memory"}},
		{hypervisor.TypeVZ, map[string]string{"config.json": "{}", "machine-state.vzm": "memory"}},
	} {
		t.Run(string(tc.backend), func(t *testing.T) {
			instanceDir := t.TempDir()
			dir := filepath.Join(instanceDir, "snapshot")
			writeGuestFiles(t, dir, tc.files)
			require.NoError(t, validateStagedCheckpoint(instanceDir, dir, tc.backend))
			for name, contents := range tc.files {
				path := filepath.Join(dir, name)
				require.NoError(t, os.Remove(path))
				require.Error(t, validateStagedCheckpoint(instanceDir, dir, tc.backend), "missing %s", name)
				require.NoError(t, os.WriteFile(path, nil, 0600))
				require.Error(t, validateStagedCheckpoint(instanceDir, dir, tc.backend), "empty %s", name)
				if filepath.Ext(name) == ".json" {
					require.NoError(t, os.WriteFile(path, []byte(`{"truncated":`), 0600))
					require.Error(t, validateStagedCheckpoint(instanceDir, dir, tc.backend), "truncated %s", name)
				}
				require.NoError(t, os.WriteFile(path, []byte(contents), 0600))
			}
		})
	}
}
