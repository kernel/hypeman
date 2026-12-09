package instances

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/require"
)

func TestPeakMemoryRSSHighWaterPersistsAndResetsForSnapshot(t *testing.T) {
	p := paths.New(t.TempDir())
	mgr := &manager{paths: p, instanceLocks: sync.Map{}, peakMemoryRSS: make(map[string]int64)}
	meta := &metadata{StoredMetadata: StoredMetadata{Id: "peak-test"}}
	require.NoError(t, mgr.ensureDirectories(meta.Id))
	require.NoError(t, mgr.saveMetadata(meta))

	mgr.ObservePeakMemoryRSS(context.Background(), meta.Id, 100)
	mgr.ObservePeakMemoryRSS(context.Background(), meta.Id, 50)
	mgr.ObservePeakMemoryRSS(context.Background(), meta.Id, 200)

	stored, err := mgr.loadMetadata(meta.Id)
	require.NoError(t, err)
	require.EqualValues(t, 200, stored.PeakMemoryRSSBytes)

	// A fresh manager represents restore after a process restart; lower samples
	// must not erase the persisted lifetime high-water mark.
	restoredMgr := &manager{paths: p, instanceLocks: sync.Map{}, peakMemoryRSS: make(map[string]int64)}
	restoredMgr.ObservePeakMemoryRSS(context.Background(), meta.Id, 75)
	stored, err = restoredMgr.loadMetadata(meta.Id)
	require.NoError(t, err)
	require.EqualValues(t, 200, stored.PeakMemoryRSSBytes)

	snap := cloneStoredMetadataForSnapshot(stored.StoredMetadata)
	require.Zero(t, snap.PeakMemoryRSSBytes)
}

func TestObservePeakMemoryRSSNonBlockingAndNoDeletedLockLeak(t *testing.T) {
	p := paths.New(t.TempDir())
	mgr := &manager{paths: p, instanceLocks: sync.Map{}, peakMemoryRSS: make(map[string]int64)}

	// Missing/deleted instance must not retain an entry in instanceLocks.
	mgr.ObservePeakMemoryRSS(context.Background(), "deleted-inst", 1024)
	_, loaded := mgr.instanceLocks.Load("deleted-inst")
	require.False(t, loaded)

	// Contended instance lock must return without blocking and without poisoning the cache.
	meta := &metadata{StoredMetadata: StoredMetadata{Id: "busy-inst"}}
	require.NoError(t, mgr.ensureDirectories(meta.Id))
	require.NoError(t, mgr.saveMetadata(meta))
	lock := mgr.getInstanceLock(meta.Id)
	lock.Lock()
	mgr.ObservePeakMemoryRSS(context.Background(), meta.Id, 512)
	lock.Unlock()

	stored, err := mgr.loadMetadata(meta.Id)
	require.NoError(t, err)
	require.Zero(t, stored.PeakMemoryRSSBytes)

	// Subsequent uncontended observation succeeds because the cache wasn't updated while contended.
	mgr.ObservePeakMemoryRSS(context.Background(), meta.Id, 512)
	stored, err = mgr.loadMetadata(meta.Id)
	require.NoError(t, err)
	require.EqualValues(t, 512, stored.PeakMemoryRSSBytes)
}

func TestPeakMemoryRSSMetadataOmitsZero(t *testing.T) {
	data, err := json.Marshal(StoredMetadata{Id: "zero-peak"})
	require.NoError(t, err)
	require.NotContains(t, string(data), "peak_memory_rss_bytes")
}
