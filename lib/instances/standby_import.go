package instances

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/kernel/hypeman/lib/guest"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/firecracker"
	"github.com/kernel/hypeman/lib/instances/phasetracking"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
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

// CleanStandbyImportStaging removes stages left by interrupted imports. It runs
// at daemon startup, before imports are accepted. A stage it cannot remove is
// reported and retried on the next startup; it never blocks startup.
func CleanStandbyImportStaging(p *paths.Paths) error {
	dir := importStagingDir(p)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *manager) ImportStandby(ctx context.Context, req StandbyImportRequest) (*StandbyImportResult, error) {
	if validateInstanceName(req.ID) != nil || req.ImportID == "" || len(req.ImportID) > 128 {
		return nil, fmt.Errorf("%w: valid id and import_id are required", ErrInvalidRequest)
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	finish, err := m.admitInstanceMutation(req.ID, false)
	if err != nil {
		return nil, fmt.Errorf("%w: instance has an operation in progress", ErrAlreadyExists)
	}
	defer finish()
	lock, ownsLock := m.loadOrStoreInstanceLock(req.ID)
	if !lock.TryLock() {
		return nil, fmt.Errorf("%w: instance has an operation in progress", ErrAlreadyExists)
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
		if inst, err := m.currentInstanceWithoutHydration(ctx, req.ID); err == nil && inst.State == StateStandby && inst.ImportID == req.ImportID {
			return &StandbyImportResult{Instance: inst, Duration: time.Since(start)}, nil
		}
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
	archive, err := standbyarchive.NewReader(wire)
	if err != nil {
		return nil, importStreamError(wire, err)
	}
	defer archive.Close()
	data, err := archive.Metadata()
	if err != nil {
		return nil, importStreamError(wire, err)
	}
	var meta metadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("%w: invalid source metadata", ErrNotSupported)
	}
	cfg, err := m.preflightStandbyImport(ctx, req, archive.Manifest, &meta.StoredMetadata)
	if err != nil {
		return nil, err
	}
	// Reserve disk only; a standby instance holds no CPU or memory until it wakes.
	if m.resourceValidator != nil {
		if err := m.resourceValidator.ReserveAllocation(ctx, req.ID, 0, 0, 0, 0, 0, storedDiskReservationBytes(&meta.StoredMetadata), false); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrImportDisk, err)
		}
		defer m.resourceValidator.FinishAllocation(req.ID)
	}

	staging := importStagingDir(m.paths)
	if err := os.MkdirAll(staging, 0700); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(staging, req.ID+"-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stage)
	if err := archive.Extract(ctx, stage); err != nil {
		return nil, importStreamError(wire, err)
	}
	if resp.Trailer.Get(standbyarchive.StatusTrailer) != "complete" {
		return nil, importStreamError(wire, io.ErrUnexpectedEOF)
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
	// MkdirTemp creates the stage 0700; published instance directories are 0755.
	if err := os.Chmod(stage, 0755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(m.paths.GuestsDir(), 0755); err != nil {
		return nil, err
	}
	if err := writeMetadataFile(filepath.Join(stage, standbyarchive.MetadataPath), &meta); err != nil {
		return nil, err
	}
	if err := m.publishStandbyImport(ctx, req.ID, stage, &meta); err != nil {
		return nil, err
	}
	published = true
	inst := m.toInstanceWithoutHydration(ctx, &meta)
	m.notifyLifecycleEvent(ctx, LifecycleEventStandby, &inst)
	return &StandbyImportResult{Instance: &inst, Created: true, TransferBytes: wire.bytes, Duration: time.Since(start)}, nil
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

// stopFailedRestore stops a VMM whose restore failed after it started. Firecracker
// has no VMM shutdown API, so an instance still on its first wake after import
// (with or without networking) is killed and its runtime state dropped as stop
// does; other instances keep the existing Shutdown call.
func (m *manager) stopFailedRestore(ctx context.Context, hv hypervisor.Hypervisor, stored *StoredMetadata) error {
	if stored.ImportID == "" {
		_ = hv.Shutdown(ctx)
		return nil
	}
	if err := m.killHypervisor(context.WithoutCancel(ctx), &Instance{StoredMetadata: *stored}); err != nil {
		return err
	}
	if dialer, err := hypervisor.NewVsockDialer(stored.HypervisorType, stored.VsockSocket, stored.VsockCID); err == nil {
		guest.CloseConn(dialer.Key())
	}
	hypervisor.ReleaseVMMState(stored.HypervisorType, stored.SocketPath)
	_ = os.Remove(stored.VsockSocket)
	if matches, err := filepath.Glob(stored.VsockSocket + "_*"); err == nil {
		for _, match := range matches {
			_ = os.Remove(match)
		}
	}
	return nil
}
