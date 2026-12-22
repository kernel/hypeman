package autostandby

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

const (
	trackingModeConntrackEventsV4TCP = "conntrack_events_v4_tcp"
	defaultReconnectDelay            = 2 * time.Second
	defaultReconcileDelay            = 2 * time.Second
	defaultSnapshotSyncInterval      = 5 * time.Minute
	defaultMaxConcurrentStandbys     = 16
)

// ErrInstanceNotFound signals that a standby target no longer exists. The
// controller drops its tracking state instead of re-arming the idle timer.
var ErrInstanceNotFound = errors.New("instance not found")

// ErrPolicyDisabled cancels an automatic standby when the manager finds
// that the policy was disabled before it acquired the instance lock.
var ErrPolicyDisabled = errors.New("auto-standby policy disabled")

// ErrStandbyInProgress signals that a standby operation is already executing
// and can no longer be cancelled.
var ErrStandbyInProgress = errors.New("standby in progress")

// InstanceEventAction identifies an instance lifecycle change relevant to auto-standby.
type InstanceEventAction string

const (
	InstanceEventCreate  InstanceEventAction = "create"
	InstanceEventUpdate  InstanceEventAction = "update"
	InstanceEventStart   InstanceEventAction = "start"
	InstanceEventStop    InstanceEventAction = "stop"
	InstanceEventStandby InstanceEventAction = "standby"
	InstanceEventRestore InstanceEventAction = "restore"
	InstanceEventDelete  InstanceEventAction = "delete"
	InstanceEventFork    InstanceEventAction = "fork"
)

// InstanceEvent carries an instance lifecycle update into the controller.
type InstanceEvent struct {
	Action     InstanceEventAction
	InstanceID string
	Instance   *Instance
}

// InstanceStore supplies the controller with instance state, lifecycle events,
// runtime persistence, and standby actions.
type InstanceStore interface {
	ListInstances(ctx context.Context) ([]Instance, error)
	StandbyInstance(ctx context.Context, id string) error
	SetRuntime(ctx context.Context, id string, runtime *Runtime) error
	SubscribeInstanceEvents() (<-chan InstanceEvent, func(), error)
}

type ConnectionEventType string

const (
	ConnectionEventNew     ConnectionEventType = "new"
	ConnectionEventDestroy ConnectionEventType = "destroy"
)

// ConnectionEvent is a single conntrack event delivered from the host observer.
type ConnectionEvent struct {
	Type       ConnectionEventType
	Connection Connection
	ObservedAt time.Time
}

// ConnectionStream is a live conntrack event stream.
type ConnectionStream interface {
	Events() <-chan ConnectionEvent
	Errors() <-chan error
	Close() error
}

// ConnectionSource provides startup snapshots and live conntrack events.
type ConnectionSource interface {
	ListConnections(ctx context.Context) ([]Connection, error)
	OpenStream(ctx context.Context) (ConnectionStream, error)
}

// ControllerOptions configures logging, timing, and observability.
type ControllerOptions struct {
	Log                  *slog.Logger
	Meter                metric.Meter
	Tracer               trace.Tracer
	Now                  func() time.Time
	ReconnectDelay       time.Duration
	ReconcileDelay       time.Duration
	SnapshotSyncInterval time.Duration
	// MaxConcurrentStandbys caps how many standby operations run at once.
	// Standby writes the VM's memory snapshot to disk, so the cap bounds
	// concurrent snapshot IO. Defaults to 16 when unset.
	MaxConcurrentStandbys int
	// MaxHold caps how long a hold lasts. Zero or negative holds for the full
	// idle timeout.
	MaxHold time.Duration
}

type controllerState struct {
	// runtimeMu orders metadata writes; runtimeRevision invalidates writes that
	// have been superseded before they acquire the mutex.
	runtimeMu       sync.Mutex
	runtimeRevision uint64

	instance         Instance
	compiledPolicy   *compiledPolicy
	ip               netip.Addr
	needsSeed        bool
	snapshotPending  bool
	inventoryMiss    bool
	activityRevision uint64
	activeInbound    map[ConnectionKey]struct{}
	idleTimeout      time.Duration
	idleSince        *time.Time
	lastInboundAt    *time.Time
	nextStandbyAt    *time.Time
	holdUntil        time.Time
	timer            *time.Timer
	standbyRequested bool
	standbyExecuting bool
}

type runtimePersistence struct {
	id         string
	state      *controllerState
	revision   uint64
	runtime    *Runtime
	bestEffort bool
	operation  string
}

// Controller decides when eligible instances should transition to standby.
type Controller struct {
	store   InstanceStore
	source  ConnectionSource
	log     *slog.Logger
	now     func() time.Time
	tracer  trace.Tracer
	metrics *Metrics

	reconnectDelay       time.Duration
	reconcileDelay       time.Duration
	snapshotSyncInterval time.Duration
	maxHold              time.Duration
	timerFired           chan struct{}
	streamReady          chan ConnectionStream
	standbySlots         chan struct{}
	standbyReady         chan string
	standbyWG            sync.WaitGroup

	// mu guards in-memory state only and must never be held across metadata
	// or conntrack I/O; HoldStandby latency depends on it.
	mu                sync.RWMutex
	states            map[string]*controllerState
	standbyInFlight   int
	observerConnected bool
	lastObserverErr   error
	snapshotFailures  int
	hasSnapshot       bool
}

