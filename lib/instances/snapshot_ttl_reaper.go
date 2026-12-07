package instances

import (
	"context"
	"errors"
	"time"

	"github.com/kernel/hypeman/lib/logger"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// reapExpiredSnapshots deletes snapshots past their expiration time. Instances
// forked from or restored from a snapshot keep their own copy of its payload,
// so they are unaffected. A snapshot that a fork or restore is still reading is
// skipped and deleted on a later sweep.
func (m *manager) reapExpiredSnapshots(ctx context.Context) {
	log := logger.FromContext(ctx)
	snapshots, err := m.snapshotStore().List(nil)
	if err != nil {
		log.ErrorContext(ctx, "snapshot ttl reaper failed to list snapshots", "error", err)
		return
	}

	now := m.nowUTC()
	for i := range snapshots {
		if ctx.Err() != nil {
			return
		}
		if !snapshotExpired(&snapshots[i], now) {
			continue
		}

		id := snapshots[i].Id
		deleted, err := runTTLReaperDelete(ctx, m.instanceTTLReaperDeleteTimeout(), func(ctx context.Context) (bool, error) {
			return m.reapExpiredSnapshot(ctx, id)
		})

		switch {
		case err == nil && deleted:
			m.recordSnapshotTTLReaperDeletion(ctx, "success")
		case err == nil:
			continue
		case errors.Is(err, context.DeadlineExceeded):
			m.recordSnapshotTTLReaperDeletion(ctx, "timeout")
			log.ErrorContext(ctx, "snapshot ttl reaper timed out deleting snapshot", "snapshot_id", id, "error", err)
		case errors.Is(err, ErrSnapshotNotFound):
			m.recordSnapshotTTLReaperDeletion(ctx, "not_found")
		default:
			m.recordSnapshotTTLReaperDeletion(ctx, "error")
			log.ErrorContext(ctx, "snapshot ttl reaper failed to delete snapshot", "snapshot_id", id, "error", err)
		}
	}
}

func (m *manager) reapExpiredSnapshot(ctx context.Context, id string) (bool, error) {
	lock := m.getSnapshotLock(id)
	// A fork or restore is reading the snapshot; retry on the next sweep.
	if !lock.TryLock() {
		return false, nil
	}
	defer lock.Unlock()

	rec, err := m.loadSnapshotRecord(id)
	if err != nil {
		return false, err
	}
	if !snapshotExpired(&rec.Snapshot, m.nowUTC()) {
		return false, nil
	}
	return true, m.deleteSnapshotFn(ctx, id)
}

func snapshotExpired(snapshot *Snapshot, now time.Time) bool {
	return snapshot != nil && snapshot.ExpiresAt != nil && !now.Before(*snapshot.ExpiresAt)
}

func (m *manager) recordSnapshotTTLReaperDeletion(ctx context.Context, status string) {
	if m.metrics == nil {
		return
	}
	m.metrics.snapshotTTLReaperDeletionsTotal.Add(ctx, 1, metric.WithAttributes(attribute.String("status", status)))
}
