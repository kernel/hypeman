package instances

import (
	"context"
	"net"
	"os"
	"testing"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/volumes"
	"github.com/stretchr/testify/require"
)

// writeUnreadableInstance leaves the empty metadata.json a host crash can.
func writeUnreadableInstance(t *testing.T, m *manager, id string) {
	t.Helper()
	require.NoError(t, m.ensureDirectories(id))
	require.NoError(t, os.WriteFile(m.paths.InstanceMetadata(id), nil, 0644))
}

// setupUnreadableTestManager keeps socket paths within macOS's 104-byte limit.
func setupUnreadableTestManager(t *testing.T) *manager {
	t.Helper()
	t.Setenv("TMPDIR", "/tmp")
	m, _ := setupTestManager(t)
	return m
}

func TestDeleteUnreadableInstance(t *testing.T) {
	m := setupUnreadableTestManager(t)
	ctx := context.Background()
	const id = "truncated"
	writeUnreadableInstance(t, m, id)
	vol, err := m.volumeManager.CreateVolume(ctx, volumes.CreateVolumeRequest{Name: "shared", SizeGb: 1})
	require.NoError(t, err)
	for _, instanceID := range []string{id, "other"} {
		require.NoError(t, m.volumeManager.AttachVolume(ctx, vol.Id, volumes.AttachVolumeRequest{InstanceID: instanceID, MountPath: "/data", Readonly: true}))
	}
	_, err = m.listMetadataForReconcile()
	require.Error(t, err, "vGPU reconcile and allocation stop while a record is unreadable")

	inst, err := m.ResolveInstanceIdentity(ctx, id)
	require.NoError(t, err)
	require.Equal(t, id, inst.Id)
	require.Equal(t, StateUnknown, inst.State)
	require.NoError(t, m.DeleteInstance(ctx, inst.Id))

	require.NoDirExists(t, m.paths.InstanceDir(id))
	_, err = m.listMetadataForReconcile()
	require.NoError(t, err)
	vol, err = m.volumeManager.GetVolume(ctx, vol.Id)
	require.NoError(t, err)
	require.Len(t, vol.Attachments, 1)
	require.Equal(t, "other", vol.Attachments[0].InstanceID)
	require.ErrorIs(t, m.DeleteInstance(ctx, id), ErrNotFound)
}

func TestDeleteUnreadableInstanceKeepsLiveGuest(t *testing.T) {
	m := setupUnreadableTestManager(t)
	const id = "live"
	writeUnreadableInstance(t, m, id)
	l, err := net.Listen("unix", m.paths.InstanceSocket(id, hypervisor.SocketNameForType(hypervisor.TypeFirecracker)))
	require.NoError(t, err)
	defer l.Close()

	require.ErrorIs(t, m.DeleteInstance(context.Background(), id), ErrInvalidState)
	require.DirExists(t, m.paths.InstanceDir(id))
	require.NoError(t, l.Close())
	require.NoError(t, m.DeleteInstance(context.Background(), id))
}

// Only a record that was read and does not parse is given up on.
func TestDeleteRetainsInstanceOnMetadataReadError(t *testing.T) {
	m, _ := setupTestManager(t)
	const id = "read-error"
	require.NoError(t, m.ensureDirectories(id))
	require.NoError(t, os.Mkdir(m.paths.InstanceMetadata(id), 0755))

	require.ErrorContains(t, m.DeleteInstance(context.Background(), id), "read metadata")
	require.DirExists(t, m.paths.InstanceDir(id))
}
