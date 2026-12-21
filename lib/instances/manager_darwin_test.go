//go:build darwin

package instances

import (
	"bytes"
	"context"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kernel/hypeman/cmd/api/config"
	"github.com/kernel/hypeman/lib/devices"
	"github.com/kernel/hypeman/lib/guest"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/images"
	"github.com/kernel/hypeman/lib/network"
	"github.com/kernel/hypeman/lib/paths"
	"github.com/kernel/hypeman/lib/resources"
	"github.com/kernel/hypeman/lib/system"
	"github.com/kernel/hypeman/lib/volumes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupVZTestManager creates a test manager with a short temp directory path.
// macOS has a 104-byte limit on Unix socket paths, and t.TempDir() creates paths
// under /var/folders/... which are too long for the nested socket paths used by vz-shim.
func setupVZTestManager(t *testing.T) (*manager, string) {
	tmpDir, err := os.MkdirTemp("/tmp", "vz-")
	require.NoError(t, err)
	prepareIntegrationTestDataDir(t, tmpDir)
	t.Cleanup(func() { os.RemoveAll(tmpDir) })

	cfg := &config.Config{
		DataDir: tmpDir,
		Network: newParallelTestNetworkConfig(t),
	}

	p := paths.New(tmpDir)
	imageManager, err := images.NewManager(p, 1, nil)
	require.NoError(t, err)

	systemManager := system.NewManager(p)
	networkManager := network.NewManager(p, cfg, nil)
	deviceManager := devices.NewManager(p)
	volumeManager := volumes.NewManager(p, 0, nil)
	limits := ResourceLimits{
		MaxOverlaySize:       100 * 1024 * 1024 * 1024,
		MaxVcpusPerInstance:  0,
		MaxMemoryPerInstance: 0,
	}
	mgr := NewManager(p, imageManager, systemManager, networkManager, deviceManager, volumeManager, limits, "", SnapshotPolicy{}, nil, nil).(*manager)
	mgr.macOSGuestSubnet = nextVZTestGuestPool()

	resourceMgr := resources.NewManager(cfg, p)
	resourceMgr.SetInstanceLister(mgr)
	resourceMgr.SetImageLister(imageManager)
	resourceMgr.SetVolumeLister(volumeManager)
	err = resourceMgr.Initialize(context.Background())
	require.NoError(t, err)
	mgr.SetResourceValidator(resourceMgr)

	t.Cleanup(func() {
		cleanupOrphanedProcesses(t, mgr)
	})

	return mgr, tmpDir
}

var vzTestGuestPoolSeq atomic.Uint32

// nextVZTestGuestPool gives each test manager its own /26 from the upper half of the
// default pool, so parallel tests never ask vmnet for the same subnet, and they stay
// clear of a hypeman on the same host, which assigns from the bottom.
func nextVZTestGuestPool() netip.Prefix {
	offset := (vzTestGuestPoolSeq.Add(1) - 1) % 32 * 64
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 168, 136 + byte(offset/256), byte(offset % 256)}), 26)
}

// vzExecCommand runs a command in the guest via vsock exec.
func vzExecCommand(ctx context.Context, inst *Instance, command ...string) (string, int, error) {
	dialer, err := hypervisor.NewVsockDialer(inst.HypervisorType, inst.VsockSocket, inst.VsockCID)
	if err != nil {
		return "", -1, err
	}

	var stdout, stderr bytes.Buffer
	exit, err := guest.ExecIntoInstance(ctx, dialer, guest.ExecOptions{
		Command: command,
		Stdin:   nil,
		Stdout:  &stdout,
		Stderr:  &stderr,
		TTY:     false,
	})
	if err != nil {
		return stderr.String(), -1, err
	}

	output := stdout.String()
	if stderr.Len() > 0 {
		output += "\nSTDERR: " + stderr.String()
	}
	return output, exit.Code, nil
}

