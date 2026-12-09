package autostandby

import (
	"context"
	"time"

	hypotel "github.com/kernel/hypeman/lib/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

type Metrics struct {
	conntrackEventsTotal   metric.Int64Counter
	startupResyncDuration  metric.Float64Histogram
	reconcileDumpDuration  metric.Float64Histogram
	standbyAttemptsTotal   metric.Int64Counter
	holdDuration           metric.Float64Histogram
	controllerErrorsTotal  metric.Int64Counter
	guestHoldDeferrals     metric.Int64Counter
	guestHoldCheckErrors   metric.Int64Counter
	trackedInstancesGauge  metric.Int64ObservableGauge
	activeConnectionsGauge metric.Int64ObservableGauge
	standbyInFlightGauge   metric.Int64ObservableGauge
	standbyQueuedGauge     metric.Int64ObservableGauge
	tracer                 trace.Tracer
}

func newMetrics(meter metric.Meter, tracer trace.Tracer, controller *Controller) *Metrics {
	if meter == nil {
		return &Metrics{tracer: tracer}
	}

	conntrackEventsTotal, err := meter.Int64Counter(
		"hypeman_auto_standby_conntrack_events_total",
		metric.WithDescription("Total conntrack events processed by the auto-standby controller"),
	)
	if err != nil {
		return &Metrics{tracer: tracer}
	}
	startupResyncDuration, err := meter.Float64Histogram(
		"hypeman_auto_standby_startup_resync_duration_seconds",
		metric.WithDescription("Time spent rebuilding auto-standby state during controller startup"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(hypotel.CommonDurationHistogramBuckets()...),
	)
	if err != nil {
		return &Metrics{tracer: tracer}
	}
	reconcileDumpDuration, err := meter.Float64Histogram(
		"hypeman_auto_standby_reconcile_dump_duration_seconds",
		metric.WithDescription("Time spent dumping the conntrack table for an active connection reconcile"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(hypotel.CommonDurationHistogramBuckets()...),
	)
	if err != nil {
		return &Metrics{tracer: tracer}
	}
	standbyAttemptsTotal, err := meter.Int64Counter(
		"hypeman_auto_standby_standby_attempts_total",
		metric.WithDescription("Total standby attempts issued by the auto-standby controller"),
	)
	if err != nil {
		return &Metrics{tracer: tracer}
	}
	holdDuration, err := meter.Float64Histogram(
		"hypeman_auto_standby_hold_duration_seconds",
		metric.WithDescription("Time spent placing an auto-standby hold"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(hypotel.CommonDurationHistogramBuckets()...),
	)
	if err != nil {
		return &Metrics{tracer: tracer}
	}
	controllerErrorsTotal, err := meter.Int64Counter(
		"hypeman_auto_standby_controller_errors_total",
		metric.WithDescription("Total controller and observer errors encountered by auto-standby"),
	)
	if err != nil {
		return &Metrics{tracer: tracer}
	}
	guestHoldDeferrals, err := meter.Int64Counter(
		"hypeman_auto_standby_guest_hold_deferrals_total",
		metric.WithDescription("Total auto-standby attempts deferred because the guest was holding the VM"),
	)
	if err != nil {
		return &Metrics{tracer: tracer}
	}
	guestHoldCheckErrors, err := meter.Int64Counter(
		"hypeman_auto_standby_guest_hold_check_errors_total",
		metric.WithDescription("Total failed checks of the guest standby hold, by reason"),
	)
	if err != nil {
		return &Metrics{tracer: tracer}
	}
	trackedInstancesGauge, err := meter.Int64ObservableGauge(
		"hypeman_auto_standby_tracked_instances_total",
		metric.WithDescription("Tracked instances by auto-standby controller phase"),
	)
	if err != nil {
		return &Metrics{tracer: tracer}
	}
	activeConnectionsGauge, err := meter.Int64ObservableGauge(
		"hypeman_auto_standby_active_connections_total",
		metric.WithDescription("Current number of active inbound connections tracked by auto-standby"),
	)
	if err != nil {
		return &Metrics{tracer: tracer}
	}
	standbyInFlightGauge, err := meter.Int64ObservableGauge(
		"hypeman_auto_standby_standby_in_flight",
		metric.WithDescription("Standby operations currently executing"),
	)
	if err != nil {
		return &Metrics{tracer: tracer}
	}
	standbyQueuedGauge, err := meter.Int64ObservableGauge(
		"hypeman_auto_standby_standby_queued",
		metric.WithDescription("Standby attempts dispatched but waiting for an execution slot"),
	)
	if err != nil {
		return &Metrics{tracer: tracer}
	}

	m := &Metrics{
		conntrackEventsTotal:   conntrackEventsTotal,
		startupResyncDuration:  startupResyncDuration,
		reconcileDumpDuration:  reconcileDumpDuration,
		standbyAttemptsTotal:   standbyAttemptsTotal,
		holdDuration:           holdDuration,
		controllerErrorsTotal:  controllerErrorsTotal,
		guestHoldDeferrals:     guestHoldDeferrals,
		guestHoldCheckErrors:   guestHoldCheckErrors,
		trackedInstancesGauge:  trackedInstancesGauge,
		activeConnectionsGauge: activeConnectionsGauge,
		standbyInFlightGauge:   standbyInFlightGauge,
		standbyQueuedGauge:     standbyQueuedGauge,
		tracer:                 tracer,
	}

	_, _ = meter.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
		if controller == nil {
			return nil
		}
		active, countdown, ready, ineligible, totalConnections, inFlight, queued := controller.metricSnapshot()
		observer.ObserveInt64(m.trackedInstancesGauge, int64(active), metric.WithAttributes(attribute.String("phase", "active")))
		observer.ObserveInt64(m.trackedInstancesGauge, int64(countdown), metric.WithAttributes(attribute.String("phase", "idle_countdown")))
		observer.ObserveInt64(m.trackedInstancesGauge, int64(ready), metric.WithAttributes(attribute.String("phase", "ready_for_standby")))
		observer.ObserveInt64(m.trackedInstancesGauge, int64(ineligible), metric.WithAttributes(attribute.String("phase", "ineligible")))
		observer.ObserveInt64(m.activeConnectionsGauge, int64(totalConnections))
		observer.ObserveInt64(m.standbyInFlightGauge, int64(inFlight))
		observer.ObserveInt64(m.standbyQueuedGauge, int64(queued))
		return nil
	}, trackedInstancesGauge, activeConnectionsGauge, standbyInFlightGauge, standbyQueuedGauge)

	return m
}

func (c *Controller) recordConntrackEvent(event, result string) {
	if c.metrics == nil || c.metrics.conntrackEventsTotal == nil {
		return
	}
	c.metrics.conntrackEventsTotal.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("event", event),
		attribute.String("result", result),
	))
}

