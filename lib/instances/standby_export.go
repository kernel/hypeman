package instances

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/firecracker"
	"github.com/kernel/hypeman/lib/standbyarchive"
)

type StandbyStream func(w io.Writer, begin func() error) error

// transferIdleTimeout ends a standby export or import that moves no data for this
// long. A large transfer on a slow link continues as long as it makes progress,
// while a stalled peer is dropped. It is a variable so tests can shorten it.
var transferIdleTimeout = 5 * time.Minute

var errTransferStalled = fmt.Errorf("standby transfer made no progress: %w", context.DeadlineExceeded)

// withIdleTimeout returns a context canceled with errTransferStalled once touch
// has not been called for transferIdleTimeout, and a cancel that ends it early.
func withIdleTimeout(ctx context.Context) (_ context.Context, touch func(), cancel context.CancelFunc) {
	ctx, cancelCause := context.WithCancelCause(ctx)
	idle := transferIdleTimeout
	timer := time.AfterFunc(idle, func() { cancelCause(errTransferStalled) })
	return ctx, func() { timer.Reset(idle) }, func() { timer.Stop(); cancelCause(context.Canceled) }
}

// stalledOr returns errTransferStalled when ctx ended because the transfer
// stalled, so callers can tell a stall from a wake or a client cancel.
func stalledOr(ctx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(ctx), errTransferStalled) {
		return errTransferStalled
	}
	return err
}

// progressWriter calls touch after each write.
type progressWriter struct {
	io.Writer
	touch func()
}

func (w progressWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.touch()
	return n, err
}

// ExportStandby holds a shared lock so readers can continue through preparation
// and streaming. The export gate excludes mutations, including forks that use
// a shared lock. Export leaves the snapshot's compression state as it found it.
func (m *manager) ExportStandby(ctx context.Context, id string, stream func(context.Context, StandbyStream) error) (err error) {
	ctx, touch, cancel := withIdleTimeout(ctx)
	defer cancel()
	defer func() { err = stalledOr(ctx, err) }()
	// Register before taking the lock: a write admitted after this point is refused
	// or cancels the export, so no writer can queue behind the export's read lock
	// and stall later readers.
	if err := m.registerExport(id, cancel); err != nil {
		return err
	}
	defer func() {
		m.exportMu.Lock()
		delete(m.activeExports, id)
		m.exportMu.Unlock()
	}()
	lock := m.getInstanceLock(id)
	if !lock.TryRLock() {
		return fmt.Errorf("%w: instance has an operation in progress", ErrInvalidState)
	}
	defer lock.RUnlock()

	inst, err := m.exportableInstance(ctx, id)
	if err != nil {
		return err
	}
	sources, err := m.openExportSources(ctx, id, touch)
	if err != nil {
		return err
	}
	defer sources.Close()
	manifest, err := m.standbyExportManifest(inst)
	if err != nil {
		return err
	}
	return stream(ctx, func(w io.Writer, begin func() error) error {
		return standbyarchive.Write(ctx, progressWriter{w, touch}, sources, manifest, begin)
	})
}

// openExportSources opens every archived file without changing the source. Fork
// restore can rename the instance directory and symlink a fork's in its place, so
// the files are opened together under the alias reader lock and streamed from
// those descriptors. A pending or running compression job is left alone: it
// unlinks the raw memory only after the compressed file is in place, and an open
// descriptor keeps the raw contents readable.
func (m *manager) openExportSources(ctx context.Context, id string, touch func()) (standbyarchive.Sources, error) {
	dir := m.paths.InstanceDir(id)
	snapshotDir := m.paths.InstanceSnapshotLatest(id)
	var memory *os.File
	var compressed *os.File
	if _, err := os.Stat(filepath.Join(snapshotDir, "memory")); errors.Is(err, os.ErrNotExist) {
		var err error
		memory, compressed, err = m.decompressExportMemory(ctx, id, snapshotDir, touch)
		if err != nil {
			return nil, err
		}
		defer compressed.Close()
	}

	unlockAlias := hypervisor.LockSnapshotSourceAliasReaders()
	defer unlockAlias()
	if memory == nil {
		return standbyarchive.Open(dir)
	}
	// The decompressed copy must come from the file that is still in place now,
	// next to the other files opened below.
	current, err := os.Stat(compressed.Name())
	opened, statErr := compressed.Stat()
	if err != nil || statErr != nil || !os.SameFile(current, opened) {
		memory.Close()
		return nil, fmt.Errorf("%w: snapshot memory changed during export", ErrInvalidState)
	}
	return standbyarchive.OpenWithMemory(dir, memory)
}