// NewController creates a new event-driven auto-standby controller.
func NewController(store InstanceStore, source ConnectionSource, opts ControllerOptions) *Controller {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	reconnectDelay := opts.ReconnectDelay
	if reconnectDelay <= 0 {
		reconnectDelay = defaultReconnectDelay
	}
	reconcileDelay := opts.ReconcileDelay
	if reconcileDelay <= 0 {
		reconcileDelay = defaultReconcileDelay
	}
	snapshotSyncInterval := opts.SnapshotSyncInterval
	if snapshotSyncInterval <= 0 {
		snapshotSyncInterval = defaultSnapshotSyncInterval
	}
	maxConcurrentStandbys := opts.MaxConcurrentStandbys
	if maxConcurrentStandbys <= 0 {
		maxConcurrentStandbys = defaultMaxConcurrentStandbys
	}

	c := &Controller{
		store:                store,
		source:               source,
		log:                  log,
		now:                  now,
		tracer:               opts.Tracer,
		reconnectDelay:       reconnectDelay,
		reconcileDelay:       reconcileDelay,
		snapshotSyncInterval: snapshotSyncInterval,
		maxHold:              opts.MaxHold,
		timerFired:           make(chan struct{}, 1),
		streamReady:          make(chan ConnectionStream, 4),
		standbySlots:         make(chan struct{}, maxConcurrentStandbys),
		states:               make(map[string]*controllerState),
	}
	c.metrics = newMetrics(opts.Meter, opts.Tracer, c)
	return c
}

type eventQueues struct {
	connections <-chan ConnectionEvent
	instances   <-chan InstanceEvent
}

// Run starts the controller and blocks until ctx is cancelled.
func (c *Controller) Run(ctx context.Context) error {
	log := c.log.With("tracking_mode", trackingModeConntrackEventsV4TCP)
	log.Info("auto-standby controller started", "snapshot_sync_interval", c.snapshotSyncInterval, "max_concurrent_standbys", cap(c.standbySlots))

	// Workers outlive individual loop iterations; cancel them when the
	// loop exits for any reason (not just ctx) and wait for in-flight work.
	workerCtx, cancelWorkers := context.WithCancel(ctx)
	c.standbyReady = make(chan string)
	defer c.stopAllTimers()
	defer c.standbyWG.Wait()
	defer cancelWorkers()

	var stream ConnectionStream
	if c.source != nil {
		initialStream, err := c.source.OpenStream(workerCtx)
		if err != nil {
			c.setObserverError(err)
			c.recordObserverError("connect")
			log.Warn("auto-standby conntrack subscription failed", "error", err)
			go c.reconnectStream(workerCtx)
		} else {
			stream = initialStream
			c.setObserverConnected(true)
		}
	}

	instanceEvents, unsubscribe, err := c.store.SubscribeInstanceEvents()
	if err != nil {
		return err
	}
	defer unsubscribe()
	defer func() {
		if stream != nil {
			_ = stream.Close()
		}
	}()
	if err := c.startupResync(ctx); err != nil {
		c.recordControllerError("startup_resync")
		c.log.Warn("auto-standby startup resync failed", "error", err)
	}

	snapshotTicker := time.NewTicker(c.snapshotSyncInterval)
	defer snapshotTicker.Stop()
	reconcileTicker := time.NewTicker(c.reconcileDelay)
	defer reconcileTicker.Stop()

	// Only the loop applies results. Events received during a dump coalesce
	// into the next batch, whose read starts after those events.
	done := make(chan *snapshotBatch, 1)
	var reading, pending, reconcile bool
	for {
		if pending && !reading {
			batch := c.planSnapshot(reconcile)
			pending, reconcile = false, false
			if len(batch.checks) > 0 {
				reading = true
				c.standbyWG.Go(func() {
					batch.read(workerCtx, c)
					done <- batch
				})
			}
		}
		var streamEvents <-chan ConnectionEvent
		var streamErrors <-chan error
		if stream != nil {
			streamEvents = stream.Events()
			streamErrors = stream.Errors()
		}

		queues := eventQueues{connections: streamEvents, instances: instanceEvents}
		select {
		case <-ctx.Done():
			return nil
		case replacement := <-c.streamReady:
			if stream != nil {
				_ = stream.Close()
			}
			stream = replacement
			log.Info("auto-standby conntrack subscription restored")
			c.setObserverConnected(true)
			if err := c.loadInventory(ctx); err != nil {
				c.recordControllerError("startup_resync")
				log.Warn("auto-standby resync after subscription restore failed", "error", err)
			}
			pending = true
		case err := <-streamErrors:
			if err == nil {
				continue
			}
			c.setObserverError(err)
			c.recordObserverError("stream")
			log.Warn("auto-standby conntrack subscription failed", "error", err)
			if stream != nil {
				_ = stream.Close()
				stream = nil
			}
			go c.reconnectStream(workerCtx)
		case event, ok := <-streamEvents:
			if !ok {
				if stream != nil {
					_ = stream.Close()
					stream = nil
				}
				c.setObserverError(errors.New("conntrack stream closed"))
				c.recordObserverError("stream_closed")
				go c.reconnectStream(workerCtx)
				continue
			}
			c.handleConnectionEvent(ctx, event)
		case event, ok := <-instanceEvents:
			if !ok {
				return nil
			}
			c.processInstanceEvent(ctx, event)
			pending = true
		case <-c.timerFired:
			// One wake covers all expired timers, including bursts larger than the channel.
			pending = true
		case batch := <-done:
			reading = false
			if c.afterDrain(workerCtx, queues, func() { c.applySnapshot(workerCtx, batch) }) {
				pending = true
			}
		case id := <-c.standbyReady:
			if c.afterDrain(workerCtx, queues, func() { c.startStandby(workerCtx, id) }) {
				pending = true
			}
		case <-reconcileTicker.C:
			pending, reconcile = true, true
		case <-snapshotTicker.C:
			if err := c.loadInventory(ctx); err != nil {
				c.recordControllerError("snapshot_sync")
				log.Warn("auto-standby periodic snapshot sync failed", "error", err)
			}
			pending = true
		}
	}
}

