package snapshottransfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/paths"
	snapshotstore "github.com/kernel/hypeman/lib/snapshot"
)

func (m *manager) StartStandbyMove(ctx context.Context, id string, req StartTransferRequest, token string) (*TransferJob, error) {
	if err := ValidateDestination(req.DestinationURL, token); err != nil {
		return nil, err
	}
	if err := paths.ValidatePathComponent(id); err != nil {
		return nil, fmt.Errorf("%w: invalid instance id", ErrInvalidRequest)
	}
	m.moveMu.Lock()
	defer m.moveMu.Unlock()

	records, err := m.store.ListTransfers()
	if err != nil {
		return nil, err
	}
	for _, rec := range records {
		if rec.MoveInstanceID == id && !isTransferTerminal(rec.Status) {
			return nil, fmt.Errorf("%w: a standby move is already in progress", ErrConflict)
		}
	}

	snap, err := m.instances.CaptureStandbyMove(ctx, id)
	if err != nil {
		return nil, err
	}
	job, err := m.startTransfer(ctx, snap.Id, req, token, id)
	if err != nil {
		return nil, errors.Join(err, m.instances.DeleteSnapshot(context.WithoutCancel(ctx), snap.Id))
	}
	return job, nil
}

func (m *manager) GetStandbyMove(ctx context.Context, instanceID, moveID string) (*TransferJob, error) {
	rec, err := m.store.LoadTransfer(moveID)
	if err != nil {
		return nil, err
	}
	if rec.MoveInstanceID == "" || rec.MoveInstanceID != instanceID {
		return nil, ErrTransferNotFound
	}
	job := toTransferJob(rec)
	return &job, nil
}

func (m *manager) RestoreImportedStandby(ctx context.Context, sessionID string) (*instances.Instance, error) {
	session, err := m.store.LoadSession(sessionID)
	if err != nil {
		return nil, err
	}
	if session.Status != SessionStatusCompleted || session.Snapshot.Kind != snapshotstore.SnapshotKindStandby {
		return nil, fmt.Errorf("%w: session must contain a completed standby import", ErrConflict)
	}
	return m.instances.ImportStandbyMove(ctx, session.ImportedSnapshotID)
}

func (m *manager) confirmDestinationStandby(ctx context.Context, rec *TransferRecord) error {
	endpoint := strings.TrimRight(rec.DestinationURL, "/") + "/snapshot-import-sessions/" + rec.DestinationSessionID + "/restore-standby"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+rec.DestinationToken)
	client := *m.httpClient
	client.Timeout = 5 * time.Minute
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("destination standby restore returned HTTP %d", resp.StatusCode)
	}
	var instance struct {
		ID    string          `json:"id"`
		State instances.State `json:"state"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&instance); err != nil {
		return err
	}
	if instance.ID != rec.MoveInstanceID || instance.State != instances.StateStandby {
		return fmt.Errorf("destination did not confirm standby for instance %s", rec.MoveInstanceID)
	}
	rec.DestinationStandby = true
	return m.store.SaveTransfer(rec)
}

func (m *manager) finishTransfer(ctx context.Context, rec *TransferRecord) error {
	if rec.MoveInstanceID != "" {
		if !rec.DestinationStandby {
			if err := m.confirmDestinationStandby(ctx, rec); err != nil {
				return err
			}
		}
		if err := m.instances.CommitStandbyMove(ctx, rec.MoveInstanceID, rec.Snapshot.SourceSnapshotID); err != nil {
			return err
		}
		if err := m.instances.DeleteSnapshot(ctx, rec.Snapshot.SourceSnapshotID); err != nil && !errors.Is(err, instances.ErrSnapshotNotFound) {
			return fmt.Errorf("delete source move snapshot: %w", err)
		}
	}
	now := time.Now()
	rec.Status = StatusCompleted
	rec.CompletedAt = &now
	rec.Error = ""
	rec.DestinationToken = ""
	return m.store.SaveTransfer(rec)
}