// decompressExportMemory decompresses the snapshot's compressed memory into a file
// in the guest's directory that is unlinked as soon as it is created, so the copy
// disappears when the export ends. It returns the copy and the compressed file it read.
func (m *manager) decompressExportMemory(ctx context.Context, id, snapshotDir string, touch func()) (memory, compressed *os.File, err error) {
	path, algorithm, ok := findCompressedSnapshotMemoryFile(snapshotDir)
	if !ok {
		return nil, nil, fmt.Errorf("standby snapshot memory not found")
	}
	if compressed, err = os.Open(path); err != nil {
		return nil, nil, err
	}
	memory, err = os.CreateTemp(m.paths.InstanceDir(id), ".export-memory-*")
	if err == nil {
		err = os.Remove(memory.Name())
		if err == nil {
			err = decodeSnapshotMemory(ctx, progressWriter{&holeWriter{f: memory}, touch}, compressed, algorithm)
		}
		if err == nil {
			// Skipped zero blocks at the end leave the file short until truncated.
			var size int64
			if size, err = memory.Seek(0, io.SeekCurrent); err == nil {
				err = memory.Truncate(size)
			}
		}
		if err != nil {
			memory.Close()
		}
	}
	if err != nil {
		compressed.Close()
		return nil, nil, fmt.Errorf("decompress snapshot memory for export: %w", err)
	}
	return memory, compressed, nil
}

// holeWriter writes to f but seeks over all-zero blocks, so the decompressed copy
// stays as sparse as the snapshot and is archived as sparse.
type holeWriter struct {
	f   *os.File
	pos int64
}

func (w *holeWriter) Write(data []byte) (int, error) {
	var zeros [standbyarchive.BlockSize]byte
	for offset := 0; offset < len(data); {
		n := min(len(data)-offset, int(standbyarchive.BlockSize-w.pos%standbyarchive.BlockSize))
		block := data[offset : offset+n]
		var err error
		if bytes.Equal(block, zeros[:n]) {
			_, err = w.f.Seek(int64(n), io.SeekCurrent)
		} else {
			_, err = w.f.Write(block)
		}
		if err != nil {
			return offset, err
		}
		w.pos += int64(n)
		offset += n
	}
	return len(data), nil
}

// maxConcurrentExports is the number of standby exports a host runs at once.
const maxConcurrentExports = 2

// registerExport records cancel as the active export for id. It refuses when
// another export or mutation is active or queued.
func (m *manager) registerExport(id string, cancel context.CancelFunc) error {
	m.exportMu.Lock()
	defer m.exportMu.Unlock()
	if m.instanceMutations[id] != 0 || m.activeExports[id] != nil {
		return fmt.Errorf("%w: instance has an operation in progress", ErrInvalidState)
	}
	// Each export reads a multi-GiB memory file and uses about a core for zstd
	// and SHA-256 on a host that is still serving guests.
	if len(m.activeExports) >= maxConcurrentExports {
		return fmt.Errorf("%w: %d exports already running", ErrExportLimit, maxConcurrentExports)
	}
	if m.activeExports == nil {
		m.activeExports = make(map[string]context.CancelFunc)
	}
	m.activeExports[id] = cancel
	return nil
}

func (m *manager) standbyExportManifest(inst Instance) (standbyarchive.Manifest, error) {
	id := inst.Id
	jailed, err := firecracker.SnapshotUsesJailer(m.paths.InstanceDir(id))
	if err != nil {
		return standbyarchive.Manifest{}, err
	}
	vendor, model := HostCPUIdentity()
	return standbyarchive.Manifest{
		SchemaVersion: 1, InstanceID: id, FirecrackerVersion: inst.HypervisorVersion,
		KernelVersion: inst.KernelVersion, ResolvedImage: bootImageRef(&inst.StoredMetadata), Platform: inst.Platform,
		Jailed: jailed, SourceDataDir: filepath.Clean(m.paths.DataDir()), CPUVendor: vendor, CPUModel: model,
		VCPUs: inst.Vcpus, MemoryBytes: inst.Size, OverlayBytes: inst.OverlaySize,
	}, nil
}

