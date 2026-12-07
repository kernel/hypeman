package instances

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/kernel/hypeman/lib/forkvm"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/snapshot"
)

type StandbyCopies interface {
	ExportStandbyCopy(context.Context, string) (*StandbyCopy, error)
	ImportStandbyCopy(context.Context, string) (*StandbyCopy, error)
	DeleteStandbyCopy(context.Context, string, StandbyCopy) error
}

// Generation is an opaque local copy identifier, not the control plane's placement generation.
type StandbyCopy struct {
	InstanceID string `json:"instance_id"`
	Generation string `json:"generation"`
	Host       string `json:"host"`
	IP         string `json:"ip"`
}

func localStandbyCopy(id, generation, ip string) (*StandbyCopy, error) {
	host, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("read local hostname: %w", err)
	}
	return &StandbyCopy{InstanceID: id, Generation: generation, Host: host, IP: ip}, nil
}

func validateStandbyMoveGuest(meta StoredMetadata) error {
	if meta.MacOS != nil || (meta.HypervisorType != hypervisor.TypeFirecracker && meta.HypervisorType != hypervisor.TypeCloudHypervisor) {
		return fmt.Errorf("%w: standby moves require Firecracker or Cloud Hypervisor on Linux", ErrNotSupported)
	}
	if len(meta.Devices) != 0 || meta.GPUProfile != "" || len(meta.Volumes) != 0 {
		return fmt.Errorf("%w: standby moves do not support attached devices or volumes", ErrNotSupported)
	}
	if meta.NetworkEnabled && meta.SkipGuestAgent {
		return fmt.Errorf("%w: standby moves with networking require the guest agent", ErrNotSupported)
	}
	return nil
}

func (m *manager) ExportStandbyCopy(ctx context.Context, id string) (*StandbyCopy, error) {
	lock := m.getInstanceLock(id)
	lock.Lock()
	defer lock.Unlock()

	meta, err := m.loadMetadata(id)
	if err != nil {
		return nil, err
	}
	inst := m.toInstanceWithoutHydration(ctx, meta)
	if inst.State != StateStandby || inst.StoppedAt == nil || meta.PreparedStandbyCopy {
		return nil, fmt.Errorf("%w: source must be in standby", ErrInvalidState)
	}
	if err := validateStandbyMoveGuest(inst.StoredMetadata); err != nil {
		return nil, err
	}
	copy, err := localStandbyCopy(id, "", inst.IP)
	if err != nil {
		return nil, err
	}
	if meta.StandbyCopyGeneration != "" {
		rec, err := m.loadSnapshotRecord(meta.StandbyCopyGeneration)
		if err == nil && sameStandbyEpoch(inst, rec.StoredMetadata) {
			copy.Generation = meta.StandbyCopyGeneration
			return copy, nil
		}
		if err != nil && !errors.Is(err, ErrSnapshotNotFound) {
			return nil, err
		}
	}
	snap, err := m.createSnapshot(ctx, id, CreateSnapshotRequest{
		Kind:        SnapshotKindStandby,
		Compression: &snapshot.SnapshotCompressionConfig{Enabled: false},
	})
	if err != nil {
		return nil, err
	}
	meta.StandbyCopyGeneration = snap.Id
	if err := m.saveMetadata(meta); err != nil {
		return nil, errors.Join(err, m.DeleteSnapshot(context.WithoutCancel(ctx), snap.Id))
	}
	copy.Generation = snap.Id
	return copy, nil
}

func (m *manager) ImportStandbyCopy(ctx context.Context, snapshotID string) (*StandbyCopy, error) {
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
		if !meta.PreparedStandbyCopy || meta.StandbyCopyGeneration != snapshotID {
			return nil, fmt.Errorf("%w: destination instance %s already exists", ErrAlreadyExists, id)
		}
		return m.prepareStandbyCopy(ctx, meta)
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
	initrd, err := m.systemManager.GetInitrdPath()
	if err != nil {
		return nil, fmt.Errorf("resolve destination initrd: %w", err)
	}

	dataDir := m.paths.InstanceDir(id)
	if err := m.stageStandbyCopy(ctx, dataDir, snapshotID, source.HypervisorType); err != nil {
		return nil, err
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(dataDir)
		}
	}()

	target := cloneStoredMetadataWithoutPendingStandbyCompression(source)
	target.DataDir = dataDir
	target.SocketPath = m.paths.InstanceSocket(id, starter.SocketName())
	target.VsockSocket = m.paths.InstanceSocket(id, hypervisor.VsockSocketNameForType(source.HypervisorType))
	target.HypervisorProcessIdentity.Clear()
	target.ExpiresAt = nil
	target.RestartPolicy = nil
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
	meta := &metadata{StoredMetadata: target, StandbyCopyGeneration: snapshotID, PreparedStandbyCopy: true}
	if err := m.saveMetadata(meta); err != nil {
		return nil, fmt.Errorf("publish destination instance: %w", err)
	}
	published = true
	_ = os.Remove(filepath.Join(dataDir, standbyImportMarker))
	return m.prepareStandbyCopy(ctx, meta)
}

const standbyImportMarker = ".standby-import"

