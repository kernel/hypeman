package instances

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/firecracker"
	"github.com/kernel/hypeman/lib/standbyarchive"
)

type StandbyStream func(w io.Writer, begin func() error) error

// StandbyExporter streams a consistent snapshot without deleting the source VM.
type StandbyExporter interface {
	ExportStandby(ctx context.Context, id string, stream func(context.Context, StandbyStream) error) error
}

var errExportBusy = fmt.Errorf("%w: instance has an operation in progress", ErrInvalidState)

// ExportStandby prepares the snapshot under the exclusive instance lock, then
// streams it under the shared lock. Wakes and other mutations cancel the stream
// through activeExports before they take the lock.
func (m *manager) ExportStandby(ctx context.Context, id string, stream func(context.Context, StandbyStream) error) error {
	lock := m.getInstanceLock(id)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if !m.claimExport(id, lock, cancel) {
		return errExportBusy
	}
	manifest, dir, err := m.prepareStandbyExport(ctx, id)
	lock.Unlock()
	if err == nil && !lock.TryRLock() {
		err = errExportBusy
	}
	if err != nil {
		m.releaseExport(id)
		return err
	}
	defer func() {
		m.releaseExport(id)
		lock.RUnlock()
	}()
	return stream(ctx, func(w io.Writer, begin func() error) error {
		return standbyarchive.Write(ctx, w, dir, manifest, begin)
	})
}

// claimExport takes the exclusive lock and registers cancel, unless an export is
// active or a wake or mutation is waiting. It returns with the lock held.
func (m *manager) claimExport(id string, lock *sync.RWMutex, cancel context.CancelFunc) bool {
	m.exportMu.Lock()
	defer m.exportMu.Unlock()
	if m.pendingWakes[id] != 0 || m.activeExports[id] != nil || !lock.TryLock() {
		return false
	}
	if m.activeExports == nil {
		m.activeExports = make(map[string]context.CancelFunc)
	}
	m.activeExports[id] = cancel
	return true
}

func (m *manager) releaseExport(id string) {
	m.exportMu.Lock()
	delete(m.activeExports, id)
	m.exportMu.Unlock()
}

// prepareStandbyExport validates the instance and makes its snapshot memory raw.
// It rewrites metadata and snapshot files, so the caller must hold the exclusive lock.
func (m *manager) prepareStandbyExport(ctx context.Context, id string) (standbyarchive.Manifest, string, error) {
	meta, err := m.loadMetadata(id)
	if err != nil {
		return standbyarchive.Manifest{}, "", err
	}
	inst := m.toInstanceWithoutHydration(ctx, meta)
	if inst.State != StateStandby || inst.HypervisorType != hypervisor.TypeFirecracker {
		return standbyarchive.Manifest{}, "", fmt.Errorf("%w: export requires a Firecracker instance in standby", ErrInvalidState)
	}
	// The archive has no entries for volume overlays, device state, or vGPU
	// bindings, and the restored state would reference host-local paths for them.
	if len(inst.Volumes) > 0 || len(inst.Devices) > 0 || inst.GPUProfile != "" {
		return standbyarchive.Manifest{}, "", fmt.Errorf("%w: export does not support instances with volumes, devices, or GPUs", ErrInvalidState)
	}
	if err := m.ensureSnapshotMemoryReady(ctx, m.paths.InstanceSnapshotLatest(id), m.snapshotJobKeyForInstance(id), inst.HypervisorType); err != nil {
		return standbyarchive.Manifest{}, "", err
	}
	dir := m.paths.InstanceDir(id)
	jailed, err := firecracker.SnapshotUsesJailer(dir)
	if err != nil {
		return standbyarchive.Manifest{}, "", err
	}
	vendor, model := HostCPUIdentity()
	return standbyarchive.Manifest{
		SchemaVersion: 1, InstanceID: id, FirecrackerVersion: inst.HypervisorVersion,
		KernelVersion: inst.KernelVersion, ResolvedImage: bootImageRef(&inst.StoredMetadata), Platform: inst.Platform,
		Jailed: jailed, SourceDataDir: filepath.Clean(m.paths.DataDir()), CPUVendor: vendor, CPUModel: model,
		VCPUs: inst.Vcpus, MemoryBytes: inst.Size, OverlayBytes: inst.OverlaySize,
	}, dir, nil
}

// lockPreemptingExports takes the instance lock for a mutation that must not wait
// behind a stalled export. It cancels any active export and blocks new ones until
// the lock is held.
func (m *manager) lockPreemptingExports(id string) func() {
	m.exportMu.Lock()
	if m.pendingWakes == nil {
		m.pendingWakes = make(map[string]int)
	}
	m.pendingWakes[id]++
	if cancel := m.activeExports[id]; cancel != nil {
		cancel()
	}
	m.exportMu.Unlock()

	lock := m.getInstanceLock(id)
	lock.Lock()
	m.exportMu.Lock()
	m.pendingWakes[id]--
	if m.pendingWakes[id] == 0 {
		delete(m.pendingWakes, id)
	}
	m.exportMu.Unlock()
	return lock.Unlock
}

// ResolveStandbyTransfer resolves only identity, so a wake or export need not wait
// behind a queued writer on the instance lock before it can cancel the export.
func (m *manager) ResolveStandbyTransfer(ctx context.Context, lookup string) (*Instance, error) {
	meta, err := m.loadMetadata(lookup)
	if errors.Is(err, ErrNotFound) {
		meta, err = m.findInstanceMetadataByNameOrIDPrefix(ctx, lookup, 1)
	}
	if err != nil {
		return nil, err
	}
	return &Instance{StoredMetadata: meta.StoredMetadata}, nil
}
