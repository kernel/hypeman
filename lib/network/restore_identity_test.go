package network

import (
	"os"
	"slices"
	"testing"

	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/require"
)

type frozenIdentities []Allocation

func (s frozenIdentities) NetworkNameExists(name, excludeID string) bool {
	return nameExistsInAllocations(s, name, excludeID)
}

func (s frozenIdentities) NetworkIdentities() []Allocation { return slices.Clone(s) }

func TestSnapshotIdentityReservationDuringPublication(t *testing.T) {
	p := paths.New(t.TempDir())
	m := NewManager(p, &config.Config{}, nil).(*manager)
	m.setDefaultNetwork(newDefaultNetwork("test", "192.0.2.0/29", "192.0.2.1"))
	// Leave only .2 free. The guest will move from .3 to .2 at the swap.
	m.SetIdentitySource(frozenIdentities{
		{InstanceID: "guest", InstanceName: "guest", IP: "192.0.2.3", MAC: "02:00:00:00:00:03"},
		{InstanceID: "four", IP: "192.0.2.4"},
		{InstanceID: "five", IP: "192.0.2.5"},
		{InstanceID: "six", IP: "192.0.2.6"},
	})
	ctx := t.Context()
	target := Allocation{InstanceID: "guest", InstanceName: "guest", IP: "192.0.2.2", MAC: "02:00:00:00:00:02"}
	incoming := AllocateRequest{InstanceID: "incoming", InstanceName: "incoming"}
	release, err := m.ReserveSnapshotIdentity(ctx, target)
	require.NoError(t, err)
	defer release()
	_, _, err = m.ReserveIdentity(ctx, incoming)
	require.ErrorContains(t, err, "no available IPs")
	_, err = m.GetAllocation(ctx, target.InstanceID)
	require.ErrorIs(t, err, os.ErrNotExist, "a reservation is not a published guest")

	// The new metadata is visible on disk but the index still lists .3.
	require.NoError(t, os.MkdirAll(p.InstanceDir(target.InstanceID), 0755))
	require.NoError(t, os.WriteFile(p.InstanceMetadata(target.InstanceID), []byte(`{"Id":"guest","Name":"guest","NetworkEnabled":true,"IP":"192.0.2.2","MAC":"02:00:00:00:00:02"}`), 0644))
	next, done, err := m.ReserveIdentity(ctx, incoming)
	require.NoError(t, err)
	defer done()
	require.Equal(t, "192.0.2.3", next.IP)
	require.NotEqual(t, target.MAC, next.MAC)
}

func TestSnapshotIdentityReservationConflictsWithPendingAddress(t *testing.T) {
	m := NewManager(paths.New(t.TempDir()), &config.Config{}, nil).(*manager)
	m.setDefaultNetwork(newDefaultNetwork("test", "192.0.2.0/29", "192.0.2.1"))
	ctx := t.Context()
	pending, done, err := m.ReserveIdentity(ctx, AllocateRequest{InstanceID: "incoming", InstanceName: "incoming"})
	require.NoError(t, err)
	target := Allocation{InstanceID: "guest", InstanceName: "guest", IP: pending.IP, MAC: "02:01:00:00:00:01"}
	_, err = m.ReserveSnapshotIdentity(ctx, target)
	require.ErrorIs(t, err, ErrIdentityInUse)
	target.IP, target.MAC = "192.0.2.2", pending.MAC
	if target.IP == pending.IP {
		target.IP = "192.0.2.3"
	}
	_, err = m.ReserveSnapshotIdentity(ctx, target)
	require.ErrorIs(t, err, ErrIdentityInUse)
	done()
	target.IP = pending.IP
	release, err := m.ReserveSnapshotIdentity(ctx, target)
	require.NoError(t, err)
	release()
	require.Empty(t, m.pendingAllocations)
}
