//go:build darwin

// Package vz implements the hypervisor.Hypervisor interface for
// Apple's Virtualization.framework on macOS via the vz-shim subprocess.
package vz

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/Code-Hex/vz/v4"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/vz/shimconfig"
	"github.com/kernel/hypeman/lib/logger"
	"github.com/kernel/hypeman/lib/paths"
)

func init() {
	hypervisor.RegisterSocketName(hypervisor.TypeVZ, "vz.sock")
	// Capabilities are resolved per registry read: snapshot/standby/fork
	// support depends on the host macOS version probe, not on init order.
	// No LaunchCheck: the vz-shim binary ships embedded in hypeman.
	hypervisor.RegisterRuntime(hypervisor.TypeVZ, hypervisor.RuntimeRegistration{
		Capabilities: capabilities,
	})
	hypervisor.RegisterVsockSocketName(hypervisor.TypeVZ, "vz.vsock")
	hypervisor.RegisterVsockDialerFactory(hypervisor.TypeVZ, NewVsockDialer)
	hypervisor.RegisterClientFactory(hypervisor.TypeVZ, func(socketPath string) (hypervisor.Hypervisor, error) {
		return NewClient(socketPath)
	})
}

// extractShim returns the path of the embedded vz-shim in the data directory,
// extracting it if it is missing. The shim is signed with its entitlements at
// build time, so it only needs to be written out.
func extractShim(p *paths.Paths) (string, error) {
	digest := sha256.Sum256(vzShimBinary)
	path := p.SystemVZShim(hex.EncodeToString(digest[:]), runtime.GOARCH)
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("create vz-shim dir: %w", err)
	}
	lockFile, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return "", fmt.Errorf("open vz-shim lock: %w", err)
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return "", fmt.Errorf("lock vz-shim extraction: %w", err)
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

	// Another process may have extracted it while we waited on the lock.
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}

	f, err := os.CreateTemp(dir, "vz-shim-*")
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := f.Name()
	defer os.Remove(tmpPath)
	if _, err := f.Write(vzShimBinary); err != nil {
		f.Close()
		return "", fmt.Errorf("write vz-shim binary: %w", err)
	}
	if err := f.Chmod(0755); err != nil {
		f.Close()
		return "", fmt.Errorf("chmod vz-shim binary: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("close vz-shim binary: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return "", fmt.Errorf("install vz-shim: %w", err)
	}
	return path, nil
}

// Starter implements hypervisor.VMStarter for Virtualization.framework.
type Starter struct{}

// NewStarter creates a new vz starter.
func NewStarter() *Starter {
	return &Starter{}
}

var _ hypervisor.VMStarter = (*Starter)(nil)

func (s *Starter) ValidateConfig(config hypervisor.VMConfig) error {
	if config.EffectiveBootMode() != hypervisor.BootModeMacOS {
		return hypervisor.ValidateDirectRawConfig("vz", config)
	}
	if err := hypervisor.ValidateBootConfig(config); err != nil {
		return err
	}
	if config.HotplugBytes != 0 || config.EnableRosetta || config.GuestMemory.EnableBalloon || config.GuestMemory.RequireBalloon || len(config.PCIDevices) != 0 || config.VGPUDevicePath != "" {
		return fmt.Errorf("macOS does not support hotplug, ballooning, Rosetta shares or PCI passthrough")
	}
	// The boot disk comes first; VZ does not boot macOS from a later disk. It is a
	// writable ASIF overlay on its image's layers. Any other disk, such as the guest
	// agent disk, is read-only and raw.
	if boot := config.Disks; len(boot) == 0 || boot[0].Readonly || boot[0].EffectiveFormat() != hypervisor.DiskFormatASIF || len(boot[0].Parents) == 0 {
		return fmt.Errorf("macOS requires a writable ASIF boot disk with its image layers first")
	}
	for _, disk := range config.Disks[1:] {
		if !disk.Readonly || len(disk.Parents) != 0 || disk.EffectiveFormat() != hypervisor.DiskFormatRaw {
			return fmt.Errorf("macOS disks after the boot disk must be read-only raw disks")
		}
	}
	if config.VCPUs < 2 || uint(config.VCPUs) > vz.VirtualMachineConfigurationMaximumAllowedCPUCount() {
		return fmt.Errorf("macOS CPU count is outside the host's supported range")
	}
	if config.MemoryBytes < 4<<30 || uint64(config.MemoryBytes) > vz.VirtualMachineConfigurationMaximumAllowedMemorySize() || config.MemoryBytes%(1<<20) != 0 {
		return fmt.Errorf("macOS memory is outside the host's supported range or is not whole MiB")
	}
	return nil
}

