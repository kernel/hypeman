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

func TestStandbyExportDoesNotQueueBehindMutation(t *testing.T) {
	m, id := newExportFixture(t)
	finish, err := m.admitInstanceMutation(id, false)
	require.NoError(t, err)
	defer finish()
	err = m.ExportStandby(context.Background(), id, func(context.Context, StandbyStream) error {
		t.Fatal("export started despite a pending mutation")
		return nil
	})
	require.ErrorIs(t, err, ErrInvalidState)
}

// Ordinary writes cannot wake the instance, so they fail with 409 instead of
// waiting behind an export or canceling it.
func TestWritesFailFastDuringExport(t *testing.T) {
	m, id := newExportFixture(t)
	streaming := make(chan struct{})
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		finished <- m.ExportStandby(ctx, id, func(ctx context.Context, _ StandbyStream) error {
			close(streaming)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-streaming:
	case err := <-finished:
		t.Fatalf("export did not start: %v", err)
	}

	writes := map[string]func() error{
		"update":               func() error { _, err := m.UpdateInstance(ctx, id, UpdateInstanceRequest{}); return err },
		"stop":                 func() error { _, err := m.StopInstance(ctx, id, StopInstanceRequest{}); return err },
		"snapshot":             func() error { _, err := m.CreateSnapshot(ctx, id, CreateSnapshotRequest{}); return err },
		"start":                func() error { _, err := m.StartInstance(ctx, id, StartInstanceRequest{}); return err },
		"standby":              func() error { _, err := m.StandbyInstance(ctx, id, StandbyInstanceRequest{}); return err },
		"fork":                 func() error { _, err := m.ForkInstance(ctx, id, ForkInstanceRequest{}); return err },
		"restart":              func() error { _, err := m.RestartInstance(ctx, id); return err },
		"schedule":             func() error { return m.DeleteSnapshotSchedule(ctx, id) },
		"auto-standby runtime": func() error { return m.SetAutoStandbyRuntime(ctx, id, nil) },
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
	reads := make(chan error, 1)
	go func() {
		if _, err := m.GetAutoStandbyRuntime(ctx, id); err != nil {
			reads <- err
			return
		}
		if _, err := m.GetInstance(ctx, id); err != nil {
			reads <- err
			return
		}
		_, err := m.ListInstances(ctx, nil)
		reads <- err
	}()
	select {
	case err := <-reads:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("instance reads waited behind the export")
	}
	close(release)
	require.NoError(t, <-finished, "writes must not cancel the export")
}