// TestVZBasicLifecycle tests the full vz instance lifecycle: create, exec, stop, start, delete.
func TestVZBasicLifecycle(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("vz tests require macOS")
	}

	mgr, tmpDir := setupVZTestManager(t)
	ctx := context.Background()
	p := paths.New(tmpDir)

	// Prepare image
	imageManager, err := images.NewManager(p, 1, nil)
	require.NoError(t, err)

	t.Log("Pulling alpine:latest image...")
	alpineImage, err := imageManager.CreateImage(ctx, images.CreateImageRequest{
		Name: integrationTestImageRef(t, "docker.io/library/alpine:latest"),
	})
	require.NoError(t, err)

	imageName := alpineImage.Name
	for i := 0; i < 60; i++ {
		img, err := imageManager.GetImage(ctx, imageName)
		if err == nil && img.Status == images.StatusReady {
			alpineImage = img
			break
		}
		if err == nil && img.Status == images.StatusFailed {
			t.Fatalf("Image build failed: %s", *img.Error)
		}
		time.Sleep(1 * time.Second)
	}
	require.Equal(t, images.StatusReady, alpineImage.Status, "Image should be ready")
	t.Log("Alpine image ready")

	// Ensure system files (kernel + initrd)
	systemManager := system.NewManager(p)
	err = systemManager.EnsureSystemFiles(ctx)
	require.NoError(t, err)
	t.Log("System files ready")

	// Create instance using vz hypervisor
	inst, err := mgr.CreateInstance(ctx, CreateInstanceRequest{
		Name:           "test-vz-lifecycle",
		Image:          integrationTestImageRef(t, "docker.io/library/alpine:latest"),
		Size:           2 * 1024 * 1024 * 1024,
		OverlaySize:    10 * 1024 * 1024 * 1024,
		Vcpus:          1,
		NetworkEnabled: false,
		Hypervisor:     hypervisor.TypeVZ,
		Cmd:            []string{"sleep", "infinity"},
		Env:            map[string]string{"TEST_VAR": "hello"},
	})
	if err != nil {
		dumpVZShimLogs(t, tmpDir)
		require.NoError(t, err)
	}
	require.NotNil(t, inst)
	assert.Contains(t, []State{StateInitializing, StateRunning}, inst.State)
	assert.Equal(t, hypervisor.TypeVZ, inst.HypervisorType)
	t.Logf("Instance created: %s (hypervisor: %s)", inst.Id, inst.HypervisorType)

	t.Cleanup(func() {
		t.Log("Cleaning up instance...")
		mgr.DeleteInstance(ctx, inst.Id)
	})

	// Wait for guest agent to be ready
	err = waitForExecAgent(ctx, mgr, inst.Id, 30*time.Second)
	require.NoError(t, err, "guest agent should be ready")
	t.Log("Guest agent ready")

	// Exec test: echo hello
	output, exitCode, err := vzExecCommand(ctx, inst, "echo", "hello")
	require.NoError(t, err, "exec should succeed")
	require.Equal(t, 0, exitCode)
	assert.Equal(t, "hello", strings.TrimSpace(output))
	t.Log("Exec test passed")

	// Graceful shutdown test
	t.Log("Stopping instance (graceful shutdown)...")
	inst, err = mgr.StopInstance(ctx, inst.Id, StopInstanceRequest{})
	require.NoError(t, err)
	assert.Equal(t, StateStopped, inst.State)
	t.Log("Instance stopped")

	// Verify hypervisor process is gone
	oldPID := inst.HypervisorPID
	if oldPID != nil {
		time.Sleep(500 * time.Millisecond)
		err := checkProcessGone(*oldPID)
		assert.NoError(t, err, "hypervisor process should be gone after stop")
	}

	// Restart test
	t.Log("Starting instance (restart after stop)...")
	inst, err = mgr.StartInstance(ctx, inst.Id, StartInstanceRequest{})
	require.NoError(t, err)
	assert.Contains(t, []State{StateInitializing, StateRunning}, inst.State)
	t.Logf("Instance restarted: %s (pid: %v)", inst.Id, inst.HypervisorPID)

	// Re-read instance to get updated vsock info
	inst, err = mgr.GetInstance(ctx, inst.Id)
	require.NoError(t, err)

	// Wait for exec to actually work after restart
	// (can't rely on waitForExecAgent - logs from first boot still contain the marker)
	t.Log("Waiting for exec to work after restart...")
	var execErr error
	for i := 0; i < 30; i++ {
		time.Sleep(1 * time.Second)
		// Re-read instance each time in case vsock info updates
		inst, err = mgr.GetInstance(ctx, inst.Id)
		if err != nil {
			continue
		}
		output, exitCode, execErr = vzExecCommand(ctx, inst, "echo", "after-restart")
		if execErr == nil && exitCode == 0 {
			break
		}
		t.Logf("Exec attempt %d: err=%v", i+1, execErr)
	}
	if execErr != nil {
		dumpVZShimLogs(t, tmpDir)
		// Dump ALL log files
		allLogs, _ := filepath.Glob(filepath.Join(tmpDir, "guests", "*", "logs", "*"))
		for _, logFile := range allLogs {
			content, err := os.ReadFile(logFile)
			if err == nil && len(content) > 0 {
				if len(content) > 4000 {
					content = content[len(content)-4000:]
				}
				t.Logf("log file (%s):\n%s", logFile, string(content))
			} else if err == nil {
				t.Logf("log file (%s): EMPTY", logFile)
			}
		}
		// Check if vz-shim is still running
		if inst.HypervisorPID != nil {
			err := checkProcessGone(*inst.HypervisorPID)
			if err != nil {
				t.Logf("vz-shim process %d is still running", *inst.HypervisorPID)
			} else {
				t.Logf("vz-shim process %d is GONE (crashed?)", *inst.HypervisorPID)
			}
		}
	}
	require.NoError(t, execErr, "exec should succeed after restart")
	require.Equal(t, 0, exitCode)
	assert.Equal(t, "after-restart", strings.TrimSpace(output))
	t.Log("Exec after restart passed")

	// Stop again before delete
	t.Log("Stopping instance before delete...")
	inst, err = mgr.StopInstance(ctx, inst.Id, StopInstanceRequest{})
	require.NoError(t, err)
	assert.Equal(t, StateStopped, inst.State)

	// Delete test
	t.Log("Deleting instance...")
	err = mgr.DeleteInstance(ctx, inst.Id)
	require.NoError(t, err)

	assert.NoDirExists(t, p.InstanceDir(inst.Id))
	_, err = mgr.GetInstance(ctx, inst.Id)
	assert.ErrorIs(t, err, ErrNotFound)
	t.Log("Instance deleted and cleaned up")
}

