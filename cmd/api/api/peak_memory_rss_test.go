package api

import (
	"encoding/json"
	"testing"

	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/vm_metrics"
	"github.com/stretchr/testify/require"
)

func TestPeakMemoryRSSOAPIMapping(t *testing.T) {
	peak := int64(1234)
	inst := instanceToOAPI(instances.Instance{StoredMetadata: instances.StoredMetadata{PeakMemoryRSSBytes: peak}})
	require.NotNil(t, inst.PeakMemoryRssBytes)
	require.Equal(t, peak, *inst.PeakMemoryRssBytes)

	stats := vmStatsToOAPI(&vm_metrics.VMStats{PeakMemoryRSSBytes: uint64(peak)})
	require.NotNil(t, stats.PeakMemoryRssBytes)
	require.Equal(t, peak, *stats.PeakMemoryRssBytes)

	zeroInstance := instanceToOAPI(instances.Instance{})
	zeroStats := vmStatsToOAPI(&vm_metrics.VMStats{})
	instanceJSON, err := json.Marshal(zeroInstance)
	require.NoError(t, err)
	statsJSON, err := json.Marshal(zeroStats)
	require.NoError(t, err)
	require.NotContains(t, string(instanceJSON), "peak_memory_rss_bytes")
	require.NotContains(t, string(statsJSON), "peak_memory_rss_bytes")
}
