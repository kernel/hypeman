//go:build linux

package instances

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/autostandby"
	"github.com/kernel/hypeman/lib/guest"
	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const autoStandbyE2EManualEnv = "HYPEMAN_RUN_AUTO_STANDBY_E2E"

func requireAutoStandbyE2EManualRun(t *testing.T) {
	t.Helper()
	if os.Getenv(autoStandbyE2EManualEnv) != "1" {
		t.Skipf("set %s=1 to run auto-standby end-to-end integration tests", autoStandbyE2EManualEnv)
	}
}

type integrationAutoStandbyStore struct {
	manager *manager
}

func (s integrationAutoStandbyStore) ListInstances(ctx context.Context) ([]autostandby.Instance, error) {
	insts, err := s.manager.ListInstances(ctx, nil)
	if err != nil {
		return nil, err
	}

	out := make([]autostandby.Instance, 0, len(insts))
	for _, inst := range insts {
		out = append(out, autostandby.Instance{
			ID:             inst.Id,
			Name:           inst.Name,
			State:          string(inst.State),
			NetworkEnabled: inst.NetworkEnabled,
			IP:             inst.IP,
			HasVGPU:        inst.GPUProfile != "" || inst.GPUMdevUUID != "",
			AutoStandby:    inst.AutoStandby,
		})
	}
	return out, nil
}

func (s integrationAutoStandbyStore) StandbyInstance(ctx context.Context, id string) error {
	_, err := s.manager.StandbyInstance(ctx, id, StandbyInstanceRequest{})
	return err
}

func (s integrationAutoStandbyStore) SetRuntime(ctx context.Context, id string, runtime *autostandby.Runtime) error {
	return s.manager.SetAutoStandbyRuntime(ctx, id, runtime)
}

func (s integrationAutoStandbyStore) SubscribeInstanceEvents() (<-chan autostandby.InstanceEvent, func(), error) {
	src, unsub := s.manager.SubscribeLifecycleEvents(LifecycleEventConsumerAutoStandby)
	dst := make(chan autostandby.InstanceEvent, 16)
	go func() {
		defer close(dst)
		for event := range src {
			var inst *autostandby.Instance
			if event.Instance != nil {
				inst = &autostandby.Instance{
					ID:             event.Instance.Id,
					Name:           event.Instance.Name,
					State:          string(event.Instance.State),
					NetworkEnabled: event.Instance.NetworkEnabled,
					IP:             event.Instance.IP,
					HasVGPU:        event.Instance.GPUProfile != "" || event.Instance.GPUMdevUUID != "",
					AutoStandby:    event.Instance.AutoStandby,
				}
			}
			dst <- autostandby.InstanceEvent{
				Action:     autostandby.InstanceEventAction(event.Action),
				InstanceID: event.InstanceID,
				Instance:   inst,
			}
		}
	}()
	return dst, unsub, nil
}

type integrationGuestHold struct {
	manager *manager
}

func (g integrationGuestHold) GuestHoldsStandby(ctx context.Context, id string) (bool, error) {
	dialer, err := g.manager.GetVsockDialer(ctx, id)
	if err != nil {
		return false, err
	}
	return guest.GetStandbyHold(ctx, dialer)
}

func setupAutoStandbyE2EInstanceFor(t *testing.T, ctx context.Context, name string, hvType hypervisor.Type) (*manager, *autostandby.ConntrackSource, *Instance) {
	t.Helper()

	mgr, _ := setupCompressionTestManagerForHypervisor(t, hvType)
	require.NoError(t, mgr.networkManager.Initialize(ctx, nil))
	require.NoError(t, mgr.systemManager.EnsureSystemFiles(ctx))
	createNginxImageAndWait(t, ctx, mgr.paths, mgr.imageManager)

	connSource := autostandby.NewConntrackSource()
	if _, err := connSource.ListConnections(ctx); err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
			t.Skipf("conntrack access unavailable for auto-standby e2e test; rerun as root or with CAP_NET_ADMIN: %v", err)
		}
		require.NoError(t, err)
	}

	var hotplugSize int64
	if hvType == hypervisor.TypeCloudHypervisor {
		hotplugSize = 512 * 1024 * 1024 // firecracker does not support memory hotplug
	}
	inst, err := mgr.CreateInstance(ctx, CreateInstanceRequest{
		Name:           name,
		Image:          integrationTestImageRef(t, "docker.io/library/nginx:alpine"),
		Size:           1024 * 1024 * 1024,
		HotplugSize:    hotplugSize,
		OverlaySize:    10 * 1024 * 1024 * 1024,
		Vcpus:          1,
		NetworkEnabled: true,
		Hypervisor:     hvType,
		AutoStandby: &autostandby.Policy{
			Enabled:     true,
			IdleTimeout: "3s",
		},
	})
	require.NoError(t, err)
	instanceID := inst.Id

	t.Cleanup(func() {
		logInstanceArtifactsOnFailure(t, mgr, instanceID)
		_ = deleteTestInstanceNow(context.Background(), mgr, instanceID)
	})

	inst, err = waitForInstanceState(ctx, mgr, instanceID, StateRunning, 30*time.Second)
	require.NoError(t, err)
	if hvType == hypervisor.TypeCloudHypervisor {
		// The cloud-hypervisor API client; firecracker readiness is covered by the exec agent.
		require.NoError(t, waitForVMReady(ctx, inst.SocketPath, 10*time.Second))
	}
	require.NoError(t, waitForExecAgent(ctx, mgr, inst.Id, 30*time.Second))
	require.NoError(t, waitForLogMessage(ctx, mgr, inst.Id, "start worker processes", 45*time.Second))

	return mgr, connSource, inst
}