// TestVZExecAndShutdown focuses on exec behavior and graceful shutdown.
func TestVZExecAndShutdown(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("vz tests require macOS")
	}

	mgr, tmpDir := setupVZTestManager(t)
	ctx := context.Background()
	p := paths.New(tmpDir)

	// Prepare image
	imageManager, err := images.NewManager(p, 1, nil)
	require.NoError(t, err)

	t.Log("Pulling alpine:latest image...")
	alpineImage, err := imageManager.CreateImage(ctx, images.CreateImageRequest{
		Name: integrationTestImageRef(t, "docker.io/library/alpine:latest"),
	})
	require.NoError(t, err)

	imageName := alpineImage.Name
	for i := 0; i < 60; i++ {
		img, err := imageManager.GetImage(ctx, imageName)
		if err == nil && img.Status == images.StatusReady {
			alpineImage = img
			break
		}
		if err == nil && img.Status == images.StatusFailed {
			t.Fatalf("Image build failed: %s", *img.Error)
		}
		time.Sleep(1 * time.Second)
	}
	require.Equal(t, images.StatusReady, alpineImage.Status, "Image should be ready")

	systemManager := system.NewManager(p)
	err = systemManager.EnsureSystemFiles(ctx)
	require.NoError(t, err)

	inst, err := mgr.CreateInstance(ctx, CreateInstanceRequest{
		Name:           "test-vz-exec",
		Image:          integrationTestImageRef(t, "docker.io/library/alpine:latest"),
		Size:           2 * 1024 * 1024 * 1024,
		OverlaySize:    10 * 1024 * 1024 * 1024,
		Vcpus:          1,
		NetworkEnabled: false,
		Hypervisor:     hypervisor.TypeVZ,
		Cmd:            []string{"sleep", "infinity"},
	})
	if err != nil {
		dumpVZShimLogs(t, tmpDir)
		require.NoError(t, err)
	}
	assert.Contains(t, []State{StateInitializing, StateRunning}, inst.State)
	t.Logf("Instance created: %s", inst.Id)

	t.Cleanup(func() {
		mgr.DeleteInstance(ctx, inst.Id)
	})

	err = waitForExecAgent(ctx, mgr, inst.Id, 30*time.Second)
	require.NoError(t, err, "guest agent should be ready")

	// Test: echo hello
	output, exitCode, err := vzExecCommand(ctx, inst, "echo", "hello")
	require.NoError(t, err)
	require.Equal(t, 0, exitCode)
	assert.Equal(t, "hello", strings.TrimSpace(output))
	t.Log("echo test passed")

	// Test: nonexistent command should error, not hang
	dialer, err := hypervisor.NewVsockDialer(inst.HypervisorType, inst.VsockSocket, inst.VsockCID)
	require.NoError(t, err)

	start := time.Now()
	var stdout, stderr strings.Builder
	_, err = guest.ExecIntoInstance(ctx, dialer, guest.ExecOptions{
		Command: []string{"nonexistent_command_xyz"},
		Stdout:  &stdout,
		Stderr:  &stderr,
		TTY:     false,
	})
	elapsed := time.Since(start)
	require.Error(t, err, "exec should fail for nonexistent command")
	require.Less(t, elapsed, 5*time.Second, "exec should not hang")
	t.Logf("Nonexistent command failed correctly in %v", elapsed)

	// Graceful shutdown
	t.Log("Stopping instance...")
	inst, err = mgr.StopInstance(ctx, inst.Id, StopInstanceRequest{})
	require.NoError(t, err)
	assert.Equal(t, StateStopped, inst.State)
	t.Log("Instance stopped gracefully")

	// Delete
	err = mgr.DeleteInstance(ctx, inst.Id)
	require.NoError(t, err)
	_, err = mgr.GetInstance(ctx, inst.Id)
	assert.ErrorIs(t, err, ErrNotFound)
	t.Log("Instance deleted")
}

