package guestmemory

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/hypervisor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubSource struct {
	vms   []BalloonVM
	err   error
	lists int
}

func (s *stubSource) ListBalloonVMs(ctx context.Context) ([]BalloonVM, error) {
	_ = ctx
	s.lists++
	if s.err != nil {
		return nil, s.err
	}
	return s.vms, nil
}

type stubSampler struct {
	sample HostPressureSample
	err    error
}

func (s *stubSampler) Sample(ctx context.Context) (HostPressureSample, error) {
	_ = ctx
	return s.sample, s.err
}

type stubHypervisor struct {
	target       int64
	capabilities hypervisor.Capabilities
	setErr       error
}

func (s *stubHypervisor) DeleteVM(ctx context.Context) error { return nil }
func (s *stubHypervisor) Shutdown(ctx context.Context) error { return nil }
func (s *stubHypervisor) GetVMInfo(ctx context.Context) (*hypervisor.VMInfo, error) {
	return &hypervisor.VMInfo{State: hypervisor.StateRunning}, nil
}
func (s *stubHypervisor) Pause(ctx context.Context) error                     { return nil }
func (s *stubHypervisor) Resume(ctx context.Context) error                    { return nil }
func (s *stubHypervisor) Snapshot(ctx context.Context, destPath string) error { return nil }
func (s *stubHypervisor) ResizeMemory(ctx context.Context, bytes int64) error { return nil }
func (s *stubHypervisor) ResizeMemoryAndWait(ctx context.Context, bytes int64, timeout time.Duration) error {
	return nil
}
func (s *stubHypervisor) Capabilities() hypervisor.Capabilities { return s.capabilities }
func (s *stubHypervisor) SetTargetGuestMemoryBytes(ctx context.Context, bytes int64) error {
	_ = ctx
	if s.setErr != nil {
		return s.setErr
	}
	s.target = bytes
	return nil
}
func (s *stubHypervisor) GetTargetGuestMemoryBytes(ctx context.Context) (int64, error) {
	_ = ctx
	return s.target, nil
}

func TestTriggerReclaimDistributesProportionally(t *testing.T) {
	const mib = int64(1024 * 1024)
	src := &stubSource{
		vms: []BalloonVM{
			{ID: "a", Name: "a", HypervisorType: hypervisor.TypeCloudHypervisor, SocketPath: "a", AssignedMemoryBytes: 1024 * mib},
			{ID: "b", Name: "b", HypervisorType: hypervisor.TypeCloudHypervisor, SocketPath: "b", AssignedMemoryBytes: 2048 * mib},
		},
	}
	hvA := &stubHypervisor{target: 1024 * mib, capabilities: hypervisor.Capabilities{SupportsBalloonControl: true}}
	hvB := &stubHypervisor{target: 2048 * mib, capabilities: hypervisor.Capabilities{SupportsBalloonControl: true}}

	c := NewController(Policy{Enabled: true, ReclaimEnabled: true}, ActiveBallooningConfig{
		Enabled:                true,
		ProtectedFloorPercent:  50,
		ProtectedFloorMinBytes: 0,
		MinAdjustmentBytes:     1,
		PerVMMaxStepBytes:      4096 * mib,
		PerVMCooldown:          time.Second,
	}, src, slog.New(slog.NewTextHandler(io.Discard, nil))).(*controller)
	c.sampler = &stubSampler{sample: HostPressureSample{TotalBytes: 4096 * mib, AvailableBytes: 4096 * mib, AvailablePercent: 100}}
	c.reconcileMu.newClient = func(t hypervisor.Type, socket string) (hypervisor.Hypervisor, error) {
		switch socket {
		case "a":
			return hvA, nil
		case "b":
			return hvB, nil
		default:
			return nil, errors.New("unknown")
		}
	}

	resp, err := c.TriggerReclaim(context.Background(), ManualReclaimRequest{ReclaimBytes: 768 * mib, HoldFor: time.Minute})
	require.NoError(t, err)
	assert.Equal(t, int64(768*mib), resp.PlannedReclaimBytes)
	assert.Equal(t, int64(768*mib), resp.AppliedReclaimBytes)
	assert.Equal(t, int64(768*mib), 1024*mib-hvA.target+2048*mib-hvB.target)
	assert.Equal(t, int64(768*mib), resp.Actions[0].AppliedReclaimBytes+resp.Actions[1].AppliedReclaimBytes)
}

