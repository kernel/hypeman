package instances

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/standbyarchive"
	"github.com/stretchr/testify/require"
)

// newExportFixture returns a manager holding one Firecracker standby instance.
// Every archived file exists, since export opens them all before it streams.
func newExportFixture(t *testing.T) (*manager, string) {
	t.Helper()
	m := &manager{paths: paths.New(t.TempDir())}
	const id = "firecracker-export"
	require.NoError(t, m.ensureDirectories(id))
	for _, name := range []string{standbyarchive.ConfigPath, standbyarchive.StatePath, standbyarchive.ConfigDiskPath, standbyarchive.OverlayPath, standbyarchive.MemoryPath} {
		path := filepath.Join(m.paths.InstanceDir(id), name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, []byte("{}"), 0600))
	}
	require.NoError(t, m.saveMetadata(&metadata{StoredMetadata: StoredMetadata{
		Id: id, Name: "exported", HypervisorType: hypervisor.TypeFirecracker, DataDir: m.paths.InstanceDir(id),
	}}))
	return m, id
}

func TestStandbyExportWakePreemptsTransfer(t *testing.T) {
	m, id := newExportFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	streaming := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- m.ExportStandby(ctx, id, func(ctx context.Context, _ StandbyStream) error {
			close(streaming)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	select {
	case <-streaming:
	case err := <-finished:
		t.Fatalf("export did not start: %v", err)
	}
	woke := make(chan struct{})
	go func() {
		m.lockPreemptingExports(id)()
		close(woke)
	}()
	select {
	case <-woke:
	case <-time.After(3 * time.Second):
		t.Fatal("wake blocked on export")
	}
	require.ErrorIs(t, <-finished, context.Canceled)
}

// A wake must not wait behind an export that is queued for the instance lock.
// The export registers before it waits, so the wake can cancel it while it waits.
func TestWakeCancelsExportQueuedBehindWriter(t *testing.T) {
	m, id := newExportFixture(t)
	lock := m.getInstanceLock(id)
	lock.Lock() // a writer holds the instance
	exported := make(chan error, 1)
	go func() {
		exported <- m.ExportStandby(context.Background(), id, func(ctx context.Context, _ StandbyStream) error {
			return nil
		})
	}()
	require.Eventually(t, func() bool { return m.exportActive(id) }, 3*time.Second, time.Millisecond)

	woke := make(chan struct{})
	go func() {
		unlock := m.lockPreemptingExports(id)
		unlock()
		close(woke)
	}()
	require.Eventually(t, func() bool {
		m.exportMu.Lock()
		defer m.exportMu.Unlock()
		return m.pendingLocks[id] == 1
	}, 3*time.Second, time.Millisecond)

	lock.Unlock()
	select {
	case <-woke:
	case <-time.After(3 * time.Second):
		t.Fatal("wake blocked behind an export queued for the lock")
	}
	require.ErrorIs(t, <-exported, context.Canceled)
}

// Ordinary writes cannot wake the instance, so they fail with 409 instead of
// waiting behind an export or canceling it.
func TestWritesFailFastDuringExport(t *testing.T) {
	m, id := newExportFixture(t)
	streaming := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- m.ExportStandby(context.Background(), id, func(ctx context.Context, _ StandbyStream) error {
			close(streaming)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	<-streaming

	ctx := context.Background()
	writes := map[string]func() error{
		"update":   func() error { _, err := m.UpdateInstance(ctx, id, UpdateInstanceRequest{}); return err },
		"stop":     func() error { _, err := m.StopInstance(ctx, id, StopInstanceRequest{}); return err },
		"snapshot": func() error { _, err := m.CreateSnapshot(ctx, id, CreateSnapshotRequest{}); return err },
	}
	for name, write := range writes {
		done := make(chan error, 1)
		go func() { done <- write() }()
		select {
		case err := <-done:
			require.ErrorIs(t, err, ErrInvalidState, name)
		case <-time.After(3 * time.Second):
			t.Fatalf("%s waited behind the export", name)
		}
	}
	close(release)
	require.NoError(t, <-finished, "writes must not cancel the export")
}
