package instances

import (
	"context"
	"errors"

	"github.com/kernel/hypeman/lib/logger"
)

// ObservePeakMemoryRSS persists a newly observed RSS high-water mark. Equal or
// lower readings return without taking the instance lock or writing metadata.
// Contended locks return without blocking so scrapes never stall behind
// lifecycle operations.
func (m *manager) ObservePeakMemoryRSS(ctx context.Context, id string, rssBytes int64) {
	if rssBytes <= 0 {
		return
	}
	if cached, ok := m.peakMemoryRSS.Load(id); ok && rssBytes <= cached.(int64) {
		return
	}

	lock := m.getInstanceLock(id)
	if !lock.TryLock() {
		return
	}
	defer lock.Unlock()

	meta, err := m.loadMetadata(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			m.instanceLocks.CompareAndDelete(id, lock)
		}
		return
	}
	if rssBytes > meta.PeakMemoryRSSBytes {
		meta.PeakMemoryRSSBytes = rssBytes
		if err := m.saveMetadata(meta); err != nil {
			logger.FromContext(ctx).WarnContext(ctx, "failed to persist peak memory RSS", "instance_id", id, "error", err)
			return
		}
	}
	m.peakMemoryRSS.Store(id, meta.PeakMemoryRSSBytes)
}
