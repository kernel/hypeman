//go:build darwin && arm64

package instances

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/healthcheck"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/kernel/hypeman/lib/hypervisor/firecracker"
	"github.com/kernel/hypeman/lib/paths"
	snapshottest "github.com/kernel/hypeman/lib/snapshot/testsupport"
	"github.com/stretchr/testify/require"
)

func TestFirecrackerDarwin(t *testing.T) {
	bin := os.Getenv("HYPEMAN_TEST_FIRECRACKER_MACOS")
	if bin == "" {
		t.Skip("set HYPEMAN_TEST_FIRECRACKER_MACOS to a firecracker-macos binary")
	}
	firecracker.SetCustomBinaryPath(bin)
	t.Cleanup(func() { firecracker.SetCustomBinaryPath("") })
	mgr, dir := setupVZTestManager(t)
	ctx := context.Background()
	image := integrationTestImageRef(t, "docker.io/library/busybox:1.37.0")
	snapshottest.EnsureImageReady(t, ctx, paths.New(dir), mgr.imageManager, image)
	require.NoError(t, mgr.systemManager.EnsureSystemFiles(ctx))
	src, err := mgr.CreateInstance(ctx, CreateInstanceRequest{
		Name: "fc-src", Image: image, Hypervisor: hypervisor.TypeFirecracker,
		Size: 512 << 20, OverlaySize: 512 << 20, Vcpus: 2, NetworkEnabled: true,
		Cmd: []string{"sh", "-c", "mkdir -p /tmp/app; echo hello >/tmp/app/index.html; exec httpd -f -p 8080 -h /tmp"},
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
	t.Cleanup(func() { _ = deleteTestInstanceNow(ctx, mgr, child.Id) })
	require.NotEqual(t, src.IP, child.IP)
	out, status, err := vzExecCommand(ctx, child, "ip", "-4", "addr", "show", "eth0")
	require.NoError(t, err)
	require.Zero(t, status)
	require.Contains(t, out, child.IP+"/30")
	check(child)
	restored, err := mgr.RestoreInstance(ctx, src.Id)
	require.NoError(t, err)
	check(restored)
	check(child)
}
