package instances

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/kernel/hypeman/lib/forkvm"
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
	if err := m.prepareRestorePayload(stage, restored, keepMemory); err != nil {
		return err
	}
	return withSnapshotSourceAliasReadLock(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := exchangeGuestDirectories(staged, restored.DataDir); err != nil {
			return fmt.Errorf("exchange snapshot and instance directories: %w", err)
		}
		return nil
	})
}

func (m *manager) prepareRestorePayload(stage *paths.Paths, restored *metadata, keepMemory bool) error {
	id := restored.Id
	disks := []string{stage.InstanceOverlay(id), stage.InstanceConfigDisk(id)}
	for _, vol := range restored.Volumes {
		if vol.Overlay {
			disks = append(disks, stage.InstanceVolumeOverlay(id, vol.VolumeID))
		}
	}
	for _, disk := range disks {
		info, err := os.Lstat(disk)
		if err != nil {
			return fmt.Errorf("inspect staged disk %s: %w", disk, err)
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("invalid staged disk %s", disk)
		}
	}
	if keepMemory {
		if !m.hasSnapshot(stage.InstanceDir(id)) {
			return fmt.Errorf("missing staged memory checkpoint")
		}
	} else if err := os.RemoveAll(stage.InstanceSnapshots(id)); err != nil {
		return fmt.Errorf("discard staged memory checkpoint: %w", err)
	}
	if err := writeMetadataFile(stage.InstanceMetadata(id), restored); err != nil {
		return fmt.Errorf("stage restored metadata: %w", err)
	}
	return nil
}