func (s *Starter) SocketName() string {
	return "vz.sock"
}

// GetBinaryPath extracts the embedded vz-shim and returns its path.
func (s *Starter) GetBinaryPath(p *paths.Paths, version string) (string, error) {
	return extractShim(p)
}

// GetVersion returns "vz-shim".
func (s *Starter) GetVersion(p *paths.Paths) (string, error) {
	return "vz-shim", nil
}

func (s *Starter) ResolveVersion(p *paths.Paths, requested string) (string, error) {
	if requested != "" && requested != "vz-shim" {
		return "", fmt.Errorf("unsupported vz version %q", requested)
	}
	return "vz-shim", nil
}

// StartVM spawns a vz-shim subprocess to host the VM.
func (s *Starter) StartVM(ctx context.Context, p *paths.Paths, version string, socketPath string, config hypervisor.VMConfig) (int, hypervisor.Hypervisor, error) {
	if err := s.ValidateConfig(config); err != nil {
		return 0, nil, fmt.Errorf("validate vz config: %w", err)
	}
	shimConfig := buildShimConfigFromVMConfig(config, socketPath)
	return s.startShim(ctx, p, version, shimConfig, 30*time.Second)
}

// RestoreVM starts a vz-shim process and restores VM state from a snapshot.
// The VM is in paused state after restore; caller should call Resume().
func (s *Starter) RestoreVM(ctx context.Context, p *paths.Paths, version string, socketPath string, snapshotPath string) (int, hypervisor.Hypervisor, error) {
	manifestPath := filepath.Join(snapshotPath, shimconfig.SnapshotManifestFile)
	manifestData, err := os.ReadFile(manifestPath)
	if err != nil {
		return 0, nil, fmt.Errorf("read snapshot manifest: %w", err)
	}

	var manifest shimconfig.SnapshotManifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return 0, nil, fmt.Errorf("decode snapshot manifest: %w", err)
	}
	if manifest.Hypervisor != "" && manifest.Hypervisor != string(hypervisor.TypeVZ) {
		return 0, nil, fmt.Errorf("snapshot hypervisor mismatch: expected vz, got %s", manifest.Hypervisor)
	}
	if manifest.MachineStateFile == "" {
		manifest.MachineStateFile = shimconfig.SnapshotMachineStateFile
	}

	restorePath := filepath.Join(snapshotPath, manifest.MachineStateFile)
	if _, err := os.Stat(restorePath); err != nil {
		return 0, nil, fmt.Errorf("snapshot machine state not found: %w", err)
	}

	shimConfig := manifest.ShimConfig
	if shimConfig.MacHardwareModelData != "" || shimConfig.MacMachineIdentifierData != "" || shimConfig.MacAuxStoragePath != "" {
		if shimConfig.MacHardwareModelData == "" || shimConfig.MacMachineIdentifierData == "" || shimConfig.MacAuxStoragePath == "" {
			return 0, nil, fmt.Errorf("invalid snapshot manifest: incomplete Mac platform")
		}
	} else if shimConfig.KernelPath == "" || shimConfig.InitrdPath == "" {
		return 0, nil, fmt.Errorf("invalid snapshot manifest: missing kernel/initrd in shim config")
	}
	instanceDir := filepath.Dir(socketPath)
	shimConfig.ControlSocket = socketPath
	shimConfig.VsockSocket = filepath.Join(instanceDir, "vz.vsock")
	shimConfig.LogPath = filepath.Join(instanceDir, "logs", "vz-shim.log")
	shimConfig.RestoreMachineStatePath = restorePath
	if shimConfig.MacAuxStoragePath != "" {
		shimConfig.StopReceiptPath = filepath.Join(instanceDir, shimconfig.StopReceiptFile)
	}

	return s.startShim(ctx, p, version, shimConfig, 90*time.Second)
}

