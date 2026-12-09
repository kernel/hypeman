package instances

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/require"
)

func TestObservePeakMemoryRSS(t *testing.T) {
	p := paths.New(t.TempDir())
	mgr := &manager{paths: p}
	meta := &metadata{StoredMetadata: StoredMetadata{Id: "peak-test"}}
	require.NoError(t, mgr.ensureDirectories(meta.Id))
	require.NoError(t, mgr.saveMetadata(meta))

	// High-water mark advances monotonically and survives restarts.
	mgr.ObservePeakMemoryRSS(context.Background(), meta.Id, 100)
	mgr.ObservePeakMemoryRSS(context.Background(), meta.Id, 50)
	mgr.ObservePeakMemoryRSS(context.Background(), meta.Id, 200)
	(&manager{paths: p}).ObservePeakMemoryRSS(context.Background(), meta.Id, 75)

	stored, err := mgr.loadMetadata(meta.Id)
	require.NoError(t, err)
	require.EqualValues(t, 200, stored.PeakMemoryRSSBytes)
	require.Zero(t, cloneStoredMetadataForSnapshot(stored.StoredMetadata).PeakMemoryRSSBytes)

	// Missing/deleted instance must not retain an entry in instanceLocks.
	mgr.ObservePeakMemoryRSS(context.Background(), "deleted-inst", 1024)
	_, loaded := mgr.instanceLocks.Load("deleted-inst")
	require.False(t, loaded)

	// Contended lock returns without blocking or poisoning the cache.
	lock := mgr.getInstanceLock(meta.Id)
	lock.Lock()
	mgr.ObservePeakMemoryRSS(context.Background(), meta.Id, 512)
	lock.Unlock()
	stored, err = mgr.loadMetadata(meta.Id)
	require.NoError(t, err)
	require.EqualValues(t, 200, stored.PeakMemoryRSSBytes)

	mgr.ObservePeakMemoryRSS(context.Background(), meta.Id, 512)
	stored, err = mgr.loadMetadata(meta.Id)
	require.NoError(t, err)
	require.EqualValues(t, 512, stored.PeakMemoryRSSBytes)

	// Zero peak is omitted from serialized metadata.
	data, err := json.Marshal(StoredMetadata{Id: "zero-peak"})
	require.NoError(t, err)
	require.NotContains(t, string(data), "peak_memory_rss_bytes")
}
