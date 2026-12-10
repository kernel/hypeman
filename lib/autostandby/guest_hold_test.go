package autostandby

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	grpccodes "google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type guestHoldAnswer struct {
	holding bool
	err     error
}

type fakeGuestHold struct {
	mu      sync.Mutex
	answers []guestHoldAnswer
	calls   int
	hook    func(ctx context.Context)
}

func (f *fakeGuestHold) GuestHoldsStandby(ctx context.Context, _ string) (bool, error) {
	if f.hook != nil {
		f.hook(ctx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if len(f.answers) == 0 {
		return false, nil
	}
	answer := f.answers[0]
	f.answers = f.answers[1:]
	return answer.holding, answer.err
}

func (f *fakeGuestHold) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type guestHoldHarness struct {
	t          *testing.T
	inst       Instance
	store      *fakeInstanceStore
	controller *Controller
	now        time.Time
}

func newGuestHoldHarness(t *testing.T, id string, checker GuestHoldChecker) *guestHoldHarness {
	t.Helper()
	idleSince := time.Date(2026, 4, 6, 10, 55, 0, 0, time.UTC)
	h := &guestHoldHarness{
		t:    t,
		inst: idleTestInstance(id, "192.168.100.180", idleSince),
		now:  idleSince.Add(time.Minute),
	}
	h.store = newFakeInstanceStore([]Instance{h.inst})
	opts := ControllerOptions{Now: func() time.Time { return h.now }}
	if checker != nil {
		opts.GuestHold = checker
	}
	h.controller = NewController(h.store, &fakeConnectionSource{}, opts)
	require.NoError(t, h.controller.startupResync(context.Background()))
	t.Cleanup(h.controller.stopAllTimers)
	return h
}

// fire runs the standby timer to completion, including the guest check and
// any standby worker it starts.
func (h *guestHoldHarness) fire() {
	h.controller.handleStandbyTimer(context.Background(), h.inst.ID)
	h.controller.standbyWG.Wait()
}

// nextWindow moves the clock to the end of the armed idle window.
func (h *guestHoldHarness) nextWindow() {
	h.t.Helper()
	status := h.controller.Describe(h.inst)
	require.NotNil(h.t, status.NextStandbyAt)
	h.now = *status.NextStandbyAt
}

func TestGuestHoldDefersStandbyUntilReleased(t *testing.T) {
	t.Parallel()

	checker := &fakeGuestHold{answers: []guestHoldAnswer{{holding: true}, {holding: true}, {holding: false}}}
	h := newGuestHoldHarness(t, "inst-guest-hold", checker)

	h.fire()
	require.Empty(t, h.store.standbyCalls())
	status := h.controller.Describe(h.inst)
	assert.Equal(t, StatusIdleCountdown, status.Status)
	assert.Equal(t, ReasonHeldByGuest, status.Reason)
	require.NotNil(t, status.NextStandbyAt)
	assert.Equal(t, h.now.Add(time.Minute), *status.NextStandbyAt, "a hold grants one idle window")
	assert.Nil(t, status.HoldUntil, "a guest hold is not an API hold")

	h.nextWindow()
	h.fire()
	require.Empty(t, h.store.standbyCalls())
	assert.Equal(t, ReasonHeldByGuest, h.controller.Describe(h.inst).Reason)

	h.nextWindow()
	h.fire()
	assert.Equal(t, []string{h.inst.ID}, h.store.standbyCalls())
	assert.Equal(t, 3, checker.callCount())
}

func TestGuestHoldOnlyCheckedOnceDeadlineElapses(t *testing.T) {
	t.Parallel()

	checker := &fakeGuestHold{}
	h := newGuestHoldHarness(t, "inst-early-timer", checker)
	h.now = h.now.Add(-time.Second)

	h.fire()
	assert.Zero(t, checker.callCount())
	assert.Empty(t, h.store.standbyCalls())
}

func TestGuestHoldUnimplementedIsNotHolding(t *testing.T) {
	t.Parallel()

	checker := &fakeGuestHold{answers: []guestHoldAnswer{{err: grpcstatus.Error(grpccodes.Unimplemented, "unknown method")}}}
	h := newGuestHoldHarness(t, "inst-old-agent", checker)

	h.fire()
	assert.Equal(t, []string{h.inst.ID}, h.store.standbyCalls())
}

func TestGuestHoldThreeMissesAreNotHolding(t *testing.T) {
	t.Parallel()

	broken := errors.New("vsock dial failed")
	checker := &fakeGuestHold{answers: []guestHoldAnswer{{err: broken}, {err: broken}, {err: broken}}}
	h := newGuestHoldHarness(t, "inst-broken-agent", checker)

	for range maxGuestHoldMisses - 1 {
		h.fire()
		require.Empty(t, h.store.standbyCalls())
		status := h.controller.Describe(h.inst)
		assert.Equal(t, StatusIdleCountdown, status.Status)
		assert.Equal(t, ReasonIdleTimeoutNotElapsed, status.Reason, "a miss is not reported as a guest hold")
		h.nextWindow()
	}

	h.fire()
	assert.Equal(t, []string{h.inst.ID}, h.store.standbyCalls())
}

func TestGuestHoldMissesResetOnAnswer(t *testing.T) {
	t.Parallel()

	broken := errors.New("vsock dial failed")
	checker := &fakeGuestHold{answers: []guestHoldAnswer{
		{err: broken}, {err: broken}, {holding: true}, {err: broken}, {err: broken}, {err: broken},
	}}
	h := newGuestHoldHarness(t, "inst-flaky-agent", checker)

	for range 5 {
		h.fire()
		require.Empty(t, h.store.standbyCalls())
		h.nextWindow()
	}

	h.fire()
	assert.Equal(t, []string{h.inst.ID}, h.store.standbyCalls())
}

func TestGuestHoldCheckIsBoundedByTimeout(t *testing.T) {
	t.Parallel()

	var deadline time.Time
	checker := &fakeGuestHold{answers: []guestHoldAnswer{{err: context.DeadlineExceeded}}}
	checker.hook = func(ctx context.Context) {
		deadline, _ = ctx.Deadline()
	}
	h := newGuestHoldHarness(t, "inst-slow-agent", checker)

	start := time.Now()
	h.fire()
	require.False(t, deadline.IsZero())
	assert.WithinDuration(t, start.Add(guestHoldCheckTimeout), deadline, time.Second)
	assert.Empty(t, h.store.standbyCalls(), "a timeout counts as a miss")
	assert.Equal(t, guestHoldReasonTimeout, guestHoldCheckErrorReason(context.DeadlineExceeded))
	assert.Equal(t, guestHoldReasonTimeout, guestHoldCheckErrorReason(grpcstatus.Error(grpccodes.DeadlineExceeded, "deadline")))
	assert.Equal(t, guestHoldReasonUnavailable, guestHoldCheckErrorReason(grpcstatus.Error(grpccodes.Unavailable, "closed")))
	assert.Equal(t, guestHoldReasonError, guestHoldCheckErrorReason(errors.New("boom")))
}

func TestGuestHoldCheckDoesNotBlockEventLoop(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	checker := &fakeGuestHold{answers: []guestHoldAnswer{{holding: false}}}
	checker.hook = func(context.Context) { <-release }
	h := newGuestHoldHarness(t, "inst-hung-agent", checker)

	returned := make(chan struct{})
	go func() {
		h.controller.handleStandbyTimer(context.Background(), h.inst.ID)
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("handleStandbyTimer blocked on the guest check")
	}

	// A second fire while the check runs does not ask again.
	h.controller.handleStandbyTimer(context.Background(), h.inst.ID)
	close(release)
	h.controller.standbyWG.Wait()
	assert.Equal(t, 1, checker.callCount())
	assert.Equal(t, []string{h.inst.ID}, h.store.standbyCalls())
}

func TestGuestHoldCheckYieldsToHoldPlacedMeanwhile(t *testing.T) {
	t.Parallel()

	checker := &fakeGuestHold{answers: []guestHoldAnswer{{holding: false}}}
	h := newGuestHoldHarness(t, "inst-held-meanwhile", checker)
	checker.hook = func(context.Context) {
		_, err := h.controller.HoldStandby(context.Background(), h.inst)
		assert.NoError(t, err)
	}

	h.fire()
	assert.Empty(t, h.store.standbyCalls())
	status := h.controller.Describe(h.inst)
	assert.Equal(t, ReasonIdleTimeoutNotElapsed, status.Reason)
	require.NotNil(t, status.HoldUntil)
}

func TestNoGuestHoldCheckerStandsByAsBefore(t *testing.T) {
	t.Parallel()

	h := newGuestHoldHarness(t, "inst-no-checker", nil)
	h.fire()
	assert.Equal(t, []string{h.inst.ID}, h.store.standbyCalls())
}

func TestGuestHoldCheckCancelledByShutdownIsNotAnError(t *testing.T) {
	t.Parallel()

	checker := &fakeGuestHold{answers: []guestHoldAnswer{{err: context.Canceled}}}
	h := newGuestHoldHarness(t, "inst-shutdown", checker)
	reader := sdkmetric.NewManualReader()
	h.controller.metrics = newMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"), nil, h.controller)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.Equal(t, guestHoldMiss, h.controller.checkGuestHold(ctx, h.inst.ID))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			assert.NotEqual(t, "hypeman_auto_standby_guest_hold_check_errors_total", m.Name, "a shutdown is not a check error")
		}
	}
}

func TestGuestHoldAnswerDroppedWhenIdlePeriodChanged(t *testing.T) {
	t.Parallel()

	checker := &fakeGuestHold{answers: []guestHoldAnswer{{holding: true}}}
	h := newGuestHoldHarness(t, "inst-new-idle-period", checker)
	checker.hook = func(context.Context) {
		// Traffic came and went while the guest was being asked.
		h.controller.mu.Lock()
		restarted := h.now
		h.controller.states[h.inst.ID].idleSince = &restarted
		h.controller.mu.Unlock()
	}

	h.fire()
	assert.Empty(t, h.store.standbyCalls())
	h.controller.mu.Lock()
	state := h.controller.states[h.inst.ID]
	assert.False(t, state.guestHolding, "the answer was about the earlier idle period")
	assert.True(t, state.guestDeferUntil.IsZero())
	assert.False(t, state.guestCheckRunning)
	h.controller.mu.Unlock()
}