func TestPressureStateUsesHysteresis(t *testing.T) {
	cfg := DefaultActiveBallooningConfig()
	cfg.PressureHighWatermarkAvailablePercent = 10
	cfg.PressureLowWatermarkAvailablePercent = 15

	assert.Equal(t, HostPressureStatePressure, nextPressureState(HostPressureStateHealthy, cfg, HostPressureSample{AvailablePercent: 9}))
	assert.Equal(t, HostPressureStateHealthy, nextPressureState(HostPressureStateHealthy, cfg, HostPressureSample{AvailablePercent: 10}))
	assert.Equal(t, HostPressureStateHealthy, nextPressureState(HostPressureStateHealthy, cfg, HostPressureSample{AvailablePercent: 10.9}))
	assert.Equal(t, HostPressureStatePressure, nextPressureState(HostPressureStatePressure, cfg, HostPressureSample{AvailablePercent: 12}))
	assert.Equal(t, HostPressureStatePressure, nextPressureState(HostPressureStatePressure, cfg, HostPressureSample{AvailablePercent: 14.9}))
	assert.Equal(t, HostPressureStateHealthy, nextPressureState(HostPressureStatePressure, cfg, HostPressureSample{AvailablePercent: 16}))
}

func TestTriggerReclaimReturnsWhenContextIsCanceledWhileWaitingForLock(t *testing.T) {
	const mib = int64(1024 * 1024)

	src := &stubSource{
		vms: []BalloonVM{
			{ID: "a", Name: "a", HypervisorType: hypervisor.TypeCloudHypervisor, SocketPath: "a", AssignedMemoryBytes: 1024 * mib},
		},
	}

	c := NewController(Policy{Enabled: true, ReclaimEnabled: true}, ActiveBallooningConfig{
		Enabled:                true,
		ProtectedFloorPercent:  50,
		ProtectedFloorMinBytes: 0,
		MinAdjustmentBytes:     1,
		PerVMMaxStepBytes:      4096 * mib,
		PerVMCooldown:          time.Second,
	}, src, slog.New(slog.NewTextHandler(io.Discard, nil))).(*controller)
	c.sampler = &stubSampler{sample: HostPressureSample{TotalBytes: 1024 * mib, AvailableBytes: 1024 * mib, AvailablePercent: 100}}

	<-c.reconcileMu.mu
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := c.TriggerReclaim(ctx, ManualReclaimRequest{ReclaimBytes: 128 * mib})
	require.ErrorIs(t, err, context.Canceled)

	c.reconcileMu.mu <- struct{}{}
}

func TestTriggerReclaimMinAdjustmentKeepsCurrentTarget(t *testing.T) {
	const mib = int64(1024 * 1024)

	src := &stubSource{
		vms: []BalloonVM{
			{ID: "a", Name: "a", HypervisorType: hypervisor.TypeCloudHypervisor, SocketPath: "a", AssignedMemoryBytes: 1024 * mib},
		},
	}
	hv := &stubHypervisor{target: 1024 * mib, capabilities: hypervisor.Capabilities{SupportsBalloonControl: true}}

	c := NewController(Policy{Enabled: true, ReclaimEnabled: true}, ActiveBallooningConfig{
		Enabled:                true,
		ProtectedFloorPercent:  50,
		ProtectedFloorMinBytes: 0,
		MinAdjustmentBytes:     64 * mib,
		PerVMMaxStepBytes:      64 * mib,
		PerVMCooldown:          time.Minute,
	}, src, slog.New(slog.NewTextHandler(io.Discard, nil))).(*controller)
	c.sampler = &stubSampler{sample: HostPressureSample{TotalBytes: 1024 * mib, AvailableBytes: 1024 * mib, AvailablePercent: 100}}
	c.reconcileMu.newClient = func(t hypervisor.Type, socket string) (hypervisor.Hypervisor, error) {
		return hv, nil
	}

	resp, err := c.TriggerReclaim(context.Background(), ManualReclaimRequest{ReclaimBytes: 32 * mib})
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
	assert.Equal(t, "unchanged", resp.Actions[0].Status)
	assert.Equal(t, int64(1024*mib), resp.Actions[0].TargetGuestMemoryBytes)
}