func (m *manager) stageStandbyCopy(ctx context.Context, dataDir, snapshotID string, hvType hypervisor.Type) error {
	if _, err := os.Stat(dataDir); err == nil {
		marker, err := os.ReadFile(filepath.Join(dataDir, standbyImportMarker))
		if err != nil || string(marker) != snapshotID {
			return fmt.Errorf("%w: destination instance directory already exists", ErrAlreadyExists)
		}
		if err := os.RemoveAll(dataDir); err != nil {
			return fmt.Errorf("clean up interrupted standby copy: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	guestDir := m.paths.SnapshotGuestDir(snapshotID)
	if err := m.ensureSnapshotMemoryReady(ctx, guestDir, "", hvType); err != nil {
		return fmt.Errorf("prepare imported snapshot memory: %w", err)
	}
	stage := filepath.Join(m.paths.SnapshotDir(snapshotID), "standby-copy")
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := forkvm.CopyGuestDirectoryWithOptions(guestDir, stage, forkvm.CopyOptions{
		SkipRelativePaths: map[string]struct{}{"metadata.json": {}, standbyImportMarker: {}},
	}); err != nil {
		return fmt.Errorf("copy imported snapshot: %w", err)
	}
	if err := os.WriteFile(filepath.Join(stage, standbyImportMarker), []byte(snapshotID), 0600); err != nil {
		return err
	}
	if err := os.Rename(stage, dataDir); err != nil {
		return fmt.Errorf("reserve destination instance directory: %w", err)
	}
	return nil
}

func (m *manager) prepareStandbyCopy(ctx context.Context, meta *metadata) (*StandbyCopy, error) {
	inst := m.toInstanceWithoutHydration(ctx, meta)
	if inst.State != StatePaused {
		if inst.State != StateStandby {
			return nil, fmt.Errorf("%w: destination copy is %s", ErrInvalidState, inst.State)
		}
		loaded, err := m.restoreStandby(ctx, inst.Id, true)
		if err != nil {
			if ctx.Err() == nil {
				err = errors.Join(err, m.deleteInstanceLocked(context.WithoutCancel(ctx), inst.Id))
			}
			return nil, err
		}
		inst = *loaded
	}
	if inst.usesLinuxNetwork() && inst.IP == "" {
		return nil, fmt.Errorf("%w: destination has no reserved IP", ErrInvalidState)
	}
	return localStandbyCopy(inst.Id, meta.StandbyCopyGeneration, inst.IP)
}

func (m *manager) resumeStandbyCopy(ctx context.Context, meta *metadata, state State) (*Instance, error) {
	stored := &meta.StoredMetadata
	var alloc *network.Allocation
	if stored.usesLinuxNetwork() && !stored.SkipGuestAgent {
		var err error
		alloc, err = m.networkManager.GetAllocation(ctx, stored.Id)
		if err != nil {
			return nil, fmt.Errorf("read reserved destination IP: %w", err)
		}
		if alloc == nil || alloc.IP != stored.IP {
			return nil, fmt.Errorf("%w: prepared copy has no matching network reservation", ErrInvalidState)
		}
	}
	if state == StatePaused {
		hv, err := m.getHypervisor(stored.SocketPath, stored.HypervisorType)
		if err != nil {
			return nil, err
		}
		if err := hv.Resume(ctx); err != nil {
			m.invalidateCachedHypervisorState(stored.Id)
			return nil, fmt.Errorf("resume prepared copy: %w", err)
		}
		m.storeCachedHypervisorState(stored.Id, hypervisor.StateRunning)
	}
	if alloc != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 150*time.Second)
		defer cancel()
		if err := reconfigureGuestNetwork(ctx, stored, alloc); err != nil {
			return nil, fmt.Errorf("configure prepared copy network: %w", err)
		}
	}
	phase, _ := runningPhaseFromMarkers(stored)
	stored.Phases.Record(phase, time.Now().UTC())
	stored.SnapshotNetworkLimits = nil
	meta.PreparedStandbyCopy = false
	meta.StandbyCopyGeneration = ""
	if err := m.saveMetadata(meta); err != nil {
		return nil, fmt.Errorf("save resumed copy state: %w", err)
	}
	m.finishRestoreSnapshot(ctx, stored, m.paths.InstanceSnapshotLatest(stored.Id))
	inst := m.toInstanceWithoutHydration(ctx, meta)
	return &inst, nil
}

func sameStandbyEpoch(inst Instance, captured StoredMetadata) bool {
	return inst.Id == captured.Id && inst.StoppedAt != nil && captured.StoppedAt != nil && inst.StoppedAt.Equal(*captured.StoppedAt)
}

func (m *manager) DeleteStandbyCopy(ctx context.Context, id string, expected StandbyCopy) error {
	if expected.Generation == "" || expected.Host == "" {
		return fmt.Errorf("%w: host and copy generation are required", ErrInvalidRequest)
	}
	local, err := localStandbyCopy(id, expected.Generation, expected.IP)
	if err != nil {
		return err
	}
	if expected.Host != local.Host {
		return fmt.Errorf("%w: copy host does not match this host", ErrInvalidState)
	}

	lock := m.getInstanceLock(id)
	lock.Lock()
	defer lock.Unlock()

	meta, err := m.loadMetadata(id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	inst := m.toInstanceWithoutHydration(ctx, meta)
	if expected.Generation != meta.StandbyCopyGeneration || expected.IP != inst.IP {
		return fmt.Errorf("%w: copy generation or IP changed; instance retained", ErrInvalidState)
	}
	if meta.PreparedStandbyCopy && (inst.State == StatePaused || inst.State == StateStandby) {
		return m.deleteInstanceLocked(ctx, id)
	}
	rec, err := m.loadSnapshotRecord(expected.Generation)
	if err != nil {
		return err
	}
	if inst.State != StateStandby || !sameStandbyEpoch(inst, rec.StoredMetadata) {
		return fmt.Errorf("%w: source standby changed; instance retained", ErrInvalidState)
	}
	return m.deleteInstanceLocked(ctx, id)
}