func startAutoStandbyE2EController(t *testing.T, ctx context.Context, mgr *manager, connSource *autostandby.ConntrackSource) *autostandby.Controller {
	t.Helper()

	controllerCtx, controllerCancel := context.WithCancel(ctx)
	controllerDone := make(chan error, 1)
	controller := autostandby.NewController(
		integrationAutoStandbyStore{manager: mgr},
		connSource,
		autostandby.ControllerOptions{
			Log:            slog.Default(),
			ReconnectDelay: 250 * time.Millisecond,
			GuestHold:      integrationGuestHold{manager: mgr},
		},
	)
	go func() {
		controllerDone <- controller.Run(controllerCtx)
	}()
	t.Cleanup(func() {
		controllerCancel()
		select {
		case err := <-controllerDone:
			if err != nil {
				t.Logf("auto-standby controller exited with error during cleanup: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Log("timed out waiting for auto-standby controller shutdown")
		}
	})
	return controller
}

func requireActiveInboundEventually(t *testing.T, ctx context.Context, connSource *autostandby.ConntrackSource, inst *Instance, msg string) {
	t.Helper()

	require.Eventually(t, func() bool {
		conns, err := connSource.ListConnections(ctx)
		if err != nil {
			t.Logf("conntrack read while waiting for inbound activity failed: %v", err)
			return false
		}

		count, _, err := autostandby.ActiveInboundCount(autostandby.Instance{
			ID:             inst.Id,
			Name:           inst.Name,
			State:          string(StateRunning),
			NetworkEnabled: true,
			IP:             inst.IP,
			AutoStandby: &autostandby.Policy{
				Enabled:     true,
				IdleTimeout: "3s",
			},
		}, conns)
		if err != nil {
			t.Logf("active inbound count failed: %v", err)
			return false
		}
		return count > 0
	}, 10*time.Second, 200*time.Millisecond, msg)
}

func TestAutoStandbyCloudHypervisorActiveInboundTCP(t *testing.T) {
	autoStandbyActiveInboundTCPScenario(t, hypervisor.TypeCloudHypervisor)
}

func autoStandbyActiveInboundTCPScenario(t *testing.T, hvType hypervisor.Type) {
	requireAutoStandbyE2EManualRun(t)
	requireKVMAccess(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	mgr, connSource, inst := setupAutoStandbyE2EInstanceFor(t, ctx, "auto-standby-e2e", hvType)
	instanceID := inst.Id

	conn, err := dialGuestPortWithRetry(inst.IP, 80, 15*time.Second)
	require.NoError(t, err)
	defer func() {
		if conn != nil {
			_ = conn.Close()
		}
	}()

	requireActiveInboundEventually(t, ctx, connSource, inst, "host->guest TCP connection never appeared in conntrack")

	startAutoStandbyE2EController(t, ctx, mgr, connSource)

	time.Sleep(5 * time.Second)

	current, err := mgr.GetInstance(ctx, instanceID)
	require.NoError(t, err)
	require.Equal(t, StateRunning, current.State, "instance should remain running while inbound TCP connection is open")

	require.NoError(t, conn.Close())
	conn = nil

	inst, err = waitForInstanceState(ctx, mgr, instanceID, StateStandby, 45*time.Second)
	require.NoError(t, err)
	require.Equal(t, StateStandby, inst.State)
}

// TestAutoStandbyCloudHypervisorHalfOpenInboundTCP reproduces the race where a
// client dials the guest but the handshake does not complete for several
// seconds, leaving the host-side conntrack flow in SYN_SENT — what a freshly
// restored guest looks like while it faults its memory back in. That flow must
// keep the VM awake: before SYN_SENT counted as activity, the idle timer fired
// mid-handshake and put the VM into standby with the client's request in
// flight.
func TestAutoStandbyCloudHypervisorHalfOpenInboundTCP(t *testing.T) {
	autoStandbyHalfOpenInboundTCPScenario(t, hypervisor.TypeCloudHypervisor)
}

func autoStandbyHalfOpenInboundTCPScenario(t *testing.T, hvType hypervisor.Type) {
	requireAutoStandbyE2EManualRun(t)
	requireKVMAccess(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	mgr, connSource, inst := setupAutoStandbyE2EInstanceFor(t, ctx, "auto-standby-e2e-halfopen", hvType)
	instanceID := inst.Id

	// Confirm the guest serves before quiescing.
	probe, err := dialGuestPortWithRetry(inst.IP, 80, 15*time.Second)
	require.NoError(t, err)
	require.NoError(t, probe.Close())

	// Drop the guest's replies in the raw table, before conntrack processes
	// them: the client's SYN reaches nginx but the SYN-ACK never makes it
	// back, so the host-side flow stays in SYN_SENT while the client
	// retransmits — the same shape as a claim hitting a freshly restored
	// guest that has not answered yet.
	matchArgs := []string{"-s", inst.IP, "-p", "tcp", "--sport", "80", "-j", "DROP"}
	require.NoError(t, runIptables(append([]string{"-t", "raw", "-I", "PREROUTING", "1"}, matchArgs...)...))
	dropActive := true
	removeDrop := func() error {
		if !dropActive {
			return nil
		}
		dropActive = false
		return runIptables(append([]string{"-t", "raw", "-D", "PREROUTING"}, matchArgs...)...)
	}
	t.Cleanup(func() {
		if err := removeDrop(); err != nil {
			t.Logf("failed to remove drop rule during cleanup: %v", err)
		}
	})

	type dialResult struct {
		conn net.Conn
		err  error
	}
	dialDone := make(chan dialResult, 1)
	go func() {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(inst.IP, "80"), 90*time.Second)
		dialDone <- dialResult{conn: conn, err: err}
	}()

	requireActiveInboundEventually(t, ctx, connSource, inst, "half-open host->guest TCP flow never counted as inbound activity")

	startAutoStandbyE2EController(t, ctx, mgr, connSource)

	// Well past the 3s idle timeout; only the half-open flow holds the VM up.
	time.Sleep(5 * time.Second)

	select {
	case res := <-dialDone:
		if res.conn != nil {
			_ = res.conn.Close()
		}
		t.Fatalf("dial completed while guest replies were dropped (err=%v); half-open scenario not established", res.err)
	default:
	}

	current, err := mgr.GetInstance(ctx, instanceID)
	require.NoError(t, err)
	require.Equal(t, StateRunning, current.State, "instance must remain running while a client is mid-handshake")

	// Let the handshake complete, then confirm the normal idle path still
	// reaches standby once the connection closes.
	require.NoError(t, removeDrop())

	var conn net.Conn
	select {
	case res := <-dialDone:
		require.NoError(t, res.err)
		conn = res.conn
	case <-time.After(45 * time.Second):
		t.Fatal("connection never completed after the drop rule was removed")
	}
	require.NoError(t, conn.Close())

	inst, err = waitForInstanceState(ctx, mgr, instanceID, StateStandby, 45*time.Second)
	require.NoError(t, err)
	require.Equal(t, StateStandby, inst.State)
}

// TestAutoStandbyCloudHypervisorHoldStandby exercises HoldStandby against a
// live VM: a hold placed mid-countdown must carry the instance past the
// moment the countdown would have fired, without touching the persisted
// countdown, and still let the instance reach standby once the hold expires.
func TestAutoStandbyCloudHypervisorHoldStandby(t *testing.T) {
	autoStandbyHoldStandbyScenario(t, hypervisor.TypeCloudHypervisor)
}

func autoStandbyHoldStandbyScenario(t *testing.T, hvType hypervisor.Type) {
	requireAutoStandbyE2EManualRun(t)
	requireKVMAccess(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	mgr, connSource, inst := setupAutoStandbyE2EInstanceFor(t, ctx, "auto-standby-e2e-hold", hvType)
	instanceID := inst.Id

	controller := startAutoStandbyE2EController(t, ctx, mgr, connSource)

	toAutoStandby := func(inst *Instance) autostandby.Instance {
		return autostandby.Instance{
			ID:             inst.Id,
			Name:           inst.Name,
			State:          string(inst.State),
			NetworkEnabled: inst.NetworkEnabled,
			IP:             inst.IP,
			AutoStandby:    inst.AutoStandby,
		}
	}

	// Wait for the idle countdown to arm.
	var countdownDeadline time.Time
	require.Eventually(t, func() bool {
		current, err := mgr.GetInstance(ctx, instanceID)
		if err != nil || current.State != StateRunning {
			return false
		}
		snapshot := controller.Describe(toAutoStandby(current))
		if snapshot.NextStandbyAt == nil {
			return false
		}
		countdownDeadline = *snapshot.NextStandbyAt
		return true
	}, 10*time.Second, 100*time.Millisecond, "idle countdown never armed")

	// Hold 1.5s before the countdown deadline so the extension is observable.
	if wait := time.Until(countdownDeadline.Add(-1500 * time.Millisecond)); wait > 0 {
		time.Sleep(wait)
	}

	current, err := mgr.GetInstance(ctx, instanceID)
	require.NoError(t, err)
	require.Equal(t, StateRunning, current.State)

	runtimeBefore, err := mgr.GetAutoStandbyRuntime(ctx, instanceID)
	require.NoError(t, err)

	snapshot, err := controller.HoldStandby(ctx, toAutoStandby(current))
	require.NoError(t, err)
	require.Equal(t, autostandby.StatusIdleCountdown, snapshot.Status)
	require.NotNil(t, snapshot.HoldUntil)
	require.True(t, snapshot.HoldUntil.After(countdownDeadline),
		"hold_until %s must be after the countdown deadline %s", snapshot.HoldUntil, countdownDeadline)

	// Holds are in-memory only: the persisted countdown is untouched.
	runtimeAfter, err := mgr.GetAutoStandbyRuntime(ctx, instanceID)
	require.NoError(t, err)
	require.Equal(t, runtimeBefore, runtimeAfter)

	// Just past the countdown deadline the instance must still be running;
	// without the hold the standby would have fired here.
	if wait := time.Until(countdownDeadline.Add(500 * time.Millisecond)); wait > 0 {
		time.Sleep(wait)
	}
	current, err = mgr.GetInstance(ctx, instanceID)
	require.NoError(t, err)
	require.Equal(t, StateRunning, current.State, "instance must survive the countdown deadline while held")

	// The hold only delays standby; it must still complete once expired.
	inst, err = waitForInstanceState(ctx, mgr, instanceID, StateStandby, 45*time.Second)
	require.NoError(t, err)
	require.Equal(t, StateStandby, inst.State)
}

func TestAutoStandbyCloudHypervisorGuestHold(t *testing.T) {
	autoStandbyGuestHoldScenario(t, hypervisor.TypeCloudHypervisor)
}

// A program in the guest appends "+" to the hold file to keep an idle VM out
// of standby and "-" to let it go. The file is append-only, so even root in
// the guest cannot overwrite or delete it.
func autoStandbyGuestHoldScenario(t *testing.T, hvType hypervisor.Type) {
	requireAutoStandbyE2EManualRun(t)
	requireKVMAccess(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	mgr, connSource, inst := setupAutoStandbyE2EInstanceFor(t, ctx, "auto-standby-e2e-guest-hold", hvType)
	instanceID := inst.Id
	const holdPath = "/opt/hypeman/stz/hold"
	idleTimeout := 3 * time.Second

	guestSh := func(script string) (string, int) {
		t.Helper()
		output, exitCode, err := execCommandWithRetry(ctx, inst, 10*time.Second, "/bin/sh", "-c", script)
		require.NoError(t, err)
		return output, exitCode
	}

	output, exitCode := guestSh("su -s /bin/sh nobody -c 'printf + >> " + holdPath + "'")
	require.Equal(t, 0, exitCode, "a non-root process must be able to append: %s", output)

	output, exitCode = guestSh("printf x > " + holdPath)
	require.NotEqual(t, 0, exitCode, "overwriting the hold file must fail: %s", output)
	output, exitCode = guestSh("rm -f " + holdPath)
	require.NotEqual(t, 0, exitCode, "deleting the hold file must fail: %s", output)
	output, exitCode = guestSh("cat " + holdPath)
	require.Equal(t, 0, exitCode, output)
	require.Equal(t, "+", output)

	controller := startAutoStandbyE2EController(t, ctx, mgr, connSource)

	// Several idle windows pass with the hold in place.
	time.Sleep(4 * idleTimeout)
	current, err := mgr.GetInstance(ctx, instanceID)
	require.NoError(t, err)
	require.Equal(t, StateRunning, current.State, "instance must stay running while the guest holds")
	snapshot := controller.Describe(autostandby.Instance{
		ID:             current.Id,
		Name:           current.Name,
		State:          string(current.State),
		NetworkEnabled: current.NetworkEnabled,
		IP:             current.IP,
		AutoStandby:    current.AutoStandby,
	})
	require.Equal(t, autostandby.ReasonHeldByGuest, snapshot.Reason)

	output, exitCode = guestSh("printf - >> " + holdPath)
	require.Equal(t, 0, exitCode, output)
	released := time.Now()

	inst, err = waitForInstanceState(ctx, mgr, instanceID, StateStandby, 30*time.Second)
	require.NoError(t, err)
	require.Equal(t, StateStandby, inst.State)
	// One idle window, plus the time standby itself takes to snapshot.
	require.Less(t, time.Since(released), idleTimeout+15*time.Second)
}

// Firecracker variants of the auto-standby scenarios. They run jailed when the
// test binary is started with the jailer enabled.
func TestAutoStandbyFirecrackerActiveInboundTCP(t *testing.T) {
	autoStandbyActiveInboundTCPScenario(t, hypervisor.TypeFirecracker)
}

func TestAutoStandbyFirecrackerHalfOpenInboundTCP(t *testing.T) {
	autoStandbyHalfOpenInboundTCPScenario(t, hypervisor.TypeFirecracker)
}

func TestAutoStandbyFirecrackerHoldStandby(t *testing.T) {
	autoStandbyHoldStandbyScenario(t, hypervisor.TypeFirecracker)
}

func TestAutoStandbyFirecrackerGuestHold(t *testing.T) {
	autoStandbyGuestHoldScenario(t, hypervisor.TypeFirecracker)
}

// An idle instance whose auto-standby policy is disabled must not go to standby,
// and re-enabling the policy must bring the standby back.
func TestAutoStandbyFirecrackerDisabledStaysRunning(t *testing.T) {
	requireAutoStandbyE2EManualRun(t)
	requireKVMAccess(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	mgr, connSource, inst := setupAutoStandbyE2EInstanceFor(t, ctx, "auto-standby-e2e-pinned", hypervisor.TypeFirecracker)
	instanceID := inst.Id

	_, err := mgr.UpdateInstance(ctx, instanceID, UpdateInstanceRequest{
		AutoStandby: &autostandby.PolicyUpdate{Enabled: new(false), IdleTimeout: new("3s")},
	})
	require.NoError(t, err)

	startAutoStandbyE2EController(t, ctx, mgr, connSource)

	// The idle timeout is 3s and nothing connects, so a live policy would have
	// put the instance to standby well inside this window.
	time.Sleep(12 * time.Second)
	current, err := mgr.GetInstance(ctx, instanceID)
	require.NoError(t, err)
	require.Equal(t, StateRunning, current.State, "a pinned instance must not go to standby while idle")

	// Re-enable the policy, which keeps the idle timeout set while pinned: the
	// same idle instance must now reach standby.
	_, err = mgr.UpdateInstance(ctx, instanceID, UpdateInstanceRequest{
		AutoStandby: &autostandby.PolicyUpdate{Enabled: new(true)},
	})
	require.NoError(t, err)
	inst, err = waitForInstanceState(ctx, mgr, instanceID, StateStandby, 45*time.Second)
	require.NoError(t, err)
	require.Equal(t, StateStandby, inst.State)
}

func runIptables(args ...string) error {
	out, err := exec.Command("iptables", append([]string{"-w", "5"}, args...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("iptables %v: %w: %s", args, err, out)
	}
	return nil
}

func dialGuestPortWithRetry(ip string, port int, timeout time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(timeout)
	address := net.JoinHostPort(ip, fmt.Sprintf("%d", port))
	var lastErr error

	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", address, 1*time.Second)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		time.Sleep(250 * time.Millisecond)
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("timed out dialing %s", address)
	}
	return nil, lastErr
}
