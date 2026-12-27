package instances

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/kernel/hypeman/lib/forkvm"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/vz/shimconfig"
	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/paths"
)

// The directory exchange is the commit point. Before it, only the staged
// copy is disposable. After it, the same staging path holds the old guest.
func (m *manager) replaceInstanceWithSnapshotPayload(ctx context.Context, snapshotID string, restored *metadata, keepMemory bool) error {
	root := m.paths.SnapshotRestoreStagingDir()
	if err := os.MkdirAll(root, 0700); err != nil {
		return fmt.Errorf("create restore staging: %w", err)
	}
	work, err := os.MkdirTemp(root, "restore-")
	if err != nil {
		return fmt.Errorf("create restore workspace: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil {
			logger.FromContext(ctx).WarnContext(ctx, "failed to clean up snapshot restore", "instance_id", restored.Id, "error", err)
		}
	}()
	stage := paths.New(work)
	staged := stage.InstanceDir(restored.Id)
	if err := forkvm.CopyGuestDirectory(m.paths.SnapshotGuestDir(snapshotID), staged); err != nil {
		if errors.Is(err, forkvm.ErrSparseCopyUnsupported) {
			return fmt.Errorf("restore requires sparse-capable filesystem (SEEK_DATA/SEEK_HOLE unsupported): %w", err)
		}
		return fmt.Errorf("stage snapshot payload: %w", err)
	}
	if err := prepareRestorePayload(stage, restored, keepMemory); err != nil {
		return err
	}
	return withSnapshotSourceAliasReadLock(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := exchangeGuestDirectories(staged, restored.DataDir); err != nil {
			return fmt.Errorf("exchange snapshot and instance directories: %w", err)
		}
		// Publish the new allocation before cleaning up the retired guest.
		m.syncAdmissionAllocation(restored)
		return nil
	})
}

func prepareRestorePayload(stage *paths.Paths, restored *metadata, keepMemory bool) error {
	id := restored.Id
	disks := []string{stage.InstanceOverlay(id), stage.InstanceConfigDisk(id)}
	for _, vol := range restored.Volumes {
		if vol.Overlay {
			disks = append(disks, stage.InstanceVolumeOverlay(id, vol.VolumeID))
		}
	}
	for _, disk := range disks {
		if err := validateStagedFile(disk); err != nil {
			return err
		}
	}
	if keepMemory {
		if err := validateStagedCheckpoint(stage.InstanceSnapshotLatest(id), restored.HypervisorType); err != nil {
			return err
		}
	} else if err := os.RemoveAll(stage.InstanceSnapshots(id)); err != nil {
		return fmt.Errorf("discard staged memory checkpoint: %w", err)
	}
	if err := writeMetadataFile(stage.InstanceMetadata(id), restored); err != nil {
		return fmt.Errorf("stage restored metadata: %w", err)
	}
	return nil
}

func validateStagedFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect staged file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("invalid staged file %s", filepath.Base(path))
	}
	return nil
}

// A nonempty snapshot directory can still be missing the state or memory
// file the backend opens on resume. Check the copy, not the mutable source.
func validateStagedCheckpoint(dir string, backend hypervisor.Type) error {
	var state, memory string
	switch backend {
	case hypervisor.TypeFirecracker:
		state, memory = "state", "memory"
	case hypervisor.TypeCloudHypervisor:
		if err := validateStagedFile(filepath.Join(dir, "config.json")); err != nil {
			return err
		}
		state, memory = "state.json", "memory-ranges"
	case hypervisor.TypeQEMU, hypervisor.TypeQEMUMicroVM:
		state, memory = "qemu-config.json", "memory"
	case hypervisor.TypeVZ:
		return validateStagedVZCheckpoint(dir)
	default:
		return fmt.Errorf("%w: unknown checkpoint format for %s", ErrNotSupported, backend)
	}
	if err := validateStagedFile(filepath.Join(dir, state)); err != nil {
		return err
	}
	for _, suffix := range []string{"", ".zst", ".lz4"} {
		err := validateStagedFile(filepath.Join(dir, memory+suffix))
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return fmt.Errorf("missing staged memory file %s", memory)
}

func validateStagedVZCheckpoint(dir string) error {
	path := filepath.Join(dir, shimconfig.SnapshotManifestFile)
	if err := validateStagedFile(path); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read staged vz manifest: %w", err)
	}
	var manifest shimconfig.SnapshotManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("decode staged vz manifest: %w", err)
	}
	file := manifest.MachineStateFile
	if file == "" {
		file = shimconfig.SnapshotMachineStateFile
	}
	if err := paths.ValidatePathComponent(file); err != nil {
		return fmt.Errorf("invalid staged vz machine state filename: %w", err)
	}
	return validateStagedFile(filepath.Join(dir, file))
}
