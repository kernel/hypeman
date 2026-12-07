package snapshottransfer

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/kernel/hypeman/lib/logger"
	snapshotstore "github.com/kernel/hypeman/lib/snapshot"
)

func importReceivesChunks(status string) bool {
	return status == SessionStatusCreated || status == SessionStatusReceiving
}

func importInProgress(status string) bool {
	return status == SessionStatusFinalizing || status == SessionStatusPreparing
}

func (m *manager) CompleteImportSession(_ context.Context, sessionID string) (*ImportSession, error) {
	return m.queueImport(sessionID, SessionStatusFinalizing)
}

func (m *manager) PrepareImportedStandby(_ context.Context, sessionID string) (*ImportSession, error) {
	return m.queueImport(sessionID, SessionStatusPreparing)
}

func (m *manager) queueImport(sessionID, status string) (*ImportSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	rec, err := m.store.LoadSession(sessionID)
	if err != nil {
		return nil, err
	}
	if status == SessionStatusPreparing && rec.Snapshot.Kind != snapshotstore.SnapshotKindStandby {
		return nil, fmt.Errorf("%w: paused preparation requires a standby snapshot", ErrConflict)
	}
	if rec.Status == SessionStatusPrepared || rec.Status == status ||
		(status == SessionStatusFinalizing && rec.Status == SessionStatusCompleted) {
		session := toImportSession(rec)
		return &session, nil
	}
	if importInProgress(rec.Status) || rec.Status == SessionStatusCancelled {
		return nil, fmt.Errorf("%w: session is %s", ErrConflict, rec.Status)
	}
	if len(rec.CommittedChunks) != len(rec.Manifest.Chunks) {
		return nil, fmt.Errorf("%w: session has missing chunks", ErrConflict)
	}
	if !m.started {
		return nil, fmt.Errorf("import workers are not running")
	}
	rec.Status = status
	rec.Error = ""
	rec.UpdatedAt = time.Now()
	if err := m.store.SaveSession(rec); err != nil {
		return nil, err
	}
	enqueueJob(m.workerCtx, m.importQueue, rec.ID)
	session := toImportSession(rec)
	return &session, nil
}

func (m *manager) importWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-m.importQueue:
			if err := m.processImport(ctx, id); err != nil {
				logger.FromContext(ctx).ErrorContext(ctx, "snapshot import failed", "session_id", id, "error", err)
			}
		}
	}
}

func (m *manager) processImport(ctx context.Context, id string) error {
	rec, err := m.store.LoadSession(id)
	if err != nil || !importInProgress(rec.Status) {
		return err
	}

	snap, err := m.materializeSnapshot(ctx, rec)
	if err == nil {
		rec.ImportedSnapshotID = snap.Id
		if rec.Status == SessionStatusPreparing {
			rec.PreparedCopy, err = m.instances.ImportStandbyCopy(ctx, snap.Id)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	switch {
	case err != nil:
		rec.Status = SessionStatusFailed
		rec.Error = err.Error()
	case rec.PreparedCopy != nil:
		rec.Status = SessionStatusPrepared
	default:
		rec.Status = SessionStatusCompleted
	}
	rec.UpdatedAt = time.Now()
	if saveErr := m.store.SaveSession(rec); saveErr != nil {
		return saveErr
	}
	if snap != nil {
		if cleanupErr := os.RemoveAll(m.paths.SnapshotImportSessionChunksDir(id)); cleanupErr != nil {
			logger.FromContext(ctx).WarnContext(ctx, "failed to remove imported chunks", "session_id", id, "error", cleanupErr)
		}
	}
	return err
}
