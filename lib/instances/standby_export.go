package instances

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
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

func (m *manager) ExportStandby(ctx context.Context, id string, stream func(context.Context, StandbyStream) error) error {
	lock := m.getInstanceLock(id)
	m.exportMu.Lock()
	if m.pendingWakes[id] != 0 || m.activeExports[id] != nil || !lock.TryRLock() {
		m.exportMu.Unlock()
		return fmt.Errorf("%w: instance has an operation in progress", ErrInvalidState)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	if m.activeExports == nil {
		m.activeExports = make(map[string]context.CancelFunc)
	}
	m.activeExports[id] = cancel
	m.exportMu.Unlock()
	defer func() {
		cancel()
		m.exportMu.Lock()
		delete(m.activeExports, id)
		lock.RUnlock()
		m.exportMu.Unlock()
	}()

	meta, err := m.loadMetadata(id)
	if err != nil {
		return err
	}
	inst := m.toInstanceWithoutHydration(ctx, meta)
	if inst.State != StateStandby || inst.HypervisorType != hypervisor.TypeFirecracker {
		return fmt.Errorf("%w: export requires a Firecracker instance in standby", ErrInvalidState)
	}
	if err := m.ensureSnapshotMemoryReady(ctx, m.paths.InstanceSnapshotLatest(id), m.snapshotJobKeyForInstance(id), inst.HypervisorType); err != nil {
		return err
	}
	dir := m.paths.InstanceDir(id)
	jailed, err := firecracker.SnapshotUsesJailer(dir)
	if err != nil {
		return err
	}
	vendor, model := HostCPUIdentity()
	manifest := standbyarchive.Manifest{
		SchemaVersion: 1, InstanceID: id, FirecrackerVersion: inst.HypervisorVersion,
		KernelVersion: inst.KernelVersion, ResolvedImage: inst.ResolvedImage, Platform: inst.Platform,
		Jailed: jailed, SourceDataDir: filepath.Clean(m.paths.DataDir()), CPUVendor: vendor, CPUModel: model,
		VCPUs: inst.Vcpus, MemoryBytes: inst.Size, OverlayBytes: inst.OverlaySize,
	}
	return stream(ctx, func(w io.Writer, begin func() error) error {
		return standbyarchive.Write(ctx, w, dir, manifest, begin)
	})
}

// lockForWake prevents a new export from taking the instance lock between
// canceling an old export and acquiring the lock for restore.
func (m *manager) lockForWake(id string) func() {
	m.exportMu.Lock()
	if m.pendingWakes == nil {
		m.pendingWakes = make(map[string]int)
	}
	m.pendingWakes[id]++
	if active := m.activeExports[id]; active != nil {
		active()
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

// ResolveStandbyTransfer resolves only identity so a wake need not wait behind
// a queued writer on the instance lock before it can cancel the export.
func (m *manager) ResolveStandbyTransfer(ctx context.Context, lookup string) (*Instance, error) {
	meta, err := m.loadMetadata(lookup)
	if errors.Is(err, ErrNotFound) {
		meta, err = m.findInstanceMetadataByNameOrIDPrefix(ctx, lookup, 1)
	}
	if err != nil {
		return nil, err
	}
	if meta.HypervisorType != hypervisor.TypeFirecracker {
		return m.GetInstance(ctx, lookup)
	}
	return &Instance{StoredMetadata: meta.StoredMetadata}, nil
}