func (c *Controller) recordStartupResync(start time.Time, status string) {
	if c.metrics == nil || c.metrics.startupResyncDuration == nil {
		return
	}
	c.metrics.startupResyncDuration.Record(context.Background(), time.Since(start).Seconds(), metric.WithAttributes(
		attribute.String("status", status),
	))
}

func (c *Controller) recordReconcileDump(start time.Time, status string) {
	if c.metrics == nil || c.metrics.reconcileDumpDuration == nil {
		return
	}
	c.metrics.reconcileDumpDuration.Record(context.Background(), time.Since(start).Seconds(), metric.WithAttributes(
		attribute.String("status", status),
	))
}

func (c *Controller) recordStandbyAttempt(status string) {
	if c.metrics == nil || c.metrics.standbyAttemptsTotal == nil {
		return
	}
	c.metrics.standbyAttemptsTotal.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("status", status),
	))
}

func (c *Controller) recordHoldDuration(start time.Time) {
	if c.metrics == nil || c.metrics.holdDuration == nil {
		return
	}
	c.metrics.holdDuration.Record(context.Background(), time.Since(start).Seconds())
}

func (c *Controller) recordControllerError(operation string) {
	if c.metrics == nil || c.metrics.controllerErrorsTotal == nil {
		return
	}
	c.metrics.controllerErrorsTotal.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("operation", operation),
	))
}

func (c *Controller) recordGuestHoldDeferral() {
	if c.metrics == nil || c.metrics.guestHoldDeferrals == nil {
		return
	}
	c.metrics.guestHoldDeferrals.Add(context.Background(), 1)
}

func (c *Controller) recordGuestHoldCheckError(reason string) {
	if c.metrics == nil || c.metrics.guestHoldCheckErrors == nil {
		return
	}
	c.metrics.guestHoldCheckErrors.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("reason", reason),
	))
}

func (c *Controller) recordObserverError(operation string) {
	c.recordControllerError(operation)
}

func (c *Controller) metricSnapshot() (active, countdown, ready, ineligible, totalConnections, standbyInFlight, standbyQueued int) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	now := c.now().UTC()
	standbyInFlight = c.standbyInFlight
	for _, state := range c.states {
		if state.compiledPolicy == nil {
			ineligible++
			continue
		}
		totalConnections += len(state.activeInbound)
		if state.standbyRequested && !state.standbyExecuting {
			standbyQueued++
		}
		switch {
		case state.standbyRequested:
			ready++
		case len(state.activeInbound) > 0:
			active++
		case state.nextStandbyAt != nil && state.nextStandbyAt.After(now):
			countdown++
		default:
			ready++
		}
	}
	return
}