func buildShimConfigFromVMConfig(config hypervisor.VMConfig, socketPath string) shimconfig.ShimConfig {
	instanceDir := filepath.Dir(socketPath)
	cfg := shimconfig.ShimConfig{
		VCPUs:                config.VCPUs,
		MemoryBytes:          config.MemoryBytes,
		SerialLogPath:        config.SerialLogPath,
		KernelPath:           config.KernelPath,
		InitrdPath:           config.InitrdPath,
		KernelArgs:           config.KernelArgs,
		EnableMemoryBalloon:  config.GuestMemory.EnableBalloon,
		RequireMemoryBalloon: config.GuestMemory.RequireBalloon,
		EnableRosetta:        config.EnableRosetta,
		ControlSocket:        socketPath,
		VsockSocket:          filepath.Join(instanceDir, "vz.vsock"),
		LogPath:              filepath.Join(instanceDir, "logs", "vz-shim.log"),
	}
	if config.MacOS != nil {
		cfg.MacHardwareModelData = base64.StdEncoding.EncodeToString(config.MacOS.HardwareModelData)
		cfg.MacMachineIdentifierData = base64.StdEncoding.EncodeToString(config.MacOS.MachineIdentifierData)
		cfg.MacAuxStoragePath = config.MacOS.AuxStoragePath
		cfg.StopReceiptPath = filepath.Join(instanceDir, shimconfig.StopReceiptFile)
	}
	for _, disk := range config.Disks {
		cfg.Disks = append(cfg.Disks, shimconfig.DiskConfig{
			Path:     disk.Path,
			Readonly: disk.Readonly,
			Parents:  disk.Parents,
		})
	}
	for _, n := range config.Networks {
		nc := shimconfig.NetworkConfig{MAC: n.MAC}
		if config.MacOS != nil && n.IP != "" {
			nc.IPv4Address = n.IP
			nc.IPv4Subnet = guestSubnet(n.IP, n.Netmask)
		}
		cfg.Networks = append(cfg.Networks, nc)
	}
	return cfg
}

func (s *Starter) startShim(ctx context.Context, p *paths.Paths, version string, shimConfig shimconfig.ShimConfig, timeout time.Duration) (int, hypervisor.Hypervisor, error) {
	log := logger.FromContext(ctx)

	configJSON, err := json.Marshal(shimConfig)
	if err != nil {
		return 0, nil, fmt.Errorf("marshal shim config: %w", err)
	}

	log.DebugContext(ctx, "spawning vz-shim", "config", string(configJSON))

	shimBinary, err := s.GetBinaryPath(p, version)
	if err != nil {
		return 0, nil, fmt.Errorf("get vz-shim binary: %w", err)
	}

	var shimStderr bytes.Buffer
	cmd := exec.Command(shimBinary, "-config", string(configJSON))
	cmd.Stdout = nil
	cmd.Stderr = &shimStderr
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}

	if err := cmd.Start(); err != nil {
		return 0, nil, fmt.Errorf("start vz-shim: %w", err)
	}

	pid := cmd.Process.Pid
	log.InfoContext(ctx, "vz-shim started",
		"pid", pid,
		"control_socket", shimConfig.ControlSocket,
		"restore_machine_state_path", shimConfig.RestoreMachineStatePath,
	)

	// Wait for shim in a goroutine so we can detect early exit
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	client, err := s.waitForShim(ctx, shimConfig.ControlSocket, timeout)
	if err != nil {
		// Read shim log file for diagnostics (before instance dir cleanup deletes it)
		shimLog := ""
		if logData, readErr := os.ReadFile(shimConfig.LogPath); readErr == nil && len(logData) > 0 {
			shimLog = string(logData)
		}

		// Check if shim already exited (crashed during startup)
		select {
		case waitErr := <-waitDone:
			stderr := shimStderr.String()
			details := ""
			if stderr != "" {
				details += fmt.Sprintf(" (stderr: %s)", stderr)
			}
			if shimLog != "" {
				details += fmt.Sprintf(" (shim log: %s)", shimLog)
			}
			return 0, nil, fmt.Errorf("vz-shim exited early: %v%s", waitErr, details)
		default:
			// Shim still running but socket not available
			cmd.Process.Kill()
			<-waitDone
		}
		if shimLog != "" {
			return 0, nil, fmt.Errorf("connect to vz-shim: %w (shim log: %s)", err, shimLog)
		}
		return 0, nil, fmt.Errorf("connect to vz-shim: %w", err)
	}

	return pid, client, nil
}

func (s *Starter) waitForShim(ctx context.Context, socketPath string, timeout time.Duration) (*Client, error) {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		client, err := NewClient(socketPath)
		if err == nil {
			return client, nil
		}

		time.Sleep(100 * time.Millisecond)
	}

	return nil, fmt.Errorf("timeout waiting for shim socket: %s", socketPath)
}

// guestSubnet returns the subnet of ip under a dotted netmask, such as 192.168.128.0/29.
func guestSubnet(ip, netmask string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ""
	}
	ones, _ := net.IPMask(net.ParseIP(netmask).To4()).Size()
	return netip.PrefixFrom(addr, ones).Masked().String()
}