func TestTriggerReclaimRespectsProtectedFloor(t *testing.T) {
	const mib = int64(1024 * 1024)
	src := &stubSource{
		vms: []BalloonVM{
			{ID: "a", Name: "a", HypervisorType: hypervisor.TypeCloudHypervisor, SocketPath: "a", AssignedMemoryBytes: 1024 * mib},
		},
	}
	hv := &stubHypervisor{target: 1024 * mib, capabilities: hypervisor.Capabilities{SupportsBalloonControl: true}}
	c := NewController(Policy{Enabled: true, ReclaimEnabled: true}, ActiveBallooningConfig{
		Enabled:                true,
		ProtectedFloorPercent:  75,
		ProtectedFloorMinBytes: 0,
		MinAdjustmentBytes:     1,
		PerVMMaxStepBytes:      4096 * mib,
		PerVMCooldown:          time.Second,
	}, src, slog.New(slog.NewTextHandler(io.Discard, nil))).(*controller)
	c.sampler = &stubSampler{sample: HostPressureSample{TotalBytes: 1024 * mib, AvailableBytes: 1024 * mib, AvailablePercent: 100}}
	c.reconcileMu.newClient = func(t hypervisor.Type, socket string) (hypervisor.Hypervisor, error) {
		return hv, nil
	}

	resp, err := c.TriggerReclaim(context.Background(), ManualReclaimRequest{ReclaimBytes: 1024 * mib, HoldFor: time.Minute})
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
	assert.Equal(t, int64(768*mib), resp.Actions[0].TargetGuestMemoryBytes)
	assert.Equal(t, int64(256*mib), resp.AppliedReclaimBytes)
}

func TestTriggerReclaimWithoutHoldAppliesRequestedReclaim(t *testing.T) {
	const mib = int64(1024 * 1024)
	src := &stubSource{
		vms: []BalloonVM{
			{ID: "a", Name: "a", HypervisorType: hypervisor.TypeCloudHypervisor, SocketPath: "a", AssignedMemoryBytes: 1024 * mib},
		},
	}
	hv := &stubHypervisor{target: 1024 * mib, capabilities: hypervisor.Capabilities{SupportsBalloonControl: true}}
	c := NewController(Policy{Enabled: true, ReclaimEnabled: true}, ActiveBallooningConfig{
		Enabled:                true,
		ProtectedFloorPercent:  50,
		ProtectedFloorMinBytes: 0,
		MinAdjustmentBytes:     1,
		PerVMMaxStepBytes:      4096 * mib,
		PerVMCooldown:          time.Second,
	}, src, slog.New(slog.NewTextHandler(io.Discard, nil))).(*controller)
	c.sampler = &stubSampler{sample: HostPressureSample{TotalBytes: 1024 * mib, AvailableBytes: 1024 * mib, AvailablePercent: 100}}
	c.reconcileMu.newClient = func(t hypervisor.Type, socket string) (hypervisor.Hypervisor, error) {
		return hv, nil
	}

	resp, err := c.TriggerReclaim(context.Background(), ManualReclaimRequest{ReclaimBytes: 256 * mib, HoldFor: 0})
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
	assert.Equal(t, int64(768*mib), resp.Actions[0].TargetGuestMemoryBytes)
	assert.Equal(t, int64(256*mib), resp.AppliedReclaimBytes)
	assert.Nil(t, resp.HoldUntil)

	followup, err := c.TriggerReclaim(context.Background(), ManualReclaimRequest{})
	require.NoError(t, err)
	assert.Equal(t, int64(0), followup.AppliedReclaimBytes)
	assert.Equal(t, int64(1024*mib), hv.target)
}