// TestVZStandbyAndRestore tests the full standby/restore cycle for the vz hypervisor.
func TestVZStandbyAndRestore(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("vz tests require macOS")
	}
	if runtime.GOARCH != "arm64" {
		t.Skip("vz standby/restore requires Apple Silicon (arm64)")
	}
	if !isMacOS14OrLater(t) {
		t.Skip("vz standby/restore requires macOS 14+")
	}
	ensureMkfsExt4Available(t)

	mgr, tmpDir := setupVZTestManager(t)
	ctx := context.Background()
	p := paths.New(tmpDir)

	// Prepare image
	imageManager, err := images.NewManager(p, 1, nil)
	require.NoError(t, err)

	t.Log("Pulling alpine:latest image...")
	alpineImage, err := imageManager.CreateImage(ctx, images.CreateImageRequest{
		Name: integrationTestImageRef(t, "docker.io/library/alpine:latest"),
	})
	require.NoError(t, err)

	alpineRef, err := images.ParseNormalizedRef(alpineImage.Name)
	require.NoError(t, err)
	waitName := alpineImage.Name
	if alpineImage.Digest != "" {
		waitName = alpineRef.Repository() + "@" + alpineImage.Digest
	}

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	err = imageManager.WaitForReady(waitCtx, waitName)
	require.NoError(t, err, "Image should become ready")

	alpineImage, err = imageManager.GetImage(ctx, waitName)
	require.NoError(t, err)
	require.Equal(t, images.StatusReady, alpineImage.Status, "Image should be ready")
	t.Log("Alpine image ready")

	// Ensure system files (kernel + initrd)
	systemManager := system.NewManager(p)
	err = systemManager.EnsureSystemFiles(ctx)
	require.NoError(t, err)
	t.Log("System files ready")

	// Create instance using vz hypervisor
	inst, err := mgr.CreateInstance(ctx, CreateInstanceRequest{
		Name:           "test-vz-standby",
		Image:          integrationTestImageRef(t, "docker.io/library/alpine:latest"),
		Size:           2 * 1024 * 1024 * 1024,
		OverlaySize:    10 * 1024 * 1024 * 1024,
		Vcpus:          1,
		NetworkEnabled: false,
		Hypervisor:     hypervisor.TypeVZ,
		Cmd:            []string{"sleep", "infinity"},
	})
	if err != nil {
		dumpVZShimLogs(t, tmpDir)
		require.NoError(t, err)
	}
	require.NotNil(t, inst)
	assert.Contains(t, []State{StateInitializing, StateRunning}, inst.State)
	assert.Equal(t, hypervisor.TypeVZ, inst.HypervisorType)
	t.Logf("Instance created: %s (hypervisor: %s)", inst.Id, inst.HypervisorType)

	instanceID := inst.Id
	deleted := false
	t.Cleanup(func() {
		if !deleted {
			_ = mgr.DeleteInstance(ctx, instanceID)
		}
	})

	// Wait for guest agent to be ready
	err = waitForExecAgent(ctx, mgr, inst.Id, 30*time.Second)
	require.NoError(t, err, "guest agent should be ready")
	inst, err = waitForInstanceState(ctx, mgr, inst.Id, StateRunning, 30*time.Second)
	require.NoError(t, err, "instance should be running before standby")
	t.Log("Guest agent ready")

	// Exec before standby
	output, exitCode, err := vzExecCommand(ctx, inst, "echo", "before-standby")
	require.NoError(t, err, "exec should succeed before standby")
	require.Equal(t, 0, exitCode)
	assert.Equal(t, "before-standby", strings.TrimSpace(output))

	// Capture current shim PID so we can ensure it is gone after standby.
	var runningPID int
	if inst.HypervisorPID != nil {
		runningPID = *inst.HypervisorPID
	}

	// Standby instance
	t.Log("Putting instance in standby...")
	inst, err = mgr.StandbyInstance(ctx, inst.Id, StandbyInstanceRequest{})
	require.NoError(t, err)
	assert.Equal(t, StateStandby, inst.State)
	assert.True(t, inst.HasSnapshot)
	t.Log("Instance in standby")

	// Verify snapshot files
	snapshotDir := p.InstanceSnapshotLatest(inst.Id)
	assert.DirExists(t, snapshotDir)
	assert.FileExists(t, filepath.Join(snapshotDir, "config.json"), "vz snapshot config should exist")
	assert.FileExists(t, filepath.Join(snapshotDir, "machine-state.vzm"), "vz machine state file should exist")

	// Verify old shim process is gone
	if runningPID > 0 {
		time.Sleep(500 * time.Millisecond)
		assert.NoError(t, checkProcessGone(runningPID), "vz-shim process should be gone after standby")
	}

	// Restore from standby
	t.Log("Restoring instance...")
	inst, err = mgr.RestoreInstance(ctx, inst.Id)
	if err != nil {
		dumpVZShimLogs(t, tmpDir)
		require.NoError(t, err)
	}
	assert.Contains(t, []State{StateInitializing, StateRunning}, inst.State)
	assert.False(t, inst.HasSnapshot)
	t.Log("Instance restored and running")

	// Re-read instance and verify exec works after restore.
	inst, err = mgr.GetInstance(ctx, instanceID)
	require.NoError(t, err)

	t.Log("Waiting for exec to work after restore...")
	var execErr error
	for i := 0; i < 30; i++ {
		time.Sleep(1 * time.Second)
		inst, err = mgr.GetInstance(ctx, instanceID)
		if err != nil {
			continue
		}
		output, exitCode, execErr = vzExecCommand(ctx, inst, "echo", "after-restore")
		if execErr == nil && exitCode == 0 {
			break
		}
		t.Logf("Exec attempt %d after restore: err=%v", i+1, execErr)
	}
	if execErr != nil {
		dumpVZShimLogs(t, tmpDir)
	}
	require.NoError(t, execErr, "exec should succeed after restore")
	require.Equal(t, 0, exitCode)
	assert.Equal(t, "after-restore", strings.TrimSpace(output))
	t.Log("Exec after restore passed")

	// Cleanup
	t.Log("Deleting instance...")
	err = mgr.DeleteInstance(ctx, instanceID)
	require.NoError(t, err)
	deleted = true
	assert.NoDirExists(t, p.InstanceDir(instanceID))
}

