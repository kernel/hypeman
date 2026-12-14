package instances

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/firecracker"
	"github.com/kernel/hypeman/lib/standbyarchive"
)

type StandbyStream func(w io.Writer, begin func() error) error

// ExportStandby prepares the snapshot under the exclusive instance lock, then
// streams it under the shared lock. The export registers before it waits for the
// lock, so a wake that arrives while it waits can cancel it.
func (m *manager) ExportStandby(ctx context.Context, id string, stream func(context.Context, StandbyStream) error) error {
	lock := m.getInstanceLock(id)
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

	// Making the memory raw rewrites metadata and snapshot files, so it runs under
	// the exclusive lock.
	lock.Lock()
	inst, err := m.exportableInstance(ctx, id)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = m.ensureSnapshotMemoryReady(ctx, m.paths.InstanceSnapshotLatest(id), m.snapshotJobKeyForInstance(id), inst.HypervisorType)
	}
	lock.Unlock()
	if err != nil {
		return err
	}

	// A writer can take the lock between the two holds. The instance is validated
	// again here, so the manifest describes the state that is streamed.
	lock.RLock()
	defer lock.RUnlock()
	// Fork restore can rename this directory and symlink it to a fork. Open the
	// archived files under the alias reader lock, then stream from the descriptors.
	unlockAlias := hypervisor.LockSnapshotSourceAliasReaders()
	sources, err := standbyarchive.Open(m.paths.InstanceDir(id))
	unlockAlias()
	if err != nil {
		return err
	}
	defer sources.Close()
	manifest, err := m.standbyExportManifest(ctx, id)
	if err != nil {
		return err
	}
	return stream(ctx, func(w io.Writer, begin func() error) error {
		return standbyarchive.Write(ctx, w, sources, manifest, begin)
	})
}

// registerExport records cancel as the active export for id. It refuses when
// another export is active or a write is waiting for the lock, so exports never
// queue behind one another or delay a wake or write.
func (m *manager) registerExport(id string, cancel context.CancelFunc) error {
	m.exportMu.Lock()
	defer m.exportMu.Unlock()
	if m.pendingLocks[id] != 0 || m.activeExports[id] != nil {
		return fmt.Errorf("%w: instance has an operation in progress", ErrInvalidState)
	}
	if m.activeExports == nil {
		m.activeExports = make(map[string]context.CancelFunc)
	}
	m.activeExports[id] = cancel
	return nil
}

// exportActive reports whether a standby export is registered for id.
func (m *manager) exportActive(id string) bool {
	m.exportMu.Lock()
	defer m.exportMu.Unlock()
	return m.activeExports[id] != nil
}

// standbyExportManifest builds the archive manifest for an instance that has
// already been prepared. The caller must hold the shared instance lock.
func (m *manager) standbyExportManifest(ctx context.Context, id string) (standbyarchive.Manifest, error) {
	inst, err := m.exportableInstance(ctx, id)
	if err != nil {
		return standbyarchive.Manifest{}, err
	}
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
	m.exportMu.Lock()
	if cancel := m.activeExports[id]; cancel != nil {
		if !preempt {
			m.exportMu.Unlock()
			return nil, fmt.Errorf("%w: instance has an active standby export", ErrInvalidState)
		}
		cancel()
	}
	if m.pendingLocks == nil {
		m.pendingLocks = make(map[string]int)
	}
	m.pendingLocks[id]++
	m.exportMu.Unlock()

	lock := m.getInstanceLock(id)
	lock.Lock()
	m.exportMu.Lock()
	m.pendingLocks[id]--
	if m.pendingLocks[id] == 0 {
		delete(m.pendingLocks, id)
	}
	m.exportMu.Unlock()
	return lock.Unlock, nil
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