// Describe returns the current diagnostic view for an instance.
func (c *Controller) Describe(inst Instance) StatusSnapshot {
	snapshot := StatusSnapshot{
		Supported:    c != nil,
		Configured:   inst.AutoStandby != nil,
		Enabled:      inst.AutoStandby != nil && inst.AutoStandby.Enabled,
		TrackingMode: trackingModeConntrackEventsV4TCP,
	}
	if c == nil {
		snapshot.Status = StatusUnsupported
		snapshot.Reason = ReasonUnsupportedPlatform
		return snapshot
	}
	if inst.AutoStandby != nil {
		snapshot.IdleTimeout = inst.AutoStandby.IdleTimeout
	}

	if inst.AutoStandby == nil {
		snapshot.Status = StatusDisabled
		snapshot.Reason = ReasonPolicyMissing
		return snapshot
	}
	if !inst.AutoStandby.Enabled {
		snapshot.Status = StatusDisabled
		snapshot.Reason = ReasonPolicyDisabled
		return snapshot
	}
	if inst.State != StateRunning {
		snapshot.Status = StatusIneligible
		snapshot.Reason = ReasonInstanceNotRunning
		return snapshot
	}
	if !inst.NetworkEnabled {
		snapshot.Status = StatusIneligible
		snapshot.Reason = ReasonNetworkDisabled
		return snapshot
	}
	if inst.IP == "" {
		snapshot.Status = StatusIneligible
		snapshot.Reason = ReasonMissingIP
		return snapshot
	}
	if inst.HasVGPU {
		snapshot.Status = StatusIneligible
		snapshot.Reason = ReasonHasVGPU
		return snapshot
	}

	snapshot.Eligible = true

	var (
		activeInboundCount int
		idleSince          *time.Time
		lastInboundAt      *time.Time
		nextStandbyAt      *time.Time
		holdUntil          time.Time
		standbyRequested   bool
		hasState           bool
	)

	c.mu.RLock()
	state := c.states[inst.ID]
	observerFailed := !c.observerConnected && c.lastObserverErr != nil
	// Tolerate a single failed refresh, but not a failed initial read.
	dumpFailed := c.snapshotFailures >= 2 || (!c.hasSnapshot && c.snapshotFailures > 0)
	if state != nil {
		hasState = true
		activeInboundCount = len(state.activeInbound)
		idleSince = cloneTimePtr(state.idleSince)
		lastInboundAt = cloneTimePtr(state.lastInboundAt)
		nextStandbyAt = cloneTimePtr(state.nextStandbyAt)
		holdUntil = state.holdUntil
		standbyRequested = state.standbyRequested
	}
	c.mu.RUnlock()

	if hasState {
		snapshot.ActiveInboundCount = activeInboundCount
		snapshot.IdleSince = idleSince
		snapshot.LastInboundActivityAt = lastInboundAt
		snapshot.NextStandbyAt = nextStandbyAt
		if holdUntil.After(c.now().UTC()) {
			snapshot.HoldUntil = cloneTimePtr(&holdUntil)
		}
		if nextStandbyAt != nil {
			remaining := nextStandbyAt.Sub(c.now().UTC())
			if remaining < 0 {
				remaining = 0
			}
			snapshot.CountdownRemaining = &remaining
		}
		if standbyRequested {
			snapshot.Status = StatusStandbyRequested
			snapshot.Reason = ReasonReadyForStandby
			return snapshot
		}
	}

	if observerFailed || dumpFailed {
		snapshot.Status = StatusError
		snapshot.Reason = ReasonObserverError
		return snapshot
	}
	if hasState && activeInboundCount > 0 {
		snapshot.Status = StatusActive
		snapshot.Reason = ReasonActiveInbound
		return snapshot
	}
	if hasState && nextStandbyAt != nil {
		if nextStandbyAt.After(c.now().UTC()) {
			snapshot.Status = StatusIdleCountdown
			snapshot.Reason = ReasonIdleTimeoutNotElapsed
			return snapshot
		}
		snapshot.Status = StatusReadyForStandby
		snapshot.Reason = ReasonReadyForStandby
		return snapshot
	}

	snapshot.Status = StatusIdleCountdown
	snapshot.Reason = ReasonIdleTimeoutNotElapsed
	return snapshot
}

