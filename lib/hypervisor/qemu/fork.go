package qemu

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/kernel/hypeman/lib/hypervisor"
)

// SnapshotVsockCID reads the address RestoreVM will pass to vhost-vsock.
func SnapshotVsockCID(dir string) (int64, error) {
	saved, err := loadVMConfig(dir)
	if err != nil {
		return 0, err
	}
	if saved.VsockCID < 3 || saved.VsockCID >= math.MaxUint32 {
		return 0, fmt.Errorf("invalid QEMU checkpoint CID %d", saved.VsockCID)
	}
	return saved.VsockCID, nil
}

// PrepareFork prepares QEMU fork state by rewriting snapshot VM config when a
// snapshot path is provided. For stopped forks (no snapshot), this is a no-op.
func (s *Starter) PrepareFork(ctx context.Context, req hypervisor.ForkPrepareRequest) (hypervisor.ForkPrepareResult, error) {
	_ = ctx
	if req.SnapshotConfigPath == "" {
		return hypervisor.ForkPrepareResult{}, nil
	}

	snapshotDir := filepath.Dir(req.SnapshotConfigPath)
	saved, err := loadVMConfig(snapshotDir)
	if err != nil {
		// The generic path points to CH's config.json; for QEMU, require qemu-config.json.
		expectedPath := filepath.Join(snapshotDir, vmConfigFile)
		if _, statErr := os.Stat(expectedPath); statErr != nil {
			return hypervisor.ForkPrepareResult{}, fmt.Errorf("load qemu snapshot config %q: %w", expectedPath, err)
		}
		return hypervisor.ForkPrepareResult{}, fmt.Errorf("load qemu snapshot config: %w", err)
	}
	if _, err := s.validateSnapshotMachineType(saved.MachineType); err != nil {
		return hypervisor.ForkPrepareResult{}, fmt.Errorf("select qemu fork machine type: %w", err)
	}
	cfg := saved.VMConfig

	if req.SourceDataDir != "" && req.TargetDataDir != "" && req.SourceDataDir != req.TargetDataDir {
		cfg = rewriteQEMUConfigPaths(cfg, req.SourceDataDir, req.TargetDataDir)
	}

	if req.VsockCID > 0 {
		cfg.VsockCID = req.VsockCID
	}
	if req.VsockSocket != "" {
		cfg.VsockSocket = req.VsockSocket
	}
	if req.SerialLogPath != "" {
		cfg.SerialLogPath = req.SerialLogPath
	}

	if req.Network != nil {
		for i := range cfg.Networks {
			if req.Network.TAPDevice != "" {
				cfg.Networks[i].TAPDevice = req.Network.TAPDevice
			}
			if req.Network.MAC != "" {
				cfg.Networks[i].MAC = req.Network.MAC
			}
			if req.Network.IP != "" {
				cfg.Networks[i].IP = req.Network.IP
			}
			if req.Network.Netmask != "" {
				cfg.Networks[i].Netmask = req.Network.Netmask
			}
		}
	}

	saved.VMConfig = cfg
	if err := replaceForkConfig(snapshotDir, saved); err != nil {
		return hypervisor.ForkPrepareResult{}, fmt.Errorf("write qemu snapshot config: %w", err)
	}
	return hypervisor.ForkPrepareResult{
		VsockCIDUpdated: req.VsockCID > 0,
	}, nil
}

// A CID rewrite must leave either the old restore config or the new one,
// including if the process or host dies before instance metadata is updated.
func replaceForkConfig(dir string, config savedVMConfig) error {
	tmp, err := os.CreateTemp(dir, ".qemu-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := json.NewEncoder(tmp).Encode(config); err != nil {
		return err
	}
	if err := tmp.Chmod(0644); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, vmConfigFile)); err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func rewriteQEMUConfigPaths(cfg hypervisor.VMConfig, sourceDir, targetDir string) hypervisor.VMConfig {
	replace := func(value string) string {
		if value == sourceDir || strings.HasPrefix(value, sourceDir+"/") {
			return targetDir + strings.TrimPrefix(value, sourceDir)
		}
		return value
	}

	for i := range cfg.Disks {
		cfg.Disks[i].Path = replace(cfg.Disks[i].Path)
	}

	cfg.SerialLogPath = replace(cfg.SerialLogPath)
	cfg.VsockSocket = replace(cfg.VsockSocket)
	cfg.KernelPath = replace(cfg.KernelPath)
	cfg.InitrdPath = replace(cfg.InitrdPath)
	if cfg.Firmware != nil {
		cfg.Firmware.CodePath = replace(cfg.Firmware.CodePath)
		cfg.Firmware.VarsPath = replace(cfg.Firmware.VarsPath)
	}
	if cfg.TPM != nil {
		cfg.TPM.SocketPath = replace(cfg.TPM.SocketPath)
		cfg.TPM.StateDir = replace(cfg.TPM.StateDir)
	}

	return cfg
}
