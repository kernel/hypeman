package instances

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func snapshotWithPreviousAddress(t *testing.T) (*manager, *Snapshot) {
	t.Helper()
	m := newForkAdmissionManager(paths.New(t.TempDir()))
	const id = "source"
	createStoppedSnapshotSourceFixture(t, m, id, id, m.defaultHypervisor)
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	meta.NetworkEnabled = true
	meta.IP, meta.MAC = "10.64.0.2", "02:00:00:00:00:02"
	require.NoError(t, m.saveMetadata(meta))
	snap, err := m.CreateSnapshot(t.Context(), id, CreateSnapshotRequest{Kind: SnapshotKindStopped})
	require.NoError(t, err)
	meta.IP, meta.MAC = "10.64.0.3", "02:00:00:00:00:03"
	require.NoError(t, m.saveMetadata(meta))
	return m, snap
}

func TestRestoreSnapshotRefusesClaimedIdentity(t *testing.T) {
	for _, tc := range []struct{ name, ip, mac string }{
		{"ip", "10.64.0.2", "02:00:00:00:00:04"},
		{"mac", "10.64.0.4", "02:00:00:00:00:02"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, snap := snapshotWithPreviousAddress(t)
			require.NoError(t, m.ensureDirectories("other"))
			require.NoError(t, m.saveMetadata(&metadata{StoredMetadata: StoredMetadata{
				Id: "other", Name: "other", NetworkEnabled: true, IP: tc.ip, MAC: tc.mac,
			}}))
			_, err := m.RestoreSnapshot(t.Context(), snap.SourceInstanceID, snap.Id, RestoreSnapshotRequest{})
			require.ErrorIs(t, err, ErrInvalidState)
			cur, err := m.loadMetadata(snap.SourceInstanceID)
			require.NoError(t, err)
			require.Equal(t, "10.64.0.3", cur.IP)
			require.NoError(t, m.deleteInstanceData("other"))
			restored, err := m.RestoreSnapshot(t.Context(), snap.SourceInstanceID, snap.Id, RestoreSnapshotRequest{})
			require.NoError(t, err)
			require.Equal(t, "10.64.0.2", restored.IP)
		})
	}
}

func TestRestoreSnapshotFailureKeepsIndexAlignedWithDisk(t *testing.T) {
	m, snap := snapshotWithPreviousAddress(t)
	bad := filepath.Join(m.paths.SnapshotGuestDir(snap.Id), "zzz-fifo")
	require.NoError(t, unix.Mkfifo(bad, 0600))
	_, err := m.RestoreSnapshot(t.Context(), snap.SourceInstanceID, snap.Id, RestoreSnapshotRequest{})
	require.ErrorContains(t, err, "unsupported file type")
	disk, err := m.networkManager.GetAllocation(t.Context(), snap.SourceInstanceID)
	require.NoError(t, err)
	require.NotNil(t, disk)
	require.Equal(t, []network.Allocation{{
		InstanceID: disk.InstanceID, InstanceName: disk.InstanceName, IP: disk.IP, MAC: disk.MAC,
	}}, m.identities.NetworkIdentities())
	require.NoError(t, os.Remove(bad))
	_, err = m.RestoreSnapshot(t.Context(), snap.SourceInstanceID, snap.Id, RestoreSnapshotRequest{})
	require.NoError(t, err)
}

func TestRestoreSnapshotRetainsUncertainAddress(t *testing.T) {
	m, snap := snapshotWithPreviousAddress(t)
	ctx := t.Context()
	rec, err := m.loadSnapshotRecord(snap.Id)
	require.NoError(t, err)
	release, err := m.reserveSnapshotIdentity(ctx, &rec.StoredMetadata)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(m.paths.InstanceMetadata(snap.SourceInstanceID), []byte("{"), 0600))
	err = m.finishSnapshotIdentity(snap.SourceInstanceID, release, os.ErrPermission)
	require.ErrorIs(t, err, os.ErrPermission)
	require.ErrorContains(t, err, "retaining snapshot address")
	target := rec.StoredMetadata
	target.Id = "other"
	_, err = m.reserveSnapshotIdentity(ctx, &target)
	require.ErrorIs(t, err, network.ErrIdentityInUse)
}

func TestRestoreSnapshotCanceledBeforePublication(t *testing.T) {
	m, snap := snapshotWithPreviousAddress(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := m.RestoreSnapshot(ctx, snap.SourceInstanceID, snap.Id, RestoreSnapshotRequest{})
	require.ErrorIs(t, err, context.Canceled)
	current, err := m.loadMetadata(snap.SourceInstanceID)
	require.NoError(t, err)
	require.Equal(t, "10.64.0.3", current.IP)
	_, err = m.RestoreSnapshot(t.Context(), snap.SourceInstanceID, snap.Id, RestoreSnapshotRequest{})
	require.NoError(t, err)
}
