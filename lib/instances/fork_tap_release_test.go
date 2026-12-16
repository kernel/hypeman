package instances

import (
	"context"
	"errors"
	"testing"

	"github.com/kernel/hypeman/lib/network"
	"github.com/stretchr/testify/require"
)

type failingTAPRelease struct {
	network.Manager
	ids []string
	err error
}

func (r *failingTAPRelease) ReleaseByInstanceID(_ context.Context, id string) error {
	r.ids = append(r.ids, id)
	return r.err
}

func createPendingForkWithoutAllocation(t *testing.T, m *manager, fork string) {
	t.Helper()
	savePendingForkFixture(t, m, fork, true, func(stored *StoredMetadata) { stored.NetworkEnabled = true })
	alloc, err := m.networkManager.GetAllocation(t.Context(), fork)
	require.NoError(t, err)
	require.Nil(t, alloc)
}

func TestRecoveryRetriesFailedForkTAPRelease(t *testing.T) {
	m, _ := setupTestManager(t)
	const fork = "fork-tap-busy"
	createPendingForkWithoutAllocation(t, m, fork)
	release := &failingTAPRelease{Manager: m.networkManager, err: errors.New("TAP busy")}
	m.networkManager = release
	m.RecoverInterruptedForks(t.Context())
	stored, err := m.loadMetadata(fork)
	require.NoError(t, err)
	require.True(t, stored.ForkPending)
	release.err = nil
	m.RecoverInterruptedForks(t.Context())
	require.Equal(t, []string{fork, fork}, release.ids)
	require.NoDirExists(t, m.paths.InstanceDir(fork))
}

func TestRejectedForkDoesNotReleaseAnotherGuestsTAP(t *testing.T) {
	m, _ := setupTestManager(t)
	const source = "abcdefgh-source"
	createStoppedSnapshotSourceFixture(t, m, source, source, m.defaultHypervisor)
	meta, err := m.loadMetadata(source)
	require.NoError(t, err)
	meta.NetworkEnabled = true
	require.NoError(t, m.saveMetadata(meta))
	fork, _, err := m.forkInstanceFromStoppedOrStandby(t.Context(), source, ForkInstanceRequest{Name: "child"}, false)
	require.NoError(t, err)
	require.True(t, fork.ForkTAPUnallocated)
	// The allocator refused the name before its BeforeCreateTAP callback.
	release := &failingTAPRelease{Manager: m.networkManager, err: errors.New("TAP belongs to an existing guest")}
	m.networkManager = release
	m.RecoverInterruptedForks(t.Context())
	require.Empty(t, release.ids)
	require.NoDirExists(t, fork.DataDir)
	require.DirExists(t, m.paths.InstanceDir(source))
}
