package instances

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/qemu"
)

// Firecracker updates a retained base in place. Neither its name nor the
// presence of memory and state files says the current snapshot completed.
func (m *manager) publishForkSourceCheckpoint(meta *metadata) error {
	dir := m.paths.InstanceSnapshotLatest(meta.Id)
	err := withSnapshotSourceAliasReadLock(func() error {
		// Fork sources have no writable shared volumes. Flush the private disks
		// while the guest is still paused so disk and memory survive together.
		if err := syncPath(m.paths.InstanceOverlay(meta.Id)); err != nil {
			return err
		}
		for _, vol := range meta.Volumes {
			if vol.Overlay {
				if err := syncPath(m.paths.InstanceVolumeOverlay(meta.Id, vol.VolumeID)); err != nil {
					return err
				}
			}
		}
		if err := syncCheckpointTree(dir); err != nil {
			return err
		}
		return syncPath(filepath.Dir(dir))
	})
	if err != nil {
		return err
	}
	meta.ForkSourceCheckpointReady = true
	return m.writeMetadataFile(meta, true)
}

func syncCheckpointTree(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		switch {
		case entry.IsDir():
			err = syncCheckpointTree(path)
		case entry.Type().IsRegular():
			err = syncPath(path)
		default:
			return fmt.Errorf("unexpected checkpoint entry %s (%s)", path, entry.Type())
		}
		if err != nil {
			return err
		}
	}
	return syncPath(dir)
}

// Revoke permission to replay the checkpoint before a Resume RPC: even a
// failed reply can mean the guest ran and wrote to disk.
func (m *manager) invalidateForkSourceCheckpoint(meta *metadata) error {
	if !meta.ForkSourceRestorePending {
		return nil
	}
	meta.ForkSourceCheckpointReady = false
	return m.writeMetadataFile(meta, true)
}

func requireForkSourceCheckpoint(stored *StoredMetadata) error {
	if !stored.ForkSourceCheckpointReady {
		return fmt.Errorf("%w: no verified, unconsumed checkpoint for fork source %s", ErrInvalidState, stored.Id)
	}
	return nil
}

// QEMU launches with the CID in its checkpoint, not the one in metadata.
// Reconcile before spawn so another interrupted restore can also find its agent.
func (m *manager) prepareForkSourceCheckpointRestore(meta *metadata, dir string) error {
	if err := requireForkSourceCheckpoint(&meta.StoredMetadata); err != nil {
		return err
	}
	if meta.HypervisorType != hypervisor.TypeQEMU && meta.HypervisorType != hypervisor.TypeQEMUMicroVM {
		return nil
	}
	unlock := hypervisor.LockSnapshotSourceAliasReaders()
	cid, err := qemu.SnapshotVsockCID(dir)
	unlock()
	if err != nil {
		return fmt.Errorf("read fork source checkpoint CID: %w", err)
	}
	if cid == meta.VsockCID {
		return nil
	}
	meta.VsockCID = cid
	return m.saveMetadataDurably(meta)
}