// TestVZForkFromRunningNetwork mirrors the running-source fork flow validated for
// cloud-hypervisor, but on macOS VZ.
func TestVZForkFromRunningNetwork(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("vz tests require macOS")
	}
	if runtime.GOARCH != "arm64" {
		t.Skip("vz running fork requires Apple Silicon (arm64)")
	}
	if !isMacOS14OrLater(t) {
		t.Skip("vz running fork requires macOS 14+")
	}
	ensureMkfsExt4Available(t)

	mgr, tmpDir := setupVZTestManager(t)
	ctx := context.Background()
	p := paths.New(tmpDir)

	imageManager, err := images.NewManager(p, 1, nil)
	require.NoError(t, err)

	t.Log("Pulling alpine:latest image...")
	alpineImage, err := imageManager.CreateImage(ctx, images.CreateImageRequest{
		Name: integrationTestImageRef(t, "docker.io/library/alpine:latest"),
	})
	require.NoError(t, err)

	alpineRef, err := images.ParseNormalizedRef(alpineImage.Name)
	require.NoError(t, err)
	waitName := alpineImage.Name
	if alpineImage.Digest != "" {
		waitName = alpineRef.Repository() + "@" + alpineImage.Digest
	}

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	err = imageManager.WaitForReady(waitCtx, waitName)
	require.NoError(t, err, "Image should become ready")

	alpineImage, err = imageManager.GetImage(ctx, waitName)
	require.NoError(t, err)
	require.Equal(t, images.StatusReady, alpineImage.Status, "Image should be ready")
	t.Log("Alpine image ready")

	systemManager := system.NewManager(p)
	err = systemManager.EnsureSystemFiles(ctx)
	require.NoError(t, err)
	t.Log("System files ready")

	source, err := mgr.CreateInstance(ctx, CreateInstanceRequest{
		Name:           "test-vz-fork-src",
		Image:          integrationTestImageRef(t, "docker.io/library/alpine:latest"),
		Size:           2 * 1024 * 1024 * 1024,
		OverlaySize:    10 * 1024 * 1024 * 1024,
		Vcpus:          1,
		NetworkEnabled: true,
		Hypervisor:     hypervisor.TypeVZ,
		Cmd:            []string{"sleep", "infinity"},
	})
	if err != nil {
		dumpVZShimLogs(t, tmpDir)
		require.NoError(t, err)
	}
	require.Contains(t, []State{StateInitializing, StateRunning}, source.State)
	require.NotEmpty(t, source.IP)
	require.NotEmpty(t, source.MAC)

	sourceID := source.Id
	t.Cleanup(func() { _ = deleteTestInstanceNow(context.Background(), mgr, sourceID) })

	err = waitForExecAgent(ctx, mgr, sourceID, 30*time.Second)
	require.NoError(t, err, "source guest agent should be ready")
	source, err = waitForInstanceState(ctx, mgr, sourceID, StateRunning, 30*time.Second)
	require.NoError(t, err)

	output, exitCode, err := vzExecCommand(ctx, source, "echo", "source-before-fork")
	require.NoError(t, err)
	require.Equal(t, 0, exitCode)
	assert.Equal(t, "source-before-fork", strings.TrimSpace(output))
	requireVZGatewayReachable(t, ctx, source)
	requireVZDNS(t, ctx, source, "source before fork")

	// Running fork requires explicit opt-in.
	_, err = mgr.ForkInstance(ctx, sourceID, ForkInstanceRequest{Name: "test-vz-fork-no-flag"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidState)

	forked, err := mgr.ForkInstance(ctx, sourceID, ForkInstanceRequest{
		Name:        "test-vz-fork-copy",
		FromRunning: true,
		TargetState: StateRunning,
	})
	if err != nil {
		dumpVZShimLogs(t, tmpDir)
		require.NoError(t, err)
	}
	require.Contains(t, []State{StateInitializing, StateRunning}, forked.State)
	require.NotEqual(t, sourceID, forked.Id)
	forkID := forked.Id
	t.Cleanup(func() { _ = deleteTestInstanceNow(context.Background(), mgr, forkID) })
	forked, err = waitForInstanceState(ctx, mgr, forkID, StateRunning, 30*time.Second)
	require.NoError(t, err)

	sourceAfterFork, err := mgr.GetInstance(ctx, sourceID)
	require.NoError(t, err)
	if sourceAfterFork.State != StateRunning {
		sourceAfterFork, err = waitForInstanceState(ctx, mgr, sourceID, StateRunning, 30*time.Second)
		require.NoError(t, err)
	}
	require.Equal(t, StateRunning, sourceAfterFork.State)
	require.NotEmpty(t, sourceAfterFork.IP)
	require.NotEmpty(t, sourceAfterFork.MAC)
	require.False(t, sourceAfterFork.HasSnapshot)

	forked, err = mgr.GetInstance(ctx, forkID)
	require.NoError(t, err)
	if forked.State != StateRunning {
		forked, err = waitForInstanceState(ctx, mgr, forkID, StateRunning, 30*time.Second)
		require.NoError(t, err)
	}
	require.Equal(t, StateRunning, forked.State)
	require.NotEmpty(t, forked.IP)
	require.NotEmpty(t, forked.MAC)
	require.False(t, forked.HasSnapshot)

	// A vz machine state restores only with its saved NIC MAC, so the fork keeps the
	// source MAC and gets its own address on its own vmnet network.
	assert.NotEqual(t, sourceAfterFork.IP, forked.IP)
	assert.Equal(t, sourceAfterFork.MAC, forked.MAC)

	err = waitForExecAgent(ctx, mgr, sourceID, 30*time.Second)
	require.NoError(t, err, "source guest agent should recover after restore")
	err = waitForExecAgent(ctx, mgr, forkID, 30*time.Second)
	require.NoError(t, err, "fork guest agent should be ready")

	output, exitCode, err = vzExecCommand(ctx, sourceAfterFork, "echo", "source-after-fork")
	require.NoError(t, err)
	require.Equal(t, 0, exitCode)
	assert.Equal(t, "source-after-fork", strings.TrimSpace(output))

	output, exitCode, err = vzExecCommand(ctx, forked, "echo", "fork-after-restore")
	require.NoError(t, err)
	require.Equal(t, 0, exitCode)
	assert.Equal(t, "fork-after-restore", strings.TrimSpace(output))

	requireVZGatewayReachable(t, ctx, sourceAfterFork)
	requireVZGatewayReachable(t, ctx, forked)
	requireVZDNS(t, ctx, forked, "fork before source delete")
	require.NoError(t, deleteTestInstanceNow(ctx, mgr, sourceID))
	requireVZDNS(t, ctx, forked, "fork after source delete")
}