func TestTriggerReclaimDryRunDoesNotReportAppliedReclaim(t *testing.T) {
	const mib = int64(1024 * 1024)

	src := &stubSource{
		vms: []BalloonVM{
			{ID: "a", Name: "a", HypervisorType: hypervisor.TypeCloudHypervisor, SocketPath: "a", AssignedMemoryBytes: 1024 * mib},
		},
	}
	hv := &stubHypervisor{target: 1024 * mib, capabilities: hypervisor.Capabilities{SupportsBalloonControl: true}}

	c := NewController(Policy{Enabled: true, ReclaimEnabled: true}, ActiveBallooningConfig{
		Enabled:                true,
		ProtectedFloorPercent:  50,
		ProtectedFloorMinBytes: 0,
		MinAdjustmentBytes:     1,
		PerVMMaxStepBytes:      4096 * mib,
		PerVMCooldown:          time.Second,
	}, src, slog.New(slog.NewTextHandler(io.Discard, nil))).(*controller)
	c.sampler = &stubSampler{sample: HostPressureSample{TotalBytes: 1024 * mib, AvailableBytes: 1024 * mib, AvailablePercent: 100}}
	c.reconcileMu.newClient = func(t hypervisor.Type, socket string) (hypervisor.Hypervisor, error) {
		return hv, nil
	}

	resp, err := c.TriggerReclaim(context.Background(), ManualReclaimRequest{
		ReclaimBytes: 256 * mib,
		DryRun:       true,
		HoldFor:      30 * time.Second,
	})
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
	assert.Equal(t, int64(256*mib), resp.PlannedReclaimBytes)
	assert.Equal(t, int64(0), resp.AppliedReclaimBytes, "dry-run should not report applied reclaim")
	assert.Equal(t, "planned", resp.Actions[0].Status)
	assert.Equal(t, int64(0), resp.Actions[0].AppliedReclaimBytes, "dry-run actions should not report applied reclaim")
	assert.Equal(t, int64(1024*mib), hv.target, "dry-run should not mutate the hypervisor target")
}

func TestTriggerReclaimSkipsMacOSGuestsAsUnsupported(t *testing.T) {
	const mib = int64(1024 * 1024)
	src := &stubSource{vms: []BalloonVM{
		{ID: "mac", Name: "mac", HypervisorType: hypervisor.TypeVZ, SocketPath: "mac", AssignedMemoryBytes: 4096 * mib, MacOS: true},
	}}
	hv := &stubHypervisor{target: 4096 * mib, capabilities: hypervisor.Capabilities{SupportsBalloonControl: true}}
	c := NewController(Policy{Enabled: true, ReclaimEnabled: true}, ActiveBallooningConfig{
		Enabled: true, ProtectedFloorPercent: 50, MinAdjustmentBytes: 1, PerVMMaxStepBytes: 4096 * mib, PerVMCooldown: time.Second,
	}, src, slog.New(slog.NewTextHandler(io.Discard, nil))).(*controller)
	c.sampler = &stubSampler{sample: HostPressureSample{TotalBytes: 4096 * mib, AvailableBytes: 1024 * mib, AvailablePercent: 25}}
	c.reconcileMu.newClient = func(hypervisor.Type, string) (hypervisor.Hypervisor, error) { return hv, nil }

	resp, err := c.TriggerReclaim(context.Background(), ManualReclaimRequest{ReclaimBytes: 512 * mib, DryRun: true})
	require.NoError(t, err)
	require.Len(t, resp.Actions, 1)
	assert.Equal(t, "unsupported", resp.Actions[0].Status)
	assert.Zero(t, resp.PlannedReclaimBytes)
	assert.Equal(t, int64(4096*mib), hv.target, "a macOS guest's balloon target must not be read or changed")
}

