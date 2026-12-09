package autostandby

import (
	"context"
	"errors"
	"time"

	grpccodes "google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const (
	// guestHoldCheckTimeout bounds how long auto-standby waits for the guest
	// to say whether it holds the VM.
	guestHoldCheckTimeout = 2 * time.Second
	// maxGuestHoldMisses is how many checks in a row may fail before the
	// guest is treated as not holding, so a broken agent cannot keep a VM
	// awake forever.
	maxGuestHoldMisses = 3

	guestHoldReasonTimeout     = "timeout"
	guestHoldReasonUnavailable = "unavailable"
	guestHoldReasonError       = "error"
)

// GuestHoldChecker asks a running guest whether a program inside it is holding
// the VM out of auto-standby.
type GuestHoldChecker interface {
	GuestHoldsStandby(ctx context.Context, instanceID string) (bool, error)
}

type guestHoldResult int

const (
	guestNotHolding guestHoldResult = iota
	guestHolding
	guestHoldMiss
)

// checkGuestHold asks the guest whether it holds the VM. An agent that predates
// the hold answers Unimplemented and never holds.
func (c *Controller) checkGuestHold(ctx context.Context, id string) guestHoldResult {
	checkCtx, cancel := context.WithTimeout(ctx, guestHoldCheckTimeout)
	defer cancel()

	holding, err := c.guestHold.GuestHoldsStandby(checkCtx, id)
	switch {
	case err == nil && holding:
		return guestHolding
	case err == nil, grpcstatus.Code(err) == grpccodes.Unimplemented:
		return guestNotHolding
	case ctx.Err() != nil:
		// The controller is shutting down; the guest did nothing wrong.
		return guestHoldMiss
	}
	reason := guestHoldCheckErrorReason(err)
	c.recordGuestHoldCheckError(reason)
	c.log.Warn("auto-standby could not check guest standby hold", "instance_id", id, "reason", reason, "error", err)
	return guestHoldMiss
}

func guestHoldCheckErrorReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded), grpcstatus.Code(err) == grpccodes.DeadlineExceeded:
		return guestHoldReasonTimeout
	case grpcstatus.Code(err) == grpccodes.Unavailable:
		return guestHoldReasonUnavailable
	default:
		return guestHoldReasonError
	}
}

// applyGuestHoldLocked records a guest hold answer and reports whether standby
// should be deferred. A hold, or a miss short of maxGuestHoldMisses, defers
// standby by one idle window.
func (c *Controller) applyGuestHoldLocked(id string, state *controllerState, result guestHoldResult) bool {
	state.guestHolding = result == guestHolding
	switch result {
	case guestHolding:
		state.guestHoldMisses = 0
	case guestHoldMiss:
		state.guestHoldMisses++
		if state.guestHoldMisses >= maxGuestHoldMisses {
			state.guestHoldMisses = 0
			return false
		}
	default:
		state.guestHoldMisses = 0
		return false
	}

	now := c.now().UTC()
	state.guestDeferUntil = now.Add(state.idleTimeout)
	c.armTimerLocked(id, state, now)
	return true
}