// requireVZDNS checks that the guest's resolver is its own gateway and resolves a
// name through it. On failure it records what else the guest and host can reach, and
// whether the lookup starts working within 20 seconds, before failing.
func requireVZDNS(t *testing.T, ctx context.Context, inst *Instance, stage string) {
	t.Helper()
	const check = `gw=$(ip route | awk '/^default/ {print $3}'); awk -v gw="$gw" '$1 == "nameserver" && $2 == gw {found=1} END {exit !found}' /etc/resolv.conf && nslookup example.com`
	output, exitCode, err := vzExecCommand(ctx, inst, "sh", "-c", check)
	require.NoError(t, err)
	if exitCode == 0 {
		return
	}
	diag, _, _ := vzExecCommand(ctx, inst, "sh", "-c", `gw=$(ip route | awk '/^default/ {print $3}')
echo "== resolv.conf"; cat /etc/resolv.conf
echo "== addr/route"; ip -4 addr show dev eth0; ip route
echo "== neigh"; ip neigh
echo "== lookup via gateway $gw"; nslookup example.com "$gw" 2>&1 | tail -3
echo "== lookup via 8.8.8.8"; nslookup example.com 8.8.8.8 2>&1 | tail -3
echo "== ping 1.1.1.1"; ping -c 1 -W 2 1.1.1.1 2>&1 | tail -2`)
	start := time.Now()
	recovered := "no"
	for time.Since(start) < 20*time.Second {
		time.Sleep(2 * time.Second)
		if _, code, err := vzExecCommand(ctx, inst, "sh", "-c", check); err == nil && code == 0 {
			recovered = time.Since(start).Round(time.Second).String()
			break
		}
	}
	host, _ := exec.Command("sh", "-c", `echo "== udp :53 listeners"; netstat -an -p udp | grep '\.53 '
echo "== guest bridges"; ifconfig | grep -B4 'inet 192\.168\.1[3-4][0-9]\.' | grep -E '^[a-z]|inet '
echo "== application firewall"; /usr/libexec/ApplicationFirewall/socketfilterfw --getglobalstate --getstealthmode 2>&1`).CombinedOutput()
	t.Fatalf("%s (%s %s): DNS through its gateway failed: %s\nrecovered after retrying: %s\nguest:\n%s\nhost:\n%s", stage, inst.Name, inst.IP, output, recovered, diag, host)
}