// exportableInstance loads id and checks that it can be exported. The archive has
// no entries for volumes, devices, or vGPUs, and a restored state would point at
// host-local paths for them.
func (m *manager) exportableInstance(ctx context.Context, id string) (Instance, error) {
	meta, err := m.loadMetadata(id)
	if err != nil {
		return Instance{}, err
	}
	inst := m.toInstanceWithoutHydration(ctx, meta)
	if inst.State != StateStandby || inst.HypervisorType != hypervisor.TypeFirecracker {
		return Instance{}, fmt.Errorf("%w: export requires a Firecracker instance in standby", ErrInvalidState)
	}
	// The archive carries no volume data, and nothing proves that a volume with the
	// same ID on another host holds the same bytes.
	if len(inst.Volumes) > 0 || len(inst.Devices) > 0 || inst.GPUProfile != "" {
		return Instance{}, fmt.Errorf("%w: export does not support volumes, devices or GPUs", ErrInvalidState)
	}
	return inst, nil
}

// lockPreemptingExports takes the instance lock for a mutation that must not wait
// behind a stalled export. It cancels any active export and blocks new exports
// until the lock is held. Use it only for operations that can wake or replace the
// instance, not for ordinary writes.
func (m *manager) lockPreemptingExports(id string) func() {
	unlock, _ := m.lockAroundExports(id, true)
	return unlock
}

// lockUnlessExporting takes the instance lock for an ordinary write. It fails with
// ErrInvalidState while an export is active rather than wait behind it, and blocks
// new exports while it waits for other holders.
func (m *manager) lockUnlessExporting(id string) (func(), error) {
	return m.lockAroundExports(id, false)
}

func (m *manager) lockAroundExports(id string, preempt bool) (func(), error) {
	finish, err := m.admitInstanceMutation(id, preempt)
	if err != nil {
		return nil, err
	}
	lock := m.getInstanceLock(id)
	lock.Lock()
	return func() {
		lock.Unlock()
		finish()
	}, nil
}

// tryLockUnlessExporting lets a background pass skip busy instances rather than
// queue an exclusive lock and block later readers.
func (m *manager) tryLockUnlessExporting(id string) (func(), bool) {
	finish, err := m.admitInstanceMutation(id, false)
	if err != nil {
		return nil, false
	}
	lock := m.getInstanceLock(id)
	if !lock.TryLock() {
		finish()
		return nil, false
	}
	return func() {
		lock.Unlock()
		finish()
	}, true
}

// admitInstanceMutation excludes exports until the entire mutation is done,
// including the time spent waiting for an instance lock.
func (m *manager) admitInstanceMutation(id string, preempt bool) (func(), error) {
	m.exportMu.Lock()
	defer m.exportMu.Unlock()
	if cancel := m.activeExports[id]; cancel != nil {
		if !preempt {
			return nil, fmt.Errorf("%w: instance has an active standby export", ErrInvalidState)
		}
		cancel()
	}
	if m.instanceMutations == nil {
		m.instanceMutations = make(map[string]int)
	}
	m.instanceMutations[id]++
	return func() {
		m.exportMu.Lock()
		defer m.exportMu.Unlock()
		m.instanceMutations[id]--
		if m.instanceMutations[id] == 0 {
			delete(m.instanceMutations, id)
		}
	}, nil
}

// ResolveInstanceIdentity resolves only identity, so a wake or export never waits
// behind a queued writer on the instance lock before it can cancel the export.
func (m *manager) ResolveInstanceIdentity(ctx context.Context, lookup string) (*Instance, error) {
	meta, err := m.loadMetadata(lookup)
	if errors.Is(err, ErrNotFound) {
		meta, err = m.findInstanceMetadataByNameOrIDPrefix(ctx, lookup, 1)
	}
	if errors.Is(err, errCorruptMetadata) {
		// List shows this guest under its directory's ID, so let delete find it.
		inst := m.unknownInstance(lookup, err)
		return &inst, nil
	}
	if err != nil {
		return nil, err
	}
	return &Instance{StoredMetadata: meta.StoredMetadata}, nil
}
