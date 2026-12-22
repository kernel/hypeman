package autostandby

import (
	"context"
	"net/netip"
	"time"
)

// A batch is frozen before ListConnections starts. In particular, a timer
// expiring during the read must wait for the next dump to confirm idleness.
type snapshotBatch struct {
	queues          eventQueues
	checks          []snapshotCheck
	connectionCount int
	err             error
}

type snapshotCheck struct {
	id       string
	ip       netip.Addr
	policy   *compiledPolicy
	revision uint64
	timer    *time.Timer
	active   map[ConnectionKey]struct{}
}

func (c *Controller) planSnapshot(reconcile bool) *snapshotBatch {
	c.mu.Lock()
	defer c.mu.Unlock()
	batch := &snapshotBatch{}
	now := c.now()
	for id, state := range c.states {
		if state.compiledPolicy == nil || state.standbyExecuting {
			continue
		}
		due := state.nextStandbyAt != nil && !now.Before(*state.nextStandbyAt)
		checkActive := reconcile && state.needsReconcile()
		if !state.needsSeed && !due && !checkActive {
			continue
		}
		state.snapshotPending = true
		batch.checks = append(batch.checks, snapshotCheck{
			id:       id,
			ip:       state.ip,
			policy:   state.compiledPolicy,
			revision: state.activityRevision,
			timer:    state.timer,
		})
	}
	return batch
}

func (b *snapshotBatch) read(ctx context.Context, c *Controller) {
	start := time.Now()
	conns, err := c.source.ListConnections(ctx)
	if err != nil {
		c.recordReconcileDump(start, "error")
		b.err = err
		return
	}
	c.recordReconcileDump(start, "success")
	b.connectionCount = len(conns)

	// Index the small set of targets, not the entire host table. IPs can
	// overlap while an instance is being replaced.
	byIP := make(map[netip.Addr][]*snapshotCheck, len(b.checks))
	for i := range b.checks {
		check := &b.checks[i]
		byIP[check.ip] = append(byIP[check.ip], check)
	}
	for _, conn := range conns {
		for _, check := range byIP[conn.OriginalDestinationIP] {
			if !matchesInboundConnection(check.ip, check.policy, conn) {
				continue
			}
			if check.active == nil {
				check.active = make(map[ConnectionKey]struct{})
			}
			check.active[connectionKey(conn)] = struct{}{}
		}
	}
}

func (c *Controller) applySnapshot(ctx context.Context, batch *snapshotBatch) {
	if batch.err != nil {
		c.recordControllerError("reconcile")
		c.log.Warn("auto-standby conntrack dump failed", "error", batch.err)
	}
	var writes []runtimePersistence
	c.mu.Lock()
	if batch.err != nil {
		c.snapshotFailures++
	} else {
		c.snapshotFailures = 0
		c.hasSnapshot = true
	}
	now := c.now().UTC()
	for _, check := range batch.checks {
		state := c.states[check.id]
		// A policy is compiled anew on each lifecycle refresh. Activity
		// advances the revision; a hold can replace just the timer.
		if state == nil {
			continue
		}
		state.snapshotPending = false
		if state.compiledPolicy != check.policy || state.activityRevision != check.revision || state.standbyExecuting {
			continue
		}
		var write runtimePersistence
		switch {
		case state.needsSeed:
			if batch.err == nil {
				write = c.seedLocked(state, check.active, now)
			}
		case check.timer != nil:
			if state.timer == check.timer && len(state.activeInbound) == 0 && !now.Before(*state.nextStandbyAt) {
				write = c.confirmIdleLocked(ctx, check.id, state, check.active, batch.err, batch.queues)
			}
		case batch.err == nil && state.needsReconcile():
			write = c.reconcileLocked(check.id, state, check.active, now)
		}
		if write.state != nil {
			writes = append(writes, write)
		}
	}
	c.mu.Unlock()
	for _, write := range writes {
		if err := c.persistRuntime(ctx, write); err != nil {
			c.log.Warn("auto-standby snapshot persistence failed", "instance_id", write.id, "error", err)
		}
	}
}