func requireVZGatewayReachable(t *testing.T, ctx context.Context, inst *Instance) {
	t.Helper()
	// The host may drop ICMP (firewall stealth mode), so the check is that the guest
	// resolves its gateway's link-layer address, which fails when vmnet drops its frames.
	// A restored guest's link can take a moment to come up, so the check retries.
	var output string
	var exitCode int
	var err error
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(time.Second) {
		output, exitCode, err = vzExecCommand(ctx, inst, "sh", "-c", "gw=$(ip route | awk '/^default/ {print $3}'); ip -4 addr show dev eth0; echo carrier=$(cat /sys/class/net/eth0/carrier); ping -c 1 -W 2 \"$gw\" >/dev/null 2>&1; ip neigh show \"$gw\" | grep lladdr")
		if err == nil && exitCode == 0 || time.Now().After(deadline) {
			break
		}
	}
	require.NoError(t, err)
	if exitCode != 0 {
		dumpVZShimLogs(t, filepath.Dir(filepath.Dir(inst.DataDir)))
	}
	require.Equal(t, 0, exitCode, "%s should resolve its gateway: %s", inst.Name, output)
	assert.Contains(t, output, inst.IP+"/")
}

// dumpVZShimLogs logs any vz-shim log files found under tmpDir for debugging CI failures.
func dumpVZShimLogs(t *testing.T, tmpDir string) {
	t.Helper()
	logFiles, _ := filepath.Glob(filepath.Join(tmpDir, "guests", "*", "logs", "vz-shim.log"))
	for _, logFile := range logFiles {
		content, err := os.ReadFile(logFile)
		if err == nil && len(content) > 0 {
			t.Logf("vz-shim log (%s):\n%s", logFile, string(content))
		}
	}
}

