//go:build darwin && arm64

package instances

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/healthcheck"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/paths"
	snapshottest "github.com/kernel/hypeman/lib/snapshot/testsupport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFirecrackerSocketOwnerDarwin(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "fc owner-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, hypervisor.SocketNameForType(hypervisor.TypeFirecracker))
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: socket})
	require.NoError(t, err)
	listener.SetUnlinkOnClose(false)
	t.Cleanup(func() { listener.Close() })

	pid, err := resolveLiveHypervisorPID(HypervisorProcessIdentity{}, socket)
	require.NoError(t, err)
	require.Equal(t, os.Getpid(), pid)

	// A recycled PID is live but belongs to an unrelated process.
	recycled := os.Getppid()
	stored := HypervisorProcessIdentity{HypervisorPID: &recycled}
	pid, err = resolveLiveHypervisorPID(stored, socket)
	require.NoError(t, err)
	require.Equal(t, os.Getpid(), pid)
	require.NoError(t, listener.Close())
	pid, err = resolveLiveHypervisorPID(stored, socket)
	require.NoError(t, err)
	require.Zero(t, pid)
}

func TestFirecrackerDarwin(t *testing.T) {
	if testing.Short() {
		t.Skip("boots a Firecracker VM")
	}
	mgr, dir := setupVZTestManager(t)
	ctx := context.Background()
	image := integrationTestImageRef(t, "docker.io/library/busybox:1.37.0")
	snapshottest.EnsureImageReady(t, ctx, paths.New(dir), mgr.imageManager, image)
	require.NoError(t, mgr.systemManager.EnsureSystemFiles(ctx))
	src, err := mgr.CreateInstance(ctx, CreateInstanceRequest{
		Name: "fc-src", Image: image, Hypervisor: hypervisor.TypeFirecracker,
		Size: 512 << 20, OverlaySize: 512 << 20, Vcpus: 2, NetworkEnabled: true,
		NetworkBandwidthDownload: 1_000_000,
		Cmd:                      []string{"sh", "-c", "mkdir -p /tmp/app; echo hello >/tmp/app/index.html; exec httpd -f -p 8080 -h /tmp"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = deleteTestInstanceNow(ctx, mgr, src.Id) })
	_, err = waitForInstanceState(ctx, mgr, src.Id, StateRunning, 10*time.Second)
	require.NoError(t, err)
	check := func(inst *Instance) {
		t.Helper()
		runner := healthcheck.DefaultProbeRunner{}
		target := toHealthCheckInstance(inst)
		require.NotNil(t, target.DialTCP)
		for _, policy := range []healthcheck.Policy{
			{Type: healthcheck.TypeTCP, TCP: &healthcheck.TCPCheck{Port: 8080}},
			{Type: healthcheck.TypeHTTP, HTTP: &healthcheck.HTTPCheck{Port: 8080, Scheme: "http", Path: "/app", ExpectedStatus: 200}},
		} {
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			result := runner.Check(probeCtx, target, &policy)
			cancel()
			require.True(t, result.Success, result.Error)
		}
	}
	check(src)
	_, err = mgr.StandbyInstance(ctx, src.Id, StandbyInstanceRequest{})
	require.NoError(t, err)
	snap, err := mgr.CreateSnapshot(ctx, src.Id, CreateSnapshotRequest{Kind: SnapshotKindStandby, Name: "fc-snap"})
	require.NoError(t, err)
	child, err := mgr.ForkSnapshot(ctx, snap.Id, ForkSnapshotRequest{Name: "fc-copy", TargetState: StateRunning})
	require.NoError(t, err)
	childDeleted := false
	t.Cleanup(func() {
		if !childDeleted {
			_ = deleteTestInstanceNow(ctx, mgr, child.Id)
		}
	})
	require.NotEqual(t, src.IP, child.IP)
	out, status, err := vzExecCommand(ctx, child, "ip", "-4", "addr", "show", "eth0")
	require.NoError(t, err)
	require.Zero(t, status)
	require.Contains(t, out, child.IP+"/30")
	check(child)
	download := int64(10_000_000)
	_, err = mgr.UpdateInstance(ctx, src.Id, UpdateInstanceRequest{NetworkBandwidthDownload: &download})
	require.NoError(t, err)
	restored, err := mgr.RestoreInstance(ctx, src.Id)
	require.NoError(t, err)
	assert.Equal(t, download, firecrackerRxLimit(t, restored.SocketPath))
	check(restored)
	check(child)

	require.NoError(t, syscall.Kill(*restored.HypervisorPID, syscall.SIGKILL))
	_, err = waitForInstanceState(ctx, mgr, src.Id, StateStopped, 10*time.Second)
	require.NoError(t, err)
	_, err = mgr.StartInstance(ctx, src.Id, StartInstanceRequest{})
	require.NoError(t, err)
	restored, err = waitForInstanceState(ctx, mgr, src.Id, StateRunning, 10*time.Second)
	require.NoError(t, err)
	check(restored)

	// Simulate losing the recorded PID between VMM launch and metadata save.
	forgetPID := func(inst *Instance) int {
		t.Helper()
		meta, err := mgr.loadMetadata(inst.Id)
		require.NoError(t, err)
		require.NotNil(t, meta.HypervisorPID)
		pid := *meta.HypervisorPID
		meta.HypervisorProcessIdentity.Clear()
		require.NoError(t, mgr.saveMetadata(meta))
		return pid
	}
	pid := forgetPID(restored)
	_, err = mgr.StopInstance(ctx, restored.Id, StopInstanceRequest{})
	require.NoError(t, err)
	assert.False(t, ProcessExists(pid), "stop left Firecracker running")
	pid = forgetPID(child)
	require.NoError(t, deleteTestInstanceNow(ctx, mgr, child.Id))
	childDeleted = true
	assert.False(t, ProcessExists(pid), "delete left Firecracker running")
}
