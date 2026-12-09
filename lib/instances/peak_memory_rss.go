package instances

import (
	"context"
	"errors"

	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/vm_metrics"
)

func (m *manager) rememberPeakMemoryRSS(id string, rssBytes int64) {
	if rssBytes <= 0 {
		return
	}
	m.peakMemoryRSSMu.Lock()
	if m.peakMemoryRSS == nil {
		m.peakMemoryRSS = make(map[string]int64)
	}
	if rssBytes > m.peakMemoryRSS[id] {
		m.peakMemoryRSS[id] = rssBytes
	}
	m.peakMemoryRSSMu.Unlock()
}

func (m *manager) forgetPeakMemoryRSS(id string) {
	m.peakMemoryRSSMu.Lock()
	delete(m.peakMemoryRSS, id)
	m.peakMemoryRSSMu.Unlock()
}

func sampleLivePeakMemoryRSS(inst *Instance) int64 {
	rssBytes, err := vm_metrics.ReadInstanceMemoryRSSBytes(inst.HypervisorPID, inst.VMStoragePath())
	if err != nil {
		return 0
	}
	return rssBytes
}

func applyPeakMemoryRSS(stored *StoredMetadata, rssBytes int64) {
	if rssBytes > stored.PeakMemoryRSSBytes {
		stored.PeakMemoryRSSBytes = rssBytes
	}
}

// ObservePeakMemoryRSS persists a newly observed RSS high-water mark. Equal or
// lower readings return without taking the instance lock or writing metadata.
// Contended locks return without blocking so scrapes and GET requests never
// stall behind lifecycle operations.
func (m *manager) ObservePeakMemoryRSS(ctx context.Context, id string, rssBytes int64) {
	if rssBytes <= 0 {
		return
	}
	m.peakMemoryRSSMu.Lock()
	cached := m.peakMemoryRSS[id]
	m.peakMemoryRSSMu.Unlock()
	if rssBytes <= cached {
		return
	}

	lock, created := m.loadOrStoreInstanceLock(id)
	if !lock.TryLock() {
		return
	}
	defer lock.Unlock()

	meta, err := m.loadMetadata(id)
	if err != nil {
		if created || errors.Is(err, ErrNotFound) {
			m.instanceLocks.CompareAndDelete(id, lock)
		}
		return
	}
	if rssBytes <= meta.PeakMemoryRSSBytes {
		m.rememberPeakMemoryRSS(id, meta.PeakMemoryRSSBytes)
		return
	}
	meta.PeakMemoryRSSBytes = rssBytes
	if err := m.saveMetadata(meta); err != nil {
		logger.FromContext(ctx).WarnContext(ctx, "failed to persist peak memory RSS", "instance_id", id, "error", err)
		return
	}
	m.rememberPeakMemoryRSS(id, rssBytes)
}