// checkProcessGone verifies a process no longer exists.
func checkProcessGone(pid int) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	err = proc.Signal(syscall.Signal(0))
	if err != nil {
		return nil // Process doesn't exist
	}
	return fmt.Errorf("process %d still running", pid)
}

func isMacOS14OrLater(t *testing.T) bool {
	t.Helper()
	out, err := exec.Command("sw_vers", "-productVersion").Output()
	if err != nil {
		t.Logf("failed to check macOS version: %v", err)
		return false
	}

	version := strings.TrimSpace(string(out))
	parts := strings.Split(version, ".")
	if len(parts) == 0 {
		return false
	}

	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return false
	}
	return major >= 14
}

func ensureMkfsExt4Available(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("mkfs.ext4"); err == nil {
		return
	}

	candidates := []string{
		"/opt/homebrew/opt/e2fsprogs/sbin",
		"/usr/local/opt/e2fsprogs/sbin",
	}
	for _, dir := range candidates {
		if _, err := os.Stat(filepath.Join(dir, "mkfs.ext4")); err == nil {
			pathWithTool := dir + ":" + os.Getenv("PATH")
			require.NoError(t, os.Setenv("PATH", pathWithTool))
			if _, err := exec.LookPath("mkfs.ext4"); err == nil {
				return
			}
		}
	}

	t.Fatalf("mkfs.ext4 not found; install e2fsprogs and ensure it is on PATH")
}

func TestVZSnapshotFeature(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("vz tests require macOS")
	}
	if runtime.GOARCH != "arm64" {
		t.Skip("vz tests require Apple Silicon (arm64)")
	}
	if !isMacOS14OrLater(t) {
		t.Skip("vz snapshot test requires macOS 14+")
	}
	ensureMkfsExt4Available(t)

	mgr, tmpDir := setupVZTestManager(t)
	runStandbySnapshotScenario(t, mgr, tmpDir, snapshotScenarioConfig{
		hypervisor: hypervisor.TypeVZ,
		sourceName: "vz-snapshot-src",
		snapshot:   "vz-snapshot-1",
		forkName:   "vz-snapshot-fork",
		onError: func() {
			dumpVZShimLogs(t, tmpDir)
		},
	})
}