// HoldStandby guarantees the controller will not put the instance into
// standby before now + the policy idle timeout, capped at MaxHold, and cancels
// any queued standby attempt. The idle countdown itself is untouched. Each
// hold replaces the instance's previous one, so a hold placed under a shorter
// idle timeout moves an earlier, longer deadline in. It fails with
// ErrStandbyInProgress once a standby operation is executing, and is a no-op
// for instances that cannot auto-standby at all (unconfigured, disabled, or
// ineligible).
func (c *Controller) HoldStandby(_ context.Context, inst Instance) (StatusSnapshot, error) {
	defer c.recordHoldDuration(time.Now())
	now := c.now().UTC()

	c.mu.Lock()
	state := c.states[inst.ID]
	if state != nil && state.standbyExecuting {
		c.mu.Unlock()
		return StatusSnapshot{}, ErrStandbyInProgress
	}

	idleTimeout := time.Duration(0)
	if state != nil && state.compiledPolicy != nil {
		idleTimeout = state.idleTimeout
	} else if eligible(inst) {
		compiled, err := compilePolicy(inst.AutoStandby)
		if err != nil {
			c.mu.Unlock()
			return StatusSnapshot{}, err
		}
		idleTimeout = compiled.idleTimeout
		// The instance may not be seeded yet (e.g. a hold racing controller
		// startup); record the hold on a bare state so the seeding resync
		// arms its timer no earlier than hold_until.
		state = c.ensureStateLocked(inst.ID)
	}
	if idleTimeout <= 0 {
		c.mu.Unlock()
		return c.Describe(inst), nil
	}

	// The newest hold wins. A caller holding under a shorter idle timeout is
	// asking for a shorter deadline, and there is no release endpoint, so
	// keeping the earlier longer one would pin the instance awake until it
	// lapsed on its own.
	holdFor := idleTimeout
	if c.maxHold > 0 {
		holdFor = min(holdFor, c.maxHold)
	}
	holdUntil := now.Add(holdFor)
	state.holdUntil = holdUntil
	state.standbyRequested = false
	if state.compiledPolicy != nil {
		c.armTimerLocked(inst.ID, state, now)
	}
	c.mu.Unlock()

	c.log.Info("auto-standby hold placed", "instance_id", inst.ID, "instance_name", inst.Name, "hold_until", holdUntil)
	return c.Describe(inst), nil
}

func (c *Controller) startupResync(ctx context.Context) error {
	start := c.now()
	ctx, span := c.startSpan(ctx, "AutoStandbyStartupResync")
	defer func() {
		if span != nil {
			span.End()
		}
	}()

	if err := c.loadInventory(ctx); err != nil {
		c.recordStartupResync(start, "error")
		recordSpanError(span, err)
		return err
	}
	batch := c.planSnapshot(false)
	if len(batch.checks) > 0 {
		batch.read(ctx, c)
		c.applySnapshot(ctx, batch)
	}
	if batch.err != nil {
		c.recordStartupResync(start, "error")
		recordSpanError(span, batch.err)
		return batch.err
	}
	c.mu.RLock()
	count := len(c.states)
	c.mu.RUnlock()
	c.log.Info("auto-standby startup resync seeded state", "instance_count", count, "current_connection_count", batch.connectionCount)
	c.recordStartupResync(start, "success")
	return nil
}

