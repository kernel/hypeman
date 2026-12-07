package instances

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/kernel/hypeman/lib/forkvm"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/snapshot"
)

// StandbyMover provides the instance operations needed by snapshot transfers.
type StandbyMover interface {
	CaptureStandbyMove(context.Context, string) (*Snapshot, error)
	ImportStandbyMove(context.Context, string) (*Instance, error)
	CommitStandbyMove(context.Context, string, string) error
	DeleteSnapshot(context.Context, string) error
}

func validateStandbyMoveGuest(meta StoredMetadata) error {
	if meta.MacOS != nil || (meta.HypervisorType != hypervisor.TypeFirecracker && meta.HypervisorType != hypervisor.TypeCloudHypervisor) {
		return fmt.Errorf("%w: standby moves require Firecracker or Cloud Hypervisor on Linux", ErrNotSupported)
	}
	if len(meta.Devices) != 0 || meta.GPUProfile != "" || len(meta.Volumes) != 0 {
		return fmt.Errorf("%w: standby moves do not support attached devices or volumes", ErrNotSupported)
	}
	return nil
}

func (m *manager) CaptureStandbyMove(ctx context.Context, id string) (*Snapshot, error) {
	lock := m.getInstanceLock(id)
	lock.Lock()
	defer lock.Unlock()

	inst, err := m.currentInstanceWithoutHydration(ctx, id)
	if err != nil {
		return nil, err
	}
	if inst.State != StateStandby || inst.StoppedAt == nil {
		return nil, fmt.Errorf("%w: source must be in standby", ErrInvalidState)
	}
	if err := validateStandbyMoveGuest(inst.StoredMetadata); err != nil {
		return nil, err
	}
	return m.createSnapshot(ctx, id, CreateSnapshotRequest{
		Kind:        SnapshotKindStandby,
		Compression: &snapshot.SnapshotCompressionConfig{Enabled: false},
	})
}

