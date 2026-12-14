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

// writeStandbyFixture writes every archived file, since export opens them all
// before it streams.
func writeStandbyFixture(t *testing.T, m *manager, id string) {
	t.Helper()
	dir := m.paths.InstanceDir(id)
	for _, name := range standbyarchive.ArchivedPaths() {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		content := []byte(name)
		if name == standbyarchive.ConfigPath {
			content = []byte("{}") // restore metadata; export reads it as JSON
		}
		require.NoError(t, os.WriteFile(path, content, 0600))
	}
}

func TestStandbyExportWakePreemptsTransfer(t *testing.T) {
	m := &manager{paths: paths.New(t.TempDir())}
	const id = "firecracker-export"
	require.NoError(t, m.ensureDirectories(id))
	writeStandbyFixture(t, m, id)
	require.NoError(t, m.saveMetadata(&metadata{StoredMetadata: StoredMetadata{
		Id: id, Name: "exported", HypervisorType: hypervisor.TypeFirecracker, DataDir: m.paths.InstanceDir(id),
	}}))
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
		inst, err := m.ResolveInstanceIdentity(ctx, "exported")
		if err != nil {
			return
		}
		unlock := m.lockPreemptingExports(inst.Id)
		unlock()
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
	m := &manager{paths: paths.New(t.TempDir())}
	const id = "firecracker-queued-export"
	require.NoError(t, m.ensureDirectories(id))
	writeStandbyFixture(t, m, id)
	require.NoError(t, m.saveMetadata(&metadata{StoredMetadata: StoredMetadata{
		Id: id, Name: "queued", HypervisorType: hypervisor.TypeFirecracker, DataDir: m.paths.InstanceDir(id),
	}}))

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
		return m.pendingWakes[id] == 1
	}, 3*time.Second, time.Millisecond)

	lock.Unlock()
	select {
	case <-woke:
	case <-time.After(3 * time.Second):
		t.Fatal("wake blocked behind an export queued for the lock")
	}
	require.ErrorIs(t, <-exported, context.Canceled)
}