func (c *Controller) loadInventory(ctx context.Context) error {
	instances, err := c.store.ListInstances(ctx)
	if err != nil {
		return err
	}
	// A full lifecycle queue can lose deletes. Only a successful inventory
	// can tell us which timers and queued standby requests to discard.
	present := make(map[string]bool, len(instances))
	for _, inst := range instances {
		present[inst.ID] = true
		if err := c.trackInstance(ctx, inst); err != nil {
			c.log.Warn("auto-standby snapshot sync failed for instance", "instance_id", inst.ID, "error", err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for id, state := range c.states {
		// A metadata scan can omit a live instance on a transient stat error.
		if !present[id] && state.inventoryMiss && !state.standbyExecuting && !state.holdUntil.After(now) {
			c.removeStateLocked(id)
			continue
		}
		state.inventoryMiss = !present[id]
	}
	return nil
}

func (c *Controller) processInstanceEvent(ctx context.Context, event InstanceEvent) {
	if err := c.handleInstanceEvent(ctx, event); err != nil {
		c.recordObserverError("instance_event")
		c.log.Warn("auto-standby instance event handling failed", "action", event.Action, "instance_id", event.InstanceID, "error", err)
	}
}

// Give each queue its own budget so a busy stream cannot crowd out the
// other. Include the one producer that can be blocked beyond each buffer.
// Lifecycle changes need another snapshot.
func (c *Controller) afterDrain(ctx context.Context, q eventQueues, commit func()) bool {
	var writes []runtimePersistence
	changed := false
instances:
	for range cap(q.instances) + 1 {
		select {
		case event, ok := <-q.instances:
			if !ok {
				break instances
			}
			c.processInstanceEvent(ctx, event)
			changed = true
		default:
			break instances
		}
	}
connections:
	for range cap(q.connections) + 1 {
		select {
		case event, ok := <-q.connections:
			if !ok {
				break connections
			}
			writes = append(writes, c.recordConnectionEvent(ctx, event)...)
		default:
			break connections
		}
	}
	commit()
	for _, write := range writes {
		_ = c.persistRuntime(ctx, write)
	}
	return changed
}

func (c *Controller) handleInstanceEvent(ctx context.Context, event InstanceEvent) error {
	if event.Action == InstanceEventDelete {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.removeStateLocked(event.InstanceID)
		return nil
	}
	if event.Instance == nil {
		return nil
	}

	return c.trackInstance(ctx, *event.Instance)
}

// Install the policy immediately so traffic during the dump is observed.
// Wait for the snapshot before trusting an idle timestamp from disk.
func (c *Controller) trackInstance(ctx context.Context, inst Instance) error {
	var policy *compiledPolicy
	var ip netip.Addr
	if eligible(inst) {
		var err error
		policy, err = compilePolicy(inst.AutoStandby)
		if err != nil {
			return err
		}
		ip, err = netip.ParseAddr(inst.IP)
		if err != nil {
			return fmt.Errorf("parse instance IP %q: %w", inst.IP, err)
		}
	}

	c.mu.Lock()
	state := c.ensureStateLocked(inst.ID)
	state.inventoryMiss = false
	if state.standbyExecuting {
		c.mu.Unlock()
		return nil
	}
	if state.ip != ip {
		state.activeInbound = nil
	}
	state.instance = cloneInstance(inst)
	var persistence runtimePersistence
	if policy == nil {
		hadRuntime := inst.Runtime != nil || state.idleSince != nil || state.lastInboundAt != nil
		c.clearStateLocked(state)
		if hadRuntime {
			persistence = c.stageRuntimePersistenceLocked(inst.ID, state, nil, false, "refresh disabled instance")
		}
	} else {
		state.ip = ip
		state.compiledPolicy = policy
		state.idleTimeout = policy.idleTimeout
		state.needsSeed = true
		state.standbyRequested = false
		// Keep a known idle deadline visible. It cannot dispatch until seeded.
		c.armTimerLocked(inst.ID, state, c.now().UTC())
	}
	c.mu.Unlock()
	return c.persistRuntime(ctx, persistence)
}

func (c *Controller) seedLocked(state *controllerState, activeSet map[ConnectionKey]struct{}, now time.Time) runtimePersistence {
	inst := state.instance
	// A flow observed open can outlive a persisted idle timestamp. Until a
	// complete seed sees it gone, we can't know when the instance went idle.
	wasActive := state.idleSince == nil && state.lastInboundAt != nil
	state.needsSeed = false
	state.activeInbound = activeSet
	runtime := cloneRuntime(inst.Runtime)
	if runtime != nil && runtime.LastInboundActivityAt != nil && (state.lastInboundAt == nil || runtime.LastInboundActivityAt.After(*state.lastInboundAt)) {
		state.lastInboundAt = cloneTimePtr(runtime.LastInboundActivityAt)
	}
	if len(activeSet) > 0 {
		state.idleSince = nil
		if state.lastInboundAt == nil {
			state.lastInboundAt = &now
		}
		c.cancelTimerLocked(state)
		return c.stageRuntimePersistenceLocked(inst.ID, state, &Runtime{
			LastInboundActivityAt: cloneTimePtr(state.lastInboundAt),
		}, false, "refresh active instance")
	}

	var persistence runtimePersistence
	if runtime != nil && runtime.IdleSince != nil {
		stale := state.idleSince != nil && state.idleSince.After(*runtime.IdleSince)
		if wasActive {
			state.idleSince = &now
			stale = true
		}
		if stale {
			persistence = c.stageRuntimePersistenceLocked(inst.ID, state, &Runtime{
				IdleSince:             cloneTimePtr(state.idleSince),
				LastInboundActivityAt: cloneTimePtr(state.lastInboundAt),
			}, true, "repair stale refresh")
		} else {
			state.idleSince = cloneTimePtr(runtime.IdleSince)
			state.lastInboundAt = cloneTimePtr(runtime.LastInboundActivityAt)
		}
	} else {
		state.idleSince = &now
		persistence = c.stageRuntimePersistenceLocked(inst.ID, state, &Runtime{
			IdleSince:             cloneTimePtr(state.idleSince),
			LastInboundActivityAt: cloneTimePtr(state.lastInboundAt),
		}, true, "refresh idle instance")
	}
	c.armTimerLocked(inst.ID, state, now)
	return persistence
}

func (s *controllerState) noteActivity() {
	s.activityRevision++
	// The in-flight snapshot will be discarded and may be the only evidence
	// of another flow. Don't start an idle window from a partial set.
	if s.snapshotPending {
		s.needsSeed = true
	}
}

func (c *Controller) handleConnectionEvent(ctx context.Context, event ConnectionEvent) {
	for _, write := range c.recordConnectionEvent(ctx, event) {
		_ = c.persistRuntime(ctx, write)
	}
}

func (c *Controller) recordConnectionEvent(ctx context.Context, event ConnectionEvent) []runtimePersistence {
	ctx, span := c.startSpan(ctx, "AutoStandbyHandleConntrackEvent",
		attribute.String("event", string(event.Type)),
	)
	defer func() {
		if span != nil {
			span.End()
		}
	}()

	if event.ObservedAt.IsZero() {
		event.ObservedAt = c.now().UTC()
	}
	c.recordConntrackEvent(string(event.Type), "received")

	var persistences []runtimePersistence
	key := connectionKey(event.Connection)
	c.mu.Lock()
	for id, state := range c.states {
		if state.compiledPolicy == nil || state.ip != event.Connection.OriginalDestinationIP {
			continue
		}
		switch {
		case event.Type == ConnectionEventNew && event.Connection.TCPState.Active():
			if !matchesInboundConnection(state.ip, state.compiledPolicy, event.Connection) {
				continue
			}
			state.noteActivity()
			if state.activeInbound == nil {
				state.activeInbound = make(map[ConnectionKey]struct{})
			}
			state.activeInbound[key] = struct{}{}
			state.idleSince = nil
			state.lastInboundAt = cloneTimePtr(&event.ObservedAt)
			state.standbyRequested = false
			c.cancelTimerLocked(state)
			persistences = append(persistences, c.stageRuntimePersistenceLocked(id, state, &Runtime{
				LastInboundActivityAt: cloneTimePtr(state.lastInboundAt),
			}, true, "record inbound activity"))
			c.log.Info("auto-standby inbound activity observed", "instance_id", id, "active_inbound_connections", len(state.activeInbound))
		case event.Type == ConnectionEventDestroy || event.Type == ConnectionEventNew:
			// An update to a terminal TCP state closes the flow before DESTROY arrives.
			if _, ok := state.activeInbound[key]; !ok {
				continue
			}
			state.noteActivity()
			delete(state.activeInbound, key)
			// Until a seed succeeds, the stream can be missing older flows.
			if len(state.activeInbound) > 0 || state.needsSeed {
				continue
			}
			idleSince := event.ObservedAt.UTC()
			state.idleSince = &idleSince
			state.standbyRequested = false
			c.armTimerLocked(id, state, idleSince)
			persistences = append(persistences, c.stageRuntimePersistenceLocked(id, state, &Runtime{
				IdleSince:             cloneTimePtr(state.idleSince),
				LastInboundActivityAt: cloneTimePtr(state.lastInboundAt),
			}, true, "start idle countdown"))
			c.log.Info("auto-standby idle countdown started", "instance_id", id, "idle_timeout", state.idleTimeout)
		}
	}
	c.mu.Unlock()
	return persistences
}

// A confirmation must come from a read started after the deadline. A failed
// read restarts the countdown rather than assuming the instance is idle.
func (c *Controller) confirmIdleLocked(ctx context.Context, id string, state *controllerState, activeSet map[ConnectionKey]struct{}, err error) runtimePersistence {
	if err != nil {
		idleSince := c.now().UTC()
		state.idleSince = &idleSince
		c.armTimerLocked(id, state, idleSince)
		persistence := c.stageRuntimePersistenceLocked(id, state, &Runtime{
			IdleSince:             cloneTimePtr(state.idleSince),
			LastInboundActivityAt: cloneTimePtr(state.lastInboundAt),
		}, true, "recover from unconfirmed standby")
		c.recordControllerError("standby_confirm")
		c.log.Warn("auto-standby could not confirm idle before standby", "instance_id", id, "error", err)
		return persistence
	}
	if len(activeSet) > 0 {
		now := c.now().UTC()
		state.activeInbound = activeSet
		state.idleSince = nil
		state.lastInboundAt = &now
		c.cancelTimerLocked(state)
		c.log.Info("auto-standby skipped standby, conntrack still reports inbound connections", "instance_id", id, "active_inbound_connections", len(activeSet))
		return c.stageRuntimePersistenceLocked(id, state, &Runtime{
			LastInboundActivityAt: cloneTimePtr(state.lastInboundAt),
		}, true, "record standby confirmation activity")
	}
	c.cancelTimerLocked(state)
	state.standbyRequested = true
	instanceName := state.instance.Name

	c.log.Info("auto-standby standby timer fired", "instance_id", id, "instance_name", instanceName)

	c.standbyWG.Go(func() {
		select {
		case c.standbySlots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		if c.standbyReady == nil {
			c.startStandby(ctx, id)
			return
		}
		select {
		case c.standbyReady <- id:
		case <-ctx.Done():
			<-c.standbySlots
		}
	})
	return runtimePersistence{}
}

// Commit on the event loop after a slot opens, not on the worker. An event
// cannot be between receive and application when we check the target here.
func (c *Controller) startStandby(ctx context.Context, id string) {
	c.mu.Lock()
	state := c.states[id]
	if ctx.Err() != nil || state == nil || state.compiledPolicy == nil || len(state.activeInbound) > 0 || !state.standbyRequested || state.standbyExecuting {
		c.mu.Unlock()
		<-c.standbySlots
		return
	}
	// standbyExecuting survives state refreshes (which reset standbyRequested),
	// so resyncs racing a running standby cannot dispatch a duplicate worker.
	state.standbyExecuting = true
	idleTimeout := state.idleTimeout
	instanceName := state.instance.Name
	c.standbyInFlight++
	c.mu.Unlock()
	c.standbyWG.Go(func() {
		defer func() { <-c.standbySlots }()
		c.executeStandby(ctx, id, instanceName, idleTimeout)
	})
}

func (c *Controller) executeStandby(ctx context.Context, id, instanceName string, idleTimeout time.Duration) {
	ctx, span := c.startSpan(ctx, "AutoStandbyStandbyAttempt", attribute.String("instance_id", id))
	if span != nil {
		defer span.End()
	}
	defer func() {
		c.mu.Lock()
		if state := c.states[id]; state != nil {
			state.standbyExecuting = false
		}
		c.standbyInFlight--
		c.mu.Unlock()
	}()

	err := c.store.StandbyInstance(ctx, id)
	if err != nil && !errors.Is(err, ErrPolicyDisabled) {
		recordSpanError(span, err)
		c.recordStandbyAttempt("error")
		c.recordControllerError("standby")

		c.mu.Lock()
		if errors.Is(err, ErrInstanceNotFound) {
			c.log.Info("auto-standby target instance no longer exists, dropping state", "instance_id", id, "instance_name", instanceName)
			c.removeStateLocked(id)
			c.mu.Unlock()
			return
		}
		c.log.Warn("auto-standby standby attempt failed", "instance_id", id, "instance_name", instanceName, "error", err)
		state := c.states[id]
		if state == nil {
			c.mu.Unlock()
			return
		}
		state.standbyRequested = false
		// Inbound activity that arrived during the attempt owns the state
		// now; the reconcile/destroy flow restarts the countdown once the
		// connections drain.
		if len(state.activeInbound) > 0 {
			c.mu.Unlock()
			return
		}
		idleSince := c.now().UTC()
		state.idleSince = &idleSince
		c.armTimerLocked(id, state, idleSince)
		persistence := c.stageRuntimePersistenceLocked(id, state, &Runtime{
			IdleSince:             cloneTimePtr(state.idleSince),
			LastInboundActivityAt: cloneTimePtr(state.lastInboundAt),
		}, true, "recover from standby failure")
		c.mu.Unlock()
		_ = c.persistRuntime(ctx, persistence)
		return
	}

	if err == nil {
		c.recordStandbyAttempt("success")
		c.log.Info("instance entered standby due to inbound inactivity", "instance_id", id, "instance_name", instanceName, "idle_timeout", idleTimeout)
	}

	c.mu.Lock()
	state := c.states[id]
	var persistence runtimePersistence
	if state != nil {
		c.clearStateLocked(state)
		persistence = c.stageRuntimePersistenceLocked(id, state, nil, true, "clear after standby")
	}
	c.mu.Unlock()
	_ = c.persistRuntime(ctx, persistence)
}

// needsReconcile reports whether lost conntrack events could leave the
// instance in the wrong state: it is believed busy, or it is waiting for a
// standby worker, which acts on in-memory state alone. An executing standby
// owns the state until it finishes.
func (s *controllerState) needsReconcile() bool {
	return len(s.activeInbound) > 0 || s.standbyRequested
}

func (c *Controller) reconcileLocked(id string, state *controllerState, activeSet map[ConnectionKey]struct{}, now time.Time) runtimePersistence {
	wasActive := len(state.activeInbound) > 0
	switch {
	case len(activeSet) > 0 && wasActive:
		state.activeInbound = activeSet
		state.standbyRequested = false
		return runtimePersistence{}
	case len(activeSet) > 0:
		state.activeInbound = activeSet
		state.standbyRequested = false
		state.idleSince = nil
		state.lastInboundAt = &now
		c.cancelTimerLocked(state)
		c.log.Info("auto-standby cancelled queued standby, conntrack reports inbound connections", "instance_id", id, "active_inbound_connections", len(activeSet))
		return c.stageRuntimePersistenceLocked(id, state, &Runtime{
			LastInboundActivityAt: cloneTimePtr(state.lastInboundAt),
		}, true, "record reconcile activity")
	case wasActive:
		state.activeInbound = activeSet
		state.standbyRequested = false
		state.idleSince = &now
		c.armTimerLocked(id, state, now)
		c.log.Info("auto-standby idle countdown started after active connection reconcile", "instance_id", id, "idle_timeout", state.idleTimeout)
		return c.stageRuntimePersistenceLocked(id, state, &Runtime{
			IdleSince:             cloneTimePtr(state.idleSince),
			LastInboundActivityAt: cloneTimePtr(state.lastInboundAt),
		}, true, "start idle countdown after reconcile")
	default:
		// Still idle and still queued: leave the pending standby alone.
		return runtimePersistence{}
	}
}

func (c *Controller) reconnectStream(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		stream, err := c.source.OpenStream(ctx)
		if err == nil {
			select {
			case c.streamReady <- stream:
			case <-ctx.Done():
				_ = stream.Close()
			}
			return
		}

		c.setObserverError(err)
		c.recordObserverError("reconnect")
		c.log.Warn("auto-standby conntrack subscription reconnect failed", "error", err)

		timer := time.NewTimer(c.reconnectDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *Controller) ensureStateLocked(id string) *controllerState {
	state, ok := c.states[id]
	if !ok {
		state = &controllerState{}
		c.states[id] = state
	}
	return state
}

func (c *Controller) removeStateLocked(id string) {
	state := c.states[id]
	if state != nil {
		c.cancelTimerLocked(state)
	}
	delete(c.states, id)
}

func (c *Controller) clearStateLocked(state *controllerState) {
	state.needsSeed = false
	state.compiledPolicy = nil
	state.activeInbound = nil
	state.idleTimeout = 0
	state.idleSince = nil
	state.lastInboundAt = nil
	state.nextStandbyAt = nil
	state.holdUntil = time.Time{}
	state.standbyRequested = false
	c.cancelTimerLocked(state)
}

func (c *Controller) armTimerLocked(id string, state *controllerState, now time.Time) {
	if state.idleSince == nil || state.idleTimeout <= 0 {
		c.cancelTimerLocked(state)
		return
	}

	when := state.idleSince.Add(state.idleTimeout)
	if state.holdUntil.After(when) {
		when = state.holdUntil
	}
	delay := when.Sub(now)
	if delay < 0 {
		delay = 0
	}

	c.cancelTimerLocked(state)
	state.nextStandbyAt = &when
	c.log.Debug("auto-standby standby timer armed", "instance_id", id, "next_standby_at", when, "idle_timeout", state.idleTimeout)
	state.timer = time.AfterFunc(delay, func() {
		select {
		case c.timerFired <- struct{}{}:
		default:
		}
	})
}

func (c *Controller) cancelTimerLocked(state *controllerState) {
	if state.timer != nil {
		state.timer.Stop()
		c.log.Debug("auto-standby standby timer cancelled", "instance_id", state.instance.ID)
		state.timer = nil
	}
	state.nextStandbyAt = nil
}

func (c *Controller) stopAllTimers() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, state := range c.states {
		c.cancelTimerLocked(state)
	}
}

func (c *Controller) stageRuntimePersistenceLocked(id string, state *controllerState, runtime *Runtime, bestEffort bool, operation string) runtimePersistence {
	state.runtimeRevision++
	return runtimePersistence{
		id:         id,
		state:      state,
		revision:   state.runtimeRevision,
		runtime:    runtime,
		bestEffort: bestEffort,
		operation:  operation,
	}
}

func (c *Controller) persistRuntime(ctx context.Context, persistence runtimePersistence) error {
	if persistence.state == nil {
		return nil
	}

	persistence.state.runtimeMu.Lock()
	defer persistence.state.runtimeMu.Unlock()

	c.mu.RLock()
	current := c.states[persistence.id] == persistence.state && persistence.state.runtimeRevision == persistence.revision
	c.mu.RUnlock()
	if !current {
		return nil
	}

	err := c.store.SetRuntime(ctx, persistence.id, persistence.runtime)
	if err != nil && persistence.bestEffort {
		c.recordControllerError("persist_runtime")
		c.log.Warn("auto-standby failed to persist runtime", "instance_id", persistence.id, "operation", persistence.operation, "error", err)
		return nil
	}
	return err
}

func (c *Controller) setObserverConnected(connected bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.observerConnected = connected
	if connected {
		c.lastObserverErr = nil
	}
}

func (c *Controller) setObserverError(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.observerConnected = false
	c.lastObserverErr = err
}

type ConnectionKey struct {
	OriginalSourceIP        netip.Addr
	OriginalSourcePort      uint16
	OriginalDestinationIP   netip.Addr
	OriginalDestinationPort uint16
}

func connectionKey(conn Connection) ConnectionKey {
	return ConnectionKey{
		OriginalSourceIP:        conn.OriginalSourceIP,
		OriginalSourcePort:      conn.OriginalSourcePort,
		OriginalDestinationIP:   conn.OriginalDestinationIP,
		OriginalDestinationPort: conn.OriginalDestinationPort,
	}
}

func cloneRuntime(runtime *Runtime) *Runtime {
	if runtime == nil {
		return nil
	}
	return &Runtime{
		IdleSince:             cloneTimePtr(runtime.IdleSince),
		LastInboundActivityAt: cloneTimePtr(runtime.LastInboundActivityAt),
	}
}

func cloneInstance(inst Instance) Instance {
	cloned := inst
	cloned.AutoStandby = clonePolicy(inst.AutoStandby)
	cloned.Runtime = cloneRuntime(inst.Runtime)
	return cloned
}

func clonePolicy(policy *Policy) *Policy {
	if policy == nil {
		return nil
	}
	out := &Policy{
		Enabled:     policy.Enabled,
		IdleTimeout: policy.IdleTimeout,
	}
	if len(policy.IgnoreSourceCIDRs) > 0 {
		out.IgnoreSourceCIDRs = append([]string(nil), policy.IgnoreSourceCIDRs...)
	}
	if len(policy.IgnoreDestinationPorts) > 0 {
		out.IgnoreDestinationPorts = append([]uint16(nil), policy.IgnoreDestinationPorts...)
	}
	return out
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	copied := t.UTC()
	return &copied
}

func eligible(inst Instance) bool {
	if inst.State != StateRunning {
		return false
	}
	if !inst.NetworkEnabled || inst.IP == "" || inst.HasVGPU {
		return false
	}
	return inst.AutoStandby != nil && inst.AutoStandby.Enabled
}

func (c *Controller) startSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if c.tracer == nil {
		return ctx, nil
	}
	return c.tracer.Start(ctx, name, trace.WithAttributes(attrs...))
}

func recordSpanError(span trace.Span, err error) {
	if span == nil || err == nil {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}
