package instances

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/firecracker"
	"github.com/kernel/hypeman/lib/instances/phasetracking"
	"github.com/kernel/hypeman/lib/network"
	restartpolicy "github.com/kernel/hypeman/lib/restart-policy"
	"github.com/kernel/hypeman/lib/standbyarchive"
)

var (
	ErrImportSourceCanceled = errors.New("standby export canceled or interrupted")
	ErrImportSource         = errors.New("standby export unavailable")
	ErrImportDependency     = errors.New("missing standby import dependency")
	ErrImportDisk           = errors.New("insufficient disk for standby import")
)

type StandbyImportRequest struct {
	ID, ImportID, SourceURL, SourceBearerToken string
}

// importStandby pulls, verifies and publishes one import. It runs as a background
// job started by StartStandbyImport and counts the bytes read from the source in
// transferred.
func (m *manager) importStandby(ctx context.Context, req StandbyImportRequest, transferred *atomic.Int64) (err error) {
	// Like the export, the import ends only after transferIdleTimeout without data
	// from the source, so a large transfer is not cut off at a fixed time.
	ctx, touch, cancel := withIdleTimeout(ctx)
	defer cancel()
	defer func() { err = stalledOr(ctx, err) }()

	finish, err := m.admitInstanceMutation(req.ID, false)
	if err != nil {
		return fmt.Errorf("%w: instance has an operation in progress", ErrAlreadyExists)
	}
	defer finish()
	lock, ownsLock := m.loadOrStoreInstanceLock(req.ID)
	if !lock.TryLock() {
		return fmt.Errorf("%w: instance has an operation in progress", ErrAlreadyExists)
	}
	// An import that publishes nothing drops the lock entry it created, as create does.
	exists, published := false, false
	defer func() {
		if ownsLock && !exists && !published {
			m.instanceLocks.CompareAndDelete(req.ID, lock)
		}
		lock.Unlock()
	}()
	if _, err := os.Lstat(m.paths.InstanceDir(req.ID)); err == nil {
		exists = true
		return fmt.Errorf("%w: instance already exists", ErrAlreadyExists)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	resp, err := m.pullStandbyExport(ctx, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	wire := &byteCounter{Reader: resp.Body, touch: touch, bytes: transferred}
	archive, err := standbyarchive.NewReader(wire)
	if err != nil {
		return importStreamError(wire, err)
	}
	defer archive.Close()
	data, err := archive.Metadata()
	if err != nil {
		return importStreamError(wire, err)
	}
	var meta metadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return fmt.Errorf("%w: invalid source metadata", ErrNotSupported)
	}
	cfg, err := m.preflightStandbyImport(ctx, req, archive.Manifest, &meta.StoredMetadata)
	if err != nil {
		return err
	}
	// Reserve disk only; a standby instance holds no CPU or memory until it wakes.
	if m.resourceValidator != nil {
		if err := m.resourceValidator.ReserveAllocation(ctx, req.ID, 0, 0, 0, 0, 0, storedDiskReservationBytes(&meta.StoredMetadata), false); err != nil {
			return fmt.Errorf("%w: %v", ErrImportDisk, err)
		}
		defer m.resourceValidator.FinishAllocation(req.ID)
	}

	staging := importsDir(m.paths)
	if err := os.MkdirAll(staging, 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(staging, req.ID+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := archive.Extract(ctx, stage); err != nil {
		return importStreamError(wire, err)
	}
	if resp.Trailer.Get(standbyarchive.StatusTrailer) != "complete" {
		return importStreamError(wire, io.ErrUnexpectedEOF)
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
	// Like a fork, the target starts its own accounting; the source keeps its history.
	stored.ExitCode = nil
	stored.ExitMessage = ""
	stored.RestartStatus = restartpolicy.Status{}
	stored.Phases.Reset()
	stored.Phases.Record(phasetracking.PhaseStandby, time.Now().UTC())
	meta.AutoStandbyRuntime = nil
	meta.HealthCheckRuntime = nil
	if err := firecracker.RebaseStandbyImport(stage, archive.Manifest.SourceDataDir, filepath.Clean(m.paths.DataDir()), archive.Manifest.Jailed, cfg); err != nil {
		return fmt.Errorf("%w: rebase Firecracker state: %v", ErrNotSupported, err)
	}
	if archive.Manifest.Jailed {
		// The jailer hard-links read-only inputs without changing their ownership.
		if err := os.Chmod(filepath.Join(stage, standbyarchive.ConfigDiskPath), 0644); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(stage, "logs"), 0755); err != nil {
		return err
	}
	// MkdirTemp creates the stage 0700; published instance directories are 0755.
	if err := os.Chmod(stage, 0755); err != nil {
		return err
	}
	if err := os.MkdirAll(m.paths.GuestsDir(), 0755); err != nil {
		return err
	}
	if err := writeMetadataFile(filepath.Join(stage, standbyarchive.MetadataPath), &meta); err != nil {
		return err
	}
	if err := m.publishStandbyImport(ctx, req.ID, stage, &meta); err != nil {
		return err
	}
	published = true
	inst := m.toInstanceWithoutHydration(ctx, &meta)
	m.notifyLifecycleEvent(ctx, LifecycleEventStandby, &inst)
	return nil
}

// publishStandbyImport admits the name, reserves the address and renames the stage
// into place under forkMetadataMu, so admission stays atomic with forks.
func (m *manager) publishStandbyImport(ctx context.Context, id, stage string, meta *metadata) error {
	m.forkMetadataMu.Lock()
	defer m.forkMetadataMu.Unlock()
	stored := &meta.StoredMetadata
	if err := m.ensureImportNameAvailable(ctx, stored.Name); err != nil {
		return err
	}
	if stored.NetworkEnabled {
		// ReserveIdentity also rejects a name held by a pending network allocation.
		identity, release, err := m.networkManager.ReserveIdentity(ctx, network.AllocateRequest{InstanceID: id, InstanceName: stored.Name})
		if errors.Is(err, network.ErrNameExists) {
			return fmt.Errorf("%w: instance name '%s' already exists in network", ErrAlreadyExists, stored.Name)
		}
		if err != nil {
			return fmt.Errorf("reserve target network identity: %w", err)
		}
		defer release()
		stored.IP, stored.MAC = identity.IP, identity.MAC
	}
	if err := writeMetadataFile(filepath.Join(stage, standbyarchive.MetadataPath), meta); err != nil {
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

func (m *manager) ensureImportNameAvailable(ctx context.Context, name string) error {
	exists, err := m.instanceNameExists(ctx, name, "standby_import")
	if err != nil {
		return fmt.Errorf("check instance name availability: %w", err)
	}
	if exists {
		return fmt.Errorf("%w: instance name '%s' already exists", ErrAlreadyExists, name)
	}
	return nil
}
