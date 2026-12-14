package instances

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/firecracker"
	"github.com/kernel/hypeman/lib/instances/phasetracking"
	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	restartpolicy "github.com/kernel/hypeman/lib/restart-policy"
	"github.com/kernel/hypeman/lib/standbyarchive"
	"github.com/kernel/hypeman/lib/volumes"
)

var (
	ErrImportSourceCanceled = errors.New("standby export canceled or interrupted")
	ErrImportSource         = errors.New("standby export unavailable")
	ErrImportDependency     = errors.New("missing standby import dependency")
	ErrImportDisk           = errors.New("insufficient disk for standby import")
)

type StandbyImportRequest struct {
	ID, ImportID, SourceURL, SourceBearerToken string
	AllocateNetwork                            bool
}

type StandbyImportResult struct {
	Instance      *Instance
	Created       bool
	TransferBytes int64
	Duration      time.Duration
}

type StandbyImporter interface {
	ImportStandby(context.Context, StandbyImportRequest) (*StandbyImportResult, error)
}

func importStagingDir(p *paths.Paths) string { return filepath.Join(p.DataDir(), "import-staging") }

// CleanStandbyImportStaging runs at daemon startup before accepting imports.
func CleanStandbyImportStaging(ctx context.Context, p *paths.Paths, vm volumes.Manager) error {
	dir := importStagingDir(p)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// The metadata is written before making the first durable volume attachment.
		stage := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			data, err := os.ReadFile(filepath.Join(stage, standbyarchive.MetadataPath))
			if err == nil {
				var meta StoredMetadata
				if json.Unmarshal(data, &meta) == nil && paths.ValidatePathComponent(meta.Id) == nil {
					if _, err := os.Stat(p.InstanceDir(meta.Id)); errors.Is(err, os.ErrNotExist) {
						if err := releaseImportVolumes(ctx, vm, meta.Id, meta.Volumes); err != nil {
							return err
						}
					}
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := os.RemoveAll(stage); err != nil {
			return err
		}
	}
	return nil
}

func (m *manager) ImportStandby(ctx context.Context, req StandbyImportRequest) (*StandbyImportResult, error) {
	if validateInstanceName(req.ID) != nil || req.ImportID == "" || len(req.ImportID) > 128 {
		return nil, fmt.Errorf("%w: valid id and import_id are required", ErrInvalidRequest)
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	lock, ownsLock := m.loadOrStoreInstanceLock(req.ID)
	if !lock.TryLock() {
		return nil, fmt.Errorf("%w: instance has an operation in progress", ErrAlreadyExists)
	}
	// An import that publishes nothing drops the lock entry it created, as create does.
	removeLock := ownsLock
	defer func() {
		if removeLock {
			m.instanceLocks.CompareAndDelete(req.ID, lock)
		}
		lock.Unlock()
	}()
	if inst, err := m.currentInstanceWithoutHydration(ctx, req.ID); err == nil {
		removeLock = false
		if inst.State == StateStandby && inst.ImportID == req.ImportID {
			return &StandbyImportResult{Instance: inst, Duration: time.Since(start)}, nil
		}
		return nil, ErrAlreadyExists
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if _, err := os.Lstat(m.paths.InstanceDir(req.ID)); err == nil {
		removeLock = false
		return nil, ErrAlreadyExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	resp, err := m.pullStandbyExport(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	wire := &byteCounter{Reader: resp.Body}
	archive, err := standbyarchive.Open(wire)
	if err != nil {
		return nil, importStreamError(resp, wire, err)
	}
	defer archive.Close()
	data, err := archive.Metadata()
	if err != nil {
		return nil, importStreamError(resp, wire, err)
	}
	var meta metadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("%w: invalid source metadata", ErrNotSupported)
	}
	cfg, err := m.preflightStandbyImport(ctx, req, archive.Manifest, &meta.StoredMetadata)
	if err != nil {
		return nil, err
	}

	staging := importStagingDir(m.paths)
	if err := os.MkdirAll(staging, 0700); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(staging, req.ID+"-")
	if err != nil {
		return nil, err
	}
	keepStage := false
	defer func() {
		if !keepStage {
			_ = os.RemoveAll(stage)
		}
	}()
	if err := archive.Extract(ctx, stage); err != nil {
		return nil, importStreamError(resp, wire, err)
	}
	if resp.Trailer.Get(standbyarchive.StatusTrailer) != "complete" {
		return nil, importStreamError(resp, wire, io.ErrUnexpectedEOF)
	}

	stored := &meta.StoredMetadata
	stored.DataDir = m.paths.InstanceDir(req.ID)
	stored.SocketPath = m.paths.InstanceSocket(req.ID, hypervisor.SocketNameForType(hypervisor.TypeFirecracker))
	stored.VsockSocket = cfg.VsockSocket
	stored.HypervisorProcessIdentity.Clear()
	stored.PendingStandbyCompression = nil
	stored.ImportID = req.ImportID
	stored.IP, stored.MAC = "", ""
	stored.PendingNetworkReconfigure = stored.NetworkEnabled
	// The source keeps its history while it stays in standby, so the target starts
	// its own phase, exit and restart accounting, as a fork does.
	stored.ExitCode = nil
	stored.ExitMessage = ""
	stored.RestartStatus = restartpolicy.Status{}
	stored.Phases.Reset()
	stored.Phases.Record(phasetracking.PhaseStandby, time.Now().UTC())
	meta.AutoStandbyRuntime = nil
	meta.HealthCheckRuntime = nil
	if err := firecracker.RebaseStandbyImport(stage, archive.Manifest.SourceDataDir, filepath.Clean(m.paths.DataDir()), archive.Manifest.Jailed, cfg); err != nil {
		return nil, fmt.Errorf("%w: rebase Firecracker state: %v", ErrNotSupported, err)
	}
	if archive.Manifest.Jailed {
		// The jailer hard-links read-only inputs without changing their ownership.
		if err := os.Chmod(filepath.Join(stage, standbyarchive.ConfigDiskPath), 0644); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Join(stage, "logs"), 0755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(m.paths.GuestsDir(), 0755); err != nil {
		return nil, err
	}
	// Startup cleanup reads the staged metadata to release volumes, so it is
	// written before the first durable attachment.
	if err := writeStagedImportMetadata(stage, &meta); err != nil {
		return nil, err
	}
	// An attachment under this ID with no published instance is left by an interrupted import.
	if err := releaseImportVolumes(ctx, m.volumeManager, req.ID, stored.Volumes); err != nil {
		return nil, fmt.Errorf("%w: release stale import attachments: %v", ErrImportDependency, err)
	}
	var attached []VolumeAttachment
	published := false
	defer func() {
		if !published {
			if err := releaseImportVolumes(context.WithoutCancel(ctx), m.volumeManager, req.ID, attached); err != nil {
				keepStage = true
				logger.FromContext(ctx).ErrorContext(ctx, "release standby import volumes", "instance_id", req.ID, "error", err)
			}
		}
	}()
	for _, vol := range stored.Volumes {
		if err := m.volumeManager.AttachVolume(ctx, vol.VolumeID, volumes.AttachVolumeRequest{InstanceID: req.ID, MountPath: vol.MountPath, Readonly: true}); err != nil {
			return nil, fmt.Errorf("%w: attach target volume %s: %v", ErrImportDependency, vol.VolumeID, err)
		}
		attached = append(attached, vol)
	}
	if err := m.publishStandbyImport(ctx, req.ID, stage, &meta); err != nil {
		return nil, err
	}
	published = true
	removeLock = false
	inst := m.toInstanceWithoutHydration(ctx, &meta)
	m.notifyLifecycleEvent(ctx, LifecycleEventStandby, &inst)
	return &StandbyImportResult{Instance: &inst, Created: true, TransferBytes: wire.bytes, Duration: time.Since(start)}, nil
}

// publishStandbyImport admits the name, reserves the target address and renames
// the staged instance into place. forkMetadataMu covers only these steps, so name
// admission and publication stay atomic with forks without waiting on volume I/O.
func (m *manager) publishStandbyImport(ctx context.Context, id, stage string, meta *metadata) error {
	m.forkMetadataMu.Lock()
	defer m.forkMetadataMu.Unlock()
	stored := &meta.StoredMetadata
	if err := m.ensureInstanceNameAvailableForSnapshotFork(ctx, stored.Name, stored.NetworkEnabled); err != nil {
		return err
	}
	if stored.NetworkEnabled {
		identity, release, err := m.networkManager.ReserveIdentity(ctx, network.AllocateRequest{InstanceID: id, InstanceName: stored.Name})
		if errors.Is(err, network.ErrNameExists) {
			return ErrAlreadyExists
		}
		if err != nil {
			return fmt.Errorf("reserve target network identity: %w", err)
		}
		defer release()
		stored.IP, stored.MAC = identity.IP, identity.MAC
	}
	if err := writeStagedImportMetadata(stage, meta); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(stage, stored.DataDir); err != nil {
		return fmt.Errorf("publish standby instance: %w", err)
	}
	m.syncAdmissionAllocation(meta)
	return nil
}

func writeStagedImportMetadata(stage string, meta *metadata) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stage, standbyarchive.MetadataPath), data, 0600)
}

func releaseImportVolumes(ctx context.Context, m volumes.Manager, id string, vols []VolumeAttachment) error {
	var err error
	for _, v := range vols {
		vol, e := m.GetVolume(ctx, v.VolumeID)
		if errors.Is(e, volumes.ErrNotFound) {
			continue
		}
		if e == nil && slices.ContainsFunc(vol.Attachments, func(a volumes.Attachment) bool { return a.InstanceID == id }) {
			e = m.DetachVolume(ctx, v.VolumeID, id)
		}
		err = errors.Join(err, e)
	}
	return err
}
