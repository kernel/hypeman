package firecracker

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/kernel/hypeman/lib/hypervisor"
)

// PrepareFork updates Firecracker restore metadata for forked snapshots.
// Firecracker snapshot restore supports network overrides, but does not expose
// a public API for rewriting other snapshotted device paths.
// For standby/running forks, we persist source/target directory mapping so
// RestoreVM can temporarily alias source paths during snapshot load.
func (s *Starter) PrepareFork(ctx context.Context, req hypervisor.ForkPrepareRequest) (hypervisor.ForkPrepareResult, error) {
	_ = ctx
	if req.SnapshotConfigPath == "" {
		return hypervisor.ForkPrepareResult{}, nil
	}

	instanceDir := req.TargetDataDir
	if instanceDir == "" {
		// .../snapshots/snapshot-latest/config.json -> .../<instance-id>
		snapshotDir := filepath.Dir(req.SnapshotConfigPath)
		instanceDir = filepath.Dir(filepath.Dir(snapshotDir))
	}

	meta, err := loadRestoreMetadata(instanceDir)
	if err != nil {
		return hypervisor.ForkPrepareResult{}, err
	}

	changed := false
	result := hypervisor.ForkPrepareResult{}
	if req.Network != nil && req.Network.TAPDevice != "" {
		if len(meta.NetworkOverrides) == 0 {
			meta.NetworkOverrides = []networkOverride{{
				IfaceID:     "eth0",
				HostDevName: req.Network.TAPDevice,
			}}
			changed = true
		} else {
			for i := range meta.NetworkOverrides {
				if meta.NetworkOverrides[i].HostDevName != req.Network.TAPDevice {
					meta.NetworkOverrides[i].HostDevName = req.Network.TAPDevice
					changed = true
				}
			}
		}
	}
	crossesDataDirs := req.SourceDataDir != "" && req.TargetDataDir != "" && req.SourceDataDir != req.TargetDataDir
	switch {
	case meta.Jail != nil:
		// A jailed snapshot names its drives and vsock socket inside the jail, the
		// same in every instance, so the state file needs no rewrite and no source
		// alias. Only the copied jail inputs point at the source directory.
		if crossesDataDirs {
			changed = rebaseJailInputs(meta.Jail, req.SourceDataDir, req.TargetDataDir) || changed
			from, to := hypervisor.SnapshotDataRootDir(req.SourceDataDir), hypervisor.SnapshotDataRootDir(req.TargetDataDir)
			if from != "" && to != "" && from != to {
				changed = rebaseJailInputs(meta.Jail, from, to) || changed
			}
		}
		if req.TargetInitrdPath != "" {
			if !getJailerConfig().Enabled {
				return result, fmt.Errorf("destination cannot restore a jailed snapshot: %w", hypervisor.ErrNotSupported)
			}
			if meta.Jail.InitrdPath != "" && meta.Jail.InitrdPath != req.TargetInitrdPath {
				meta.Jail.InitrdPath = req.TargetInitrdPath
				changed = true
			}
		}
	case crossesDataDirs:
		updated, err := prepareSnapshotDataDirForFork(req.SnapshotConfigPath, meta, req.SourceDataDir, req.TargetDataDir)
		if err != nil {
			return hypervisor.ForkPrepareResult{}, err
		}
		changed = changed || updated
		result.RequiresSnapshotSourceAlias = needsSnapshotSourceDirAlias(meta, req.TargetDataDir)
	}

	if changed {
		if err := saveRestoreMetadataState(instanceDir, meta); err != nil {
			return hypervisor.ForkPrepareResult{}, err
		}
	}

	return result, nil
}
