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

// requireIdentityTaken checks every admission path that can hand out a name or address.
func requireIdentityTaken(t *testing.T, m *manager, taken bool) {
	t.Helper()
	ctx := t.Context()
	exists, err := m.networkManager.NameExists(ctx, "guest", "")
	require.NoError(t, err)
	require.Equal(t, taken, exists)
	release, err := m.networkManager.ReserveSnapshotIdentity(ctx, network.Allocation{InstanceID: "new", InstanceName: "new", IP: "10.64.0.2", MAC: "02:00:00:00:00:09"})
	if taken {
		require.ErrorIs(t, err, network.ErrIdentityInUse)
		require.ErrorIs(t, m.checkForkName(ctx, "guest", "snapshot_create", false), ErrAlreadyExists)
		return
	}
	require.NoError(t, err)
	release()
	require.NoError(t, m.checkForkName(ctx, "guest", "snapshot_create", false))
}

func TestIdentityIndexRechecksDamagedRecords(t *testing.T) {
	const good = `{"Id":"one","Name":"guest","NetworkEnabled":true,"IP":"10.64.0.2","MAC":"02:00:00:00:00:01"}`
	const otherID = `{"Id":"two","Name":"guest","NetworkEnabled":true,"IP":"10.64.0.2","MAC":"02:00:00:00:00:01"}`
	write := func(t *testing.T, m *manager, record string) {
		require.NoError(t, os.WriteFile(m.paths.InstanceMetadata("one"), []byte(record), 0644))
	}
	for _, tc := range []struct {
		name, record string
		taken        bool // Before the change.
		change       func(*testing.T, *manager)
		takenAfter   bool
	}{
		{"truncated, repaired", good[:20], false, func(t *testing.T, m *manager) { write(t, m, good) }, true},
		{"other ID, record replaced in two steps", otherID, true, func(t *testing.T, m *manager) {
			require.NoError(t, os.Remove(m.paths.InstanceMetadata("one")))
			requireIdentityTaken(t, m, false)
			write(t, m, good)
		}, true},
		{"truncated, deleted", good[:20], false, func(t *testing.T, m *manager) { require.NoError(t, m.deleteInstanceData("one")) }, false},
		{"truncated, removed by hand", good[:20], false, func(t *testing.T, m *manager) { require.NoError(t, os.RemoveAll(m.paths.InstanceDir("one"))) }, false},
		{"damage elsewhere, repaired", good[:len(good)-1] + `,"Vcpus":"x"}`, true, func(t *testing.T, m *manager) { write(t, m, good) }, true},
		{"damage elsewhere, deleted", good[:len(good)-1] + `,"Vcpus":"x"}`, true, func(t *testing.T, m *manager) { require.NoError(t, m.deleteInstanceData("one")) }, false},
		{"other ID, corrected", otherID, true, func(t *testing.T, m *manager) { write(t, m, good) }, true},
		{"other ID, directory renamed", otherID, true, func(t *testing.T, m *manager) {
			require.NoError(t, os.Rename(m.paths.InstanceDir("one"), m.paths.InstanceDir("two")))
		}, true},
		{"other ID, directory copied then deleted", otherID, true, func(t *testing.T, m *manager) {
			require.NoError(t, os.CopyFS(m.paths.InstanceDir("two"), os.DirFS(m.paths.InstanceDir("one"))))
			require.NoError(t, m.deleteInstanceData("one"))
		}, true},
		{"other ID, deleted", otherID, true, func(t *testing.T, m *manager) { require.NoError(t, m.deleteInstanceData("one")) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := paths.New(t.TempDir())
			for id, record := range map[string]string{"one": tc.record, "healthy": `{"Id":"healthy","Name":"healthy"}`} {
				require.NoError(t, os.MkdirAll(p.InstanceDir(id), 0755))
				require.NoError(t, os.WriteFile(p.InstanceMetadata(id), []byte(record), 0644))
			}
			m := newForkAdmissionManager(p)
			require.NotNil(t, m.identities)
			require.Equal(t, 1, m.identities.names["healthy"])
			requireIdentityTaken(t, m, tc.taken)
			require.Contains(t, m.identities.unsettled, "one")
			tc.change(t, m)
			requireIdentityTaken(t, m, tc.takenAfter)
			require.Empty(t, m.identities.unsettled)
		})
	}
}

// A manager write settles a record without waiting for the next check.
func TestIdentityIndexSettlesRecordOnWrite(t *testing.T) {
	p := paths.New(t.TempDir())
	require.NoError(t, os.MkdirAll(p.InstanceDir("one"), 0755))
	require.NoError(t, os.WriteFile(p.InstanceMetadata("one"), nil, 0644))
	m := newForkAdmissionManager(p)
	require.Contains(t, m.identities.unsettled, "one")
	require.NoError(t, m.saveMetadata(&metadata{StoredMetadata: StoredMetadata{Id: "one", Name: "guest"}}))
	require.Empty(t, m.identities.unsettled)
	require.True(t, m.identities.hasName("guest"))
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
