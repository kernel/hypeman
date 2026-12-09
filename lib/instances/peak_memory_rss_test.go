package instances

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/kernel/hypeman/lib/paths"
	"github.com/stretchr/testify/require"
)

func TestPeakMemoryRSSHighWaterPersistsAndResetsForFork(t *testing.T) {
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

	fork := stored.StoredMetadata
	resetForkPeakMemoryRSS(&fork)
	require.Zero(t, fork.PeakMemoryRSSBytes)
}

func TestPeakMemoryRSSMetadataOmitsZero(t *testing.T) {
	data, err := json.Marshal(StoredMetadata{Id: "zero-peak"})
	require.NoError(t, err)
	require.NotContains(t, string(data), "peak_memory_rss_bytes")
}
