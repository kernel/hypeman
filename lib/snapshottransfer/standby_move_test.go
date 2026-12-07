package snapshottransfer

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/paths"
	snapshotstore "github.com/kernel/hypeman/lib/snapshot"
	"github.com/stretchr/testify/require"
)

func TestPrepareStandbyImportSurvivesRestart(t *testing.T) {
	p := paths.New(t.TempDir())
	worker := &blockingStandbyImport{started: make(chan struct{}), release: make(chan struct{})}
	mgr := NewManager(p, 1, worker).(*manager)
	// Seed a committed import job as if the daemon stopped after returning 202.
	require.NoError(t, mgr.store.SaveSession(&ImportSessionRecord{
		ID:               "import-1",
		SourceSnapshotID: "source-snapshot",
		Snapshot: SnapshotDescriptor{
			SourceSnapshotID: "source-snapshot",
			SourceInstanceID: "instance-1",
			Kind:             snapshotstore.SnapshotKindStandby,
			SourceHypervisor: hypervisor.TypeFirecracker,
		},
		StoredMetadata: json.RawMessage(`{"ExpiresAt":"2030-01-01T00:00:00Z"}`),
		Status:         SessionStatusPreparing,
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, mgr.Start(ctx))
	select {
	case <-worker.started:
	case <-time.After(5 * time.Second):
		t.Fatal("restore worker did not run")
	}
	session, err := mgr.PrepareImportedStandby(ctx, "import-1")
	require.NoError(t, err)
	require.Equal(t, SessionStatusPreparing, session.Status)
	require.Nil(t, session.PreparedCopy)
	close(worker.release)

	require.Eventually(t, func() bool {
		session, err = mgr.GetImportSession(ctx, "import-1")
		return err == nil && session.Status == SessionStatusPrepared
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, "instance-1", session.PreparedCopy.InstanceID)
	require.Equal(t, "172.29.79.2", session.PreparedCopy.IP)
	record, err := snapshotstore.NewStore(p).LoadRecord(*session.ImportedSnapshotID)
	require.NoError(t, err)
	require.JSONEq(t, `{}`, string(record.StoredMetadata))
}

type blockingStandbyImport struct {
	instances.StandbyCopies
	started, release chan struct{}
}

func (w *blockingStandbyImport) ImportStandbyCopy(ctx context.Context, snapshotID string) (*instances.StandbyCopy, error) {
	close(w.started)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-w.release:
		return &instances.StandbyCopy{InstanceID: "instance-1", Generation: snapshotID, Host: "destination", IP: "172.29.79.2"}, nil
	}
}