func (m *manager) ImportStandbyMove(ctx context.Context, snapshotID string) (*Instance, error) {
	rec, err := m.loadSnapshotRecord(snapshotID)
	if err != nil {
		return nil, err
	}
	source := rec.StoredMetadata
	id := rec.Snapshot.SourceInstanceID
	if err := paths.ValidatePathComponent(id); err != nil || source.Id != id || source.Name != rec.Snapshot.SourceName || rec.Snapshot.SourceHypervisor != source.HypervisorType || rec.Snapshot.Kind != SnapshotKindStandby {
		return nil, fmt.Errorf("%w: inconsistent standby snapshot metadata", ErrInvalidRequest)
	}
	if err := validateStandbyMoveGuest(source); err != nil {
		return nil, err
	}
	lock := m.getInstanceLock(id)
	lock.Lock()
	defer lock.Unlock()

	if meta, err := m.loadMetadata(id); err == nil {
		inst := m.toInstanceWithoutHydration(ctx, meta)
		if meta.StandbyMoveSnapshotID == snapshotID && inst.State == StateStandby {
			return &inst, nil
		}
		return nil, fmt.Errorf("%w: destination instance %s already exists", ErrAlreadyExists, id)
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if err := validateInstanceName(source.Name); err != nil {
		return nil, fmt.Errorf("%w: invalid source name: %v", ErrInvalidRequest, err)
	}
	if err := m.ensureInstanceNameAvailableForSnapshotFork(ctx, source.Name, source.usesLinuxNetwork()); err != nil {
		return nil, err
	}
	starter, _, err := m.prepareSnapshotTarget(ctx, SnapshotKindStandby, source, source.HypervisorType)
	if err != nil {
		return nil, err
	}
	if _, err := starter.ResolveVersion(m.paths, source.HypervisorVersion); err != nil {
		return nil, fmt.Errorf("%w: destination cannot use source hypervisor version: %v", ErrNotSupported, err)
	}
	if _, err := m.imageManager.GetImage(ctx, bootImageRef(&source)); err != nil {
		return nil, fmt.Errorf("resolve destination image: %w", err)
	}
	initrd, err := m.systemManager.GetInitrdPath()
	if err != nil {
		return nil, fmt.Errorf("resolve destination initrd: %w", err)
	}

	dataDir := m.paths.InstanceDir(id)
	if err := os.Mkdir(dataDir, 0755); err != nil {
		return nil, fmt.Errorf("reserve destination instance directory: %w", err)
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(dataDir)
		}
	}()
	if err := m.ensureSnapshotMemoryReady(ctx, m.paths.SnapshotGuestDir(snapshotID), "", source.HypervisorType); err != nil {
		return nil, fmt.Errorf("prepare imported snapshot memory: %w", err)
	}
	if err := forkvm.CopyGuestDirectoryWithOptions(m.paths.SnapshotGuestDir(snapshotID), dataDir, forkvm.CopyOptions{
		SkipRelativePaths: map[string]struct{}{"metadata.json": {}},
	}); err != nil {
		return nil, fmt.Errorf("copy imported snapshot: %w", err)
	}

	target := cloneStoredMetadataWithoutPendingStandbyCompression(source)
	target.DataDir = dataDir
	target.SocketPath = m.paths.InstanceSocket(id, starter.SocketName())
	target.VsockSocket = m.paths.InstanceSocket(id, hypervisor.VsockSocketNameForType(source.HypervisorType))
	target.HypervisorProcessIdentity.Clear()
	target.ExpiresAt = nil
	target.IP, target.MAC = "", ""
	prepared, err := prepareForkWithAliasReadLock(ctx, starter, hypervisor.ForkPrepareRequest{
		SnapshotConfigPath: m.paths.InstanceSnapshotConfig(id),
		SourceDataDir:      source.DataDir,
		TargetDataDir:      dataDir,
		TargetInitrdPath:   initrd,
		VsockCID:           target.VsockCID,
		VsockSocket:        target.VsockSocket,
		SerialLogPath:      m.paths.InstanceAppLog(id),
	})
	if errors.Is(err, hypervisor.ErrNotSupported) {
		return nil, fmt.Errorf("%w: prepare destination snapshot: %v", ErrNotSupported, err)
	}
	if err != nil {
		return nil, fmt.Errorf("prepare destination snapshot: %w", err)
	}
	if prepared.RequiresSnapshotSourceAlias {
		return nil, fmt.Errorf("%w: destination snapshot still references the source data directory", ErrNotSupported)
	}
	meta := &metadata{StoredMetadata: target, StandbyMoveSnapshotID: snapshotID}
	inst := m.toInstanceWithoutHydration(ctx, meta)
	if inst.State != StateStandby {
		return nil, fmt.Errorf("%w: destination did not materialize in standby", ErrInvalidState)
	}
	if err := m.saveMetadata(meta); err != nil {
		return nil, fmt.Errorf("publish destination instance: %w", err)
	}
	published = true
	m.notifyLifecycleEvent(ctx, LifecycleEventFork, &inst)
	return &inst, nil
}

func (m *manager) CommitStandbyMove(ctx context.Context, id, snapshotID string) error {
	lock := m.getInstanceLock(id)
	lock.Lock()
	defer lock.Unlock()

	inst, err := m.currentInstanceWithoutHydration(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	rec, err := m.loadSnapshotRecord(snapshotID)
	if err != nil {
		return err
	}
	if inst.State != StateStandby || rec.Snapshot.SourceInstanceID != id || inst.StoppedAt == nil || rec.StoredMetadata.StoppedAt == nil || !inst.StoppedAt.Equal(*rec.StoredMetadata.StoppedAt) {
		return fmt.Errorf("%w: source standby changed during transfer; source retained", ErrInvalidState)
	}
	return m.deleteInstanceLocked(ctx, id)
}
