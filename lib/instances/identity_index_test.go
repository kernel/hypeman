package instances

import (
	"os"
	"testing"

	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/require"
)

func TestIdentityIndexTracksPublishedMetadata(t *testing.T) {
	ctx := t.Context()
	p := paths.New(t.TempDir())
	m := newForkAdmissionManager(p)
	meta := &metadata{StoredMetadata: StoredMetadata{Id: "one", Name: "guest", NetworkEnabled: true, IP: "10.64.0.2", MAC: "02:00:00:00:00:01"}}
	require.Error(t, m.saveMetadata(meta), "missing destination directory")
	require.False(t, m.identities.hasName(meta.Name))
	require.NoError(t, m.ensureDirectories(meta.Id))
	require.NoError(t, m.saveMetadata(meta))
	require.True(t, m.identities.hasName(meta.Name))

	// Reload from disk, then change the address without changing the ID.
	m = newForkAdmissionManager(p)
	require.NotNil(t, m.identities)
	require.ErrorIs(t, m.checkForkName(ctx, meta.Name, "snapshot_create", false), ErrAlreadyExists)
	exists, err := m.networkManager.NameExists(ctx, meta.Name, meta.Id)
	require.NoError(t, err)
	require.False(t, exists)
	_, _, err = m.networkManager.ReserveIdentity(ctx, network.AllocateRequest{InstanceID: "two", InstanceName: meta.Name})
	require.ErrorIs(t, err, network.ErrNameExists)
	meta.IP = "10.64.0.3"
	require.NoError(t, m.saveMetadata(meta))
	require.Equal(t, []network.Allocation{{InstanceID: meta.Id, InstanceName: meta.Name, IP: meta.IP, MAC: meta.MAC}}, m.identities.NetworkIdentities())

	// Deleting one of two pre-existing duplicate names must not free the other.
	require.NoError(t, m.ensureDirectories("two"))
	require.NoError(t, m.saveMetadata(&metadata{StoredMetadata: StoredMetadata{Id: "two", Name: meta.Name}}))
	require.NoError(t, m.deleteInstanceData(meta.Id))
	require.Empty(t, m.identities.NetworkIdentities())
	require.ErrorIs(t, m.checkForkName(ctx, meta.Name, "snapshot_create", true), ErrAlreadyExists)
	require.NoError(t, m.deleteInstanceData("two"))
	require.NoError(t, m.checkForkName(ctx, meta.Name, "snapshot_create", true))
}

func TestIdentityIndexFallsBackOnIncompleteInventory(t *testing.T) {
	p := paths.New(t.TempDir())
	require.NoError(t, os.MkdirAll(p.InstanceDir("unreadable"), 0755))
	require.NoError(t, os.WriteFile(p.InstanceMetadata("unreadable"), []byte("{"), 0644))
	m := newForkAdmissionManager(p)
	require.Nil(t, m.identities)
	meta := &metadata{StoredMetadata: StoredMetadata{Id: "unreadable", Name: "repaired", NetworkEnabled: true, IP: "10.64.0.2", MAC: "02:00:00:00:00:01"}}
	require.NoError(t, writeMetadataFile(p.InstanceMetadata(meta.Id), meta))
	require.ErrorIs(t, m.checkForkName(t.Context(), meta.Name, "snapshot_create", false), ErrAlreadyExists)
	exists, err := m.networkManager.NameExists(t.Context(), meta.Name, "")
	require.NoError(t, err)
	require.True(t, exists)
}

func TestIdentityIndexIncludesPendingNetworkNames(t *testing.T) {
	m := newForkAdmissionManager(paths.New(t.TempDir()))
	ctx := t.Context()
	_, release, err := m.networkManager.ReserveIdentity(ctx, network.AllocateRequest{InstanceID: "pending", InstanceName: "pending-name"})
	require.NoError(t, err)
	require.ErrorIs(t, m.checkForkName(ctx, "pending-name", "snapshot_create", true), ErrAlreadyExists)
	release()
	require.NoError(t, m.checkForkName(ctx, "pending-name", "snapshot_create", true))
}

// Once the record is gone the guest cannot be found to retry its delete.
func TestIdentityIndexForgetsHalfDeletedGuest(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	m := newForkAdmissionManager(paths.New(t.TempDir()))
	require.NoError(t, m.ensureDirectories("one"))
	require.NoError(t, m.saveMetadata(&metadata{StoredMetadata: StoredMetadata{Id: "one", Name: "guest"}}))
	logs := m.paths.InstanceLogs("one")
	require.NoError(t, os.WriteFile(m.paths.InstanceAppLog("one"), nil, 0644))
	require.NoError(t, os.Chmod(logs, 0555))
	t.Cleanup(func() { _ = os.Chmod(logs, 0755) })
	require.Error(t, m.deleteInstanceData("one"))
	require.NoFileExists(t, m.paths.InstanceMetadata("one"))
	require.False(t, m.identities.hasName("guest"))
}
