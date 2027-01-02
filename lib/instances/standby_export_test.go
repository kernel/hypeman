package instances

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/snapshot"
	"github.com/kernel/hypeman/lib/standbyarchive"
	"github.com/klauspost/compress/zstd"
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

// Export streams raw memory but leaves a compressed snapshot and its pending
// compression plan as they were, since the instance stays in standby.
func TestStandbyExportLeavesCompressionState(t *testing.T) {
	m, id := newExportFixture(t)
	memoryPath := filepath.Join(m.paths.InstanceDir(id), standbyarchive.MemoryPath)
	// Mostly zero, like guest RAM: the staging copy must keep the zeros as holes.
	want := make([]byte, 64*standbyarchive.BlockSize)
	copy(want[5*standbyarchive.BlockSize+7:], "guest memory")
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(memoryPath+".zst", enc.EncodeAll(want, nil), 0600))
	require.NoError(t, os.Remove(memoryPath))
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	plan := &PendingStandbyCompression{Policy: snapshot.SnapshotCompressionConfig{Enabled: true, Algorithm: snapshot.SnapshotCompressionAlgorithmZstd}}
	meta.PendingStandbyCompression = plan
	require.NoError(t, m.saveMetadata(meta))

	var archive bytes.Buffer
	require.NoError(t, m.ExportStandby(context.Background(), id, func(_ context.Context, write StandbyStream) error {
		return write(&archive, func() error { return nil })
	}))

	dec, err := zstd.NewReader(&archive)
	require.NoError(t, err)
	defer dec.Close()
	tr := tar.NewReader(dec)
	var got []byte
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		switch h.Name {
		case standbyarchive.ManifestPath:
			var manifest standbyarchive.Manifest
			require.NoError(t, json.NewDecoder(tr).Decode(&manifest))
			memory := manifest.Files[len(manifest.Files)-1]
			require.Equal(t, standbyarchive.MemoryPath, memory.Path)
			// Only Linux reports holes; other platforms archive every file dense.
			if runtime.GOOS == "linux" {
				require.True(t, memory.Sparse, "the decompressed copy keeps holes")
				require.Equal(t, int64(standbyarchive.BlockSize), memory.AllocatedBytes)
			}
		case standbyarchive.MemoryPath:
			got, err = io.ReadAll(tr)
			require.NoError(t, err)
		}
	}
	require.Equal(t, want, got)
	require.NoFileExists(t, memoryPath)
	require.FileExists(t, memoryPath+".zst")
	meta, err = m.loadMetadata(id)
	require.NoError(t, err)
	require.Equal(t, plan, meta.PendingStandbyCompression)
	leftovers, err := filepath.Glob(filepath.Join(m.paths.InstanceDir(id), ".export-memory-*"))
	require.NoError(t, err)
	require.Empty(t, leftovers, "the decompressed copy is unlinked")
}

func TestStandbyExportRejectsVolumes(t *testing.T) {
	m, id := newExportFixture(t)
	meta, err := m.loadMetadata(id)
	require.NoError(t, err)
	meta.Volumes = []VolumeAttachment{{VolumeID: "vol", MountPath: "/data", Readonly: true}}
	require.NoError(t, m.saveMetadata(meta))
	err = m.ExportStandby(context.Background(), id, func(context.Context, StandbyStream) error {
		t.Fatal("export started for an instance with a volume")
		return nil
	})
	require.ErrorIs(t, err, ErrInvalidState)
}

// An export that cannot take the read lock must not stay registered, or later
// writes would be refused as if it were running.
func TestStandbyExportDeregistersWhenLocked(t *testing.T) {
	m, id := newExportFixture(t)
	lock, release := m.instanceLocks.retain(id)
	defer release()
	lock.Lock()
	err := m.ExportStandby(context.Background(), id, func(context.Context, StandbyStream) error {
		t.Fatal("export started while the instance was locked")
		return nil
	})
	lock.Unlock()
	require.ErrorIs(t, err, ErrInvalidState)
	finish, err := m.admitInstanceMutation(id, false)
	require.NoError(t, err)
	finish()
}

// The host refuses an export above maxConcurrentExports, and admits one again once
// a running export finishes.
func TestExportLimit(t *testing.T) {
	m, id := newExportFixture(t)
	streaming, release := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- m.ExportStandby(context.Background(), id, func(context.Context, StandbyStream) error {
			close(streaming)
			<-release
			return nil
		})
	}()
	<-streaming
	for i := 1; i < maxConcurrentExports; i++ {
		require.NoError(t, m.registerExport(fmt.Sprintf("other-%d", i), func() {}))
	}
	require.ErrorIs(t, m.registerExport("one-more", func() {}), ErrExportLimit)
	close(release)
	require.NoError(t, <-finished)
	require.NoError(t, m.registerExport("one-more", func() {}))
}

// A transfer has no fixed time limit: it continues while it makes progress and
// ends with errTransferStalled once it stops.
func TestTransferIdleTimeout(t *testing.T) {
	saved := transferIdleTimeout
	transferIdleTimeout = 200 * time.Millisecond
	t.Cleanup(func() { transferIdleTimeout = saved })

	ctx, touch, cancel := withIdleTimeout(context.Background())
	defer cancel()
	for range 12 { // 600ms of steady progress, three times the idle timeout
		time.Sleep(50 * time.Millisecond)
		touch()
	}
	require.NoError(t, ctx.Err(), "steady progress must keep the transfer alive")
	<-ctx.Done()
	require.ErrorIs(t, stalledOr(ctx, ctx.Err()), context.DeadlineExceeded)

	// An export whose reader stops is ended as stalled, which the API answers 504.
	m, id := newExportFixture(t)
	err := m.ExportStandby(context.Background(), id, func(ctx context.Context, _ StandbyStream) error {
		<-ctx.Done()
		return ctx.Err()
	})
	require.ErrorIs(t, err, errTransferStalled)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
