package instances

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetInstanceReleasesLookupLocks(t *testing.T) {
	m, _ := newMetadataScanTestManager(t, "abcd1234")
	for _, lookup := range []string{"abcd1234", "abcd", "name-abcd1234"} {
		inst, err := m.GetInstance(t.Context(), lookup)
		require.NoError(t, err)
		require.Equal(t, "abcd1234", inst.Id)
	}
	_, err := m.GetInstance(t.Context(), "missing")
	require.ErrorIs(t, err, ErrNotFound)
	require.Empty(t, m.instanceLocks.entries)
}

func TestInstanceLockLivesThroughLastWaiter(t *testing.T) {
	m := &manager{}
	first, releaseFirst := m.instanceLocks.retain("id")
	first.Lock()
	// A waiter has its reference but has not entered the critical section yet.
	waiter, releaseWaiter := m.instanceLocks.retain("id")
	require.False(t, waiter.TryRLock())
	_, ok := m.tryLockUnlessExporting("id")
	require.False(t, ok)
	first.Unlock()
	releaseFirst()

	waiter.RLock()
	_, ok = m.tryLockUnlessExporting("id")
	require.False(t, ok, "a new writer must still contend with the waiter")
	waiter.RUnlock()
	releaseWaiter()
	require.Empty(t, m.instanceLocks.entries)
}