func TestPollSkipsVMsWhileHostIsIdle(t *testing.T) {
	const mib = int64(1024 * 1024)
	src := &stubSource{vms: []BalloonVM{{ID: "a", HypervisorType: hypervisor.TypeCloudHypervisor, AssignedMemoryBytes: 1024 * mib}}}
	hv := &stubHypervisor{target: 1024 * mib, capabilities: hypervisor.Capabilities{SupportsBalloonControl: true}}
	healthy := HostPressureSample{TotalBytes: 4096 * mib, AvailableBytes: 2048 * mib, AvailablePercent: 50}
	pressured := HostPressureSample{TotalBytes: 4096 * mib, AvailableBytes: 200 * mib, AvailablePercent: 5}
	sampler := &stubSampler{sample: healthy}
	c := NewControllerWithSampler(Policy{Enabled: true, ReclaimEnabled: true}, ActiveBallooningConfig{Enabled: true, PerVMCooldown: time.Nanosecond}, src, sampler, slog.New(slog.DiscardHandler)).(*controller)
	c.reconcileMu.newClient = func(hypervisor.Type, string) (hypervisor.Hypervisor, error) { return hv, nil }
	// poll returns whether the pass went through the VMs.
	poll := func() bool {
		before := src.lists
		c.poll(t.Context())
		return src.lists > before
	}

	require.True(t, poll(), "the first pass has to look for guests left short of memory")
	require.False(t, poll())
	require.False(t, poll())

	sampler.sample = pressured
	require.True(t, poll(), "pressure is acted on at once")
	require.Less(t, hv.target, 1024*mib)
	sampler.sample = healthy
	for hv.target < 1024*mib {
		require.True(t, poll(), "no pass is skipped until the guest has its memory back")
	}
	require.True(t, poll())
	require.False(t, poll())

	// A guest restored with an inflated balloon is found by the next periodic pass.
	hv.target = 512 * mib
	require.False(t, poll())
	c.reconcileMu.lastPass = time.Now().Add(-idlePassInterval)
	require.True(t, poll())
	require.Greater(t, hv.target, 512*mib)
	require.True(t, poll())
}

func TestPollKeepsCheckingAfterVMError(t *testing.T) {
	src := &stubSource{vms: []BalloonVM{{ID: "a", AssignedMemoryBytes: 1 << 30}}}
	c := NewControllerWithSampler(Policy{Enabled: true, ReclaimEnabled: true}, ActiveBallooningConfig{Enabled: true}, src, &stubSampler{sample: HostPressureSample{TotalBytes: 4 << 30, AvailableBytes: 2 << 30, AvailablePercent: 50}}, slog.New(slog.DiscardHandler)).(*controller)
	c.reconcileMu.newClient = func(hypervisor.Type, string) (hypervisor.Hypervisor, error) { return nil, errors.New("no socket") }
	c.poll(t.Context())
	c.poll(t.Context())
	require.Equal(t, 2, src.lists)
}

func TestPollKeepsCheckingAfterFailedPass(t *testing.T) {
	src := &stubSource{}
	c := NewControllerWithSampler(Policy{Enabled: true, ReclaimEnabled: true}, ActiveBallooningConfig{Enabled: true}, src, &stubSampler{sample: HostPressureSample{TotalBytes: 4 << 30, AvailableBytes: 2 << 30, AvailablePercent: 50}}, slog.New(slog.DiscardHandler)).(*controller)
	c.poll(t.Context())
	c.poll(t.Context())
	require.Equal(t, 1, src.lists, "the host is idle")

	// The hold outlives the failed request, so the next poll has to apply it.
	src.err = errors.New("list failed")
	_, err := c.TriggerReclaim(t.Context(), ManualReclaimRequest{ReclaimBytes: 1 << 30, HoldFor: time.Minute})
	require.Error(t, err)
	src.err = nil
	c.poll(t.Context())
	require.Equal(t, 3, src.lists)
}
