package instances

import (
	"os"
	"path/filepath"
	"testing"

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
