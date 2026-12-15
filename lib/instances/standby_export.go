package instances

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/firecracker"
	"github.com/kernel/hypeman/lib/standbyarchive"
)

type StandbyStream func(w io.Writer, begin func() error) error

// ExportStandby holds a shared lock so readers can continue through preparation
// and streaming. The export gate excludes mutations, including forks that use
// a shared lock. Export leaves the snapshot's compression state as it found it.
func (m *manager) ExportStandby(ctx context.Context, id string, stream func(context.Context, StandbyStream) error) error {
	lock := m.getInstanceLock(id)
	if !lock.TryRLock() {
		return fmt.Errorf("%w: instance has an operation in progress", ErrInvalidState)
	}
	defer lock.RUnlock()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := m.registerExport(id, cancel); err != nil {
		return err
	}
	defer func() {
		m.exportMu.Lock()
		delete(m.activeExports, id)
		m.exportMu.Unlock()
	}()

	inst, err := m.exportableInstance(ctx, id)
	if err != nil {
		return err
	}
	memory, err := m.openExportMemory(ctx, id)
	if err != nil {
		return err
	}
	// Fork restore can rename this directory and symlink it to a fork. Open the
	// archived files under the alias reader lock, then stream from the descriptors.
	unlockAlias := hypervisor.LockSnapshotSourceAliasReaders()
	sources, err := standbyarchive.OpenWithMemory(m.paths.InstanceDir(id), memory)
	unlockAlias()
	if err != nil {
		return err
	}
	defer sources.Close()
	manifest, err := m.standbyExportManifest(inst)
	if err != nil {
		return err
	}
	return stream(ctx, func(w io.Writer, begin func() error) error {
		return standbyarchive.Write(ctx, w, sources, manifest, begin)
	})
}

// openExportMemory returns the snapshot's raw memory without changing the source.
// It leaves a pending or running compression job alone: the job unlinks the raw
// file only after the compressed file is in place, and an open descriptor keeps
// the raw contents readable. A compressed snapshot is decompressed to a staging
// file that is unlinked once open, so the copy disappears when the export ends.
func (m *manager) openExportMemory(ctx context.Context, id string) (*os.File, error) {
	snapshotDir := m.paths.InstanceSnapshotLatest(id)
	memory, err := os.Open(filepath.Join(snapshotDir, "memory"))
	if !errors.Is(err, os.ErrNotExist) {
		return memory, err
	}
	compressed, algorithm, ok := findCompressedSnapshotMemoryFile(snapshotDir)
	if !ok {
		return nil, fmt.Errorf("standby snapshot memory not found")
	}
	staging := m.exportStagingDir()
	if err := os.MkdirAll(staging, 0700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(staging, id+"-*")
	if err != nil {
		return nil, err
	}
	path := tmp.Name()
	tmp.Close()
	defer os.Remove(path)
	if err := runNativeDecompression(ctx, nativeCodecRuntime{manager: m}, compressed, path, algorithm); err != nil {
		return nil, fmt.Errorf("decompress snapshot memory for export: %w", err)
	}
	return os.Open(path)
}

func (m *manager) exportStagingDir() string {
	return filepath.Join(m.paths.DataDir(), "export-staging")
}

// registerExport records cancel as the active export for id. It refuses when
// another export or mutation is active or queued.
func (m *manager) registerExport(id string, cancel context.CancelFunc) error {
	m.exportMu.Lock()
	defer m.exportMu.Unlock()
	if m.instanceMutations[id] != 0 || m.activeExports[id] != nil {
		return fmt.Errorf("%w: instance has an operation in progress", ErrInvalidState)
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
// no entries for volume overlays, devices, or vGPUs, and a restored state would
// point at host-local paths for them. Read-only volumes are reattached by the
// importer from its own host.
func (m *manager) exportableInstance(ctx context.Context, id string) (Instance, error) {
	meta, err := m.loadMetadata(id)
	if err != nil {
		return Instance{}, err
	}
	inst := m.toInstanceWithoutHydration(ctx, meta)
	if inst.State != StateStandby || inst.HypervisorType != hypervisor.TypeFirecracker {
		return Instance{}, fmt.Errorf("%w: export requires a Firecracker instance in standby", ErrInvalidState)
	}
	if slices.ContainsFunc(inst.Volumes, func(v VolumeAttachment) bool { return !v.Readonly || v.Overlay }) ||
		len(inst.Devices) > 0 || inst.GPUProfile != "" {
		return Instance{}, fmt.Errorf("%w: export supports only read-only volumes without overlays, and no devices or GPUs", ErrInvalidState)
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
	if err != nil {
		return nil, err
	}
	return &Instance{StoredMetadata: meta.StoredMetadata}, nil
}
