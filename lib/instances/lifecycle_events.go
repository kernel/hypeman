package instances

import (
	"context"
	"sync"
)

const defaultLifecycleEventBufferSize = 256

// LifecycleEventConsumer identifies the internal consumer of lifecycle events.
// Keep this set bounded for observability label safety.
type LifecycleEventConsumer string

const (
	LifecycleEventConsumerWaitForState  LifecycleEventConsumer = "wait_for_state"
	LifecycleEventConsumerAutoStandby   LifecycleEventConsumer = "auto_standby"
	LifecycleEventConsumerHealthCheck   LifecycleEventConsumer = "health_check"
	LifecycleEventConsumerRestartPolicy LifecycleEventConsumer = "restart_policy"
	LifecycleEventConsumerEventStream   LifecycleEventConsumer = "event_stream"
)

var allLifecycleEventConsumers = []LifecycleEventConsumer{
	LifecycleEventConsumerWaitForState,
	LifecycleEventConsumerAutoStandby,
	LifecycleEventConsumerHealthCheck,
	LifecycleEventConsumerRestartPolicy,
	LifecycleEventConsumerEventStream,
}

// LifecycleEventAction identifies which instance lifecycle action occurred.
type LifecycleEventAction string

const (
	LifecycleEventCreate  LifecycleEventAction = "create"
	LifecycleEventUpdate  LifecycleEventAction = "update"
	LifecycleEventStart   LifecycleEventAction = "start"
	LifecycleEventStop    LifecycleEventAction = "stop"
	LifecycleEventStandby LifecycleEventAction = "standby"
	LifecycleEventRestore LifecycleEventAction = "restore"
	LifecycleEventDelete  LifecycleEventAction = "delete"
	LifecycleEventFork    LifecycleEventAction = "fork"
)

// LifecycleEvent is a global instance change event stream used by internal
// consumers such as wait-for-state and background controllers.
type LifecycleEvent struct {
	// Seq is a per-process counter assigned when the event is published.
	Seq        uint64
	Action     LifecycleEventAction
	InstanceID string
	Instance   *Instance
}

type lifecycleSubscriber struct {
	consumer LifecycleEventConsumer
	ch       chan LifecycleEvent
	// overflow is closed the first time an event is dropped for this
	// subscriber. Nil for subscribers that tolerate drops.
	overflow     chan struct{}
	overflowOnce *sync.Once
}

type lifecycleConsumerStats struct {
	Subscribers   int64
	MaxQueueDepth int64
}

type lifecycleSubscribers struct {
	mu         sync.Mutex
	subs       []lifecycleSubscriber
	onDrop     func(context.Context, LifecycleEventConsumer)
	bufferSize int
	seq        uint64
}

func newLifecycleSubscribers() *lifecycleSubscribers {
	return &lifecycleSubscribers{
		bufferSize: defaultLifecycleEventBufferSize,
	}
}

func newLifecycleSubscribersWithBufferSize(bufferSize int) *lifecycleSubscribers {
	if bufferSize <= 0 {
		bufferSize = defaultLifecycleEventBufferSize
	}
	return &lifecycleSubscribers{
		bufferSize: bufferSize,
	}
}

func (s *lifecycleSubscribers) Subscribe(consumer LifecycleEventConsumer) (<-chan LifecycleEvent, func()) {
	ch := make(chan LifecycleEvent, s.bufferSize)

	s.mu.Lock()
	s.subs = append(s.subs, lifecycleSubscriber{
		consumer: consumer,
		ch:       ch,
	})
	s.mu.Unlock()

	return ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for i, sub := range s.subs {
			if sub.ch == ch {
				s.subs = append(s.subs[:i], s.subs[i+1:]...)
				close(ch)
				break
			}
		}
	}
}

// SubscribeWithOverflow is Subscribe for consumers that must not miss events
// silently: the returned overflow channel is closed the first time an event is
// dropped because the buffer was full. It also returns the sequence number of
// the last event published before the subscription started.
func (s *lifecycleSubscribers) SubscribeWithOverflow(consumer LifecycleEventConsumer, bufferSize int) (<-chan LifecycleEvent, <-chan struct{}, uint64, func()) {
	if bufferSize <= 0 {
		bufferSize = s.bufferSize
	}
	ch := make(chan LifecycleEvent, bufferSize)
	overflow := make(chan struct{})

	s.mu.Lock()
	s.subs = append(s.subs, lifecycleSubscriber{
		consumer:     consumer,
		ch:           ch,
		overflow:     overflow,
		overflowOnce: &sync.Once{},
	})
	seq := s.seq
	s.mu.Unlock()

	return ch, overflow, seq, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for i, sub := range s.subs {
			if sub.ch == ch {
				s.subs = append(s.subs[:i], s.subs[i+1:]...)
				close(ch)
				break
			}
		}
	}
}

// CurrentSeq returns the sequence number of the last published event.
func (s *lifecycleSubscribers) CurrentSeq() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seq
}

// Notify assigns the next sequence number and enqueues the event to every
// subscriber under one lock, so subscribers see events in sequence order.
func (s *lifecycleSubscribers) Notify(ctx context.Context, event LifecycleEvent) {
	var dropped []LifecycleEventConsumer

	s.mu.Lock()
	s.seq++
	event.Seq = s.seq
	for _, sub := range s.subs {
		if trySendLifecycleEvent(sub.ch, event) {
			dropped = append(dropped, sub.consumer)
			if sub.overflow != nil {
				sub.overflowOnce.Do(func() { close(sub.overflow) })
			}
		}
	}
	s.mu.Unlock()

	if s.onDrop != nil {
		for _, consumer := range dropped {
			s.onDrop(ctx, consumer)
		}
	}
}

func (s *lifecycleSubscribers) Stats() map[LifecycleEventConsumer]lifecycleConsumerStats {
	s.mu.Lock()
	defer s.mu.Unlock()

	stats := make(map[LifecycleEventConsumer]lifecycleConsumerStats, len(allLifecycleEventConsumers))
	for _, consumer := range allLifecycleEventConsumers {
		stats[consumer] = lifecycleConsumerStats{}
	}
	for _, sub := range s.subs {
		stat := stats[sub.consumer]
		stat.Subscribers++
		queueDepth := int64(len(sub.ch))
		if queueDepth > stat.MaxQueueDepth {
			stat.MaxQueueDepth = queueDepth
		}
		stats[sub.consumer] = stat
	}
	return stats
}

// trySendLifecycleEvent attempts a non-blocking send.
// Returns true when the event was dropped because the channel buffer was full.
func trySendLifecycleEvent(ch chan LifecycleEvent, event LifecycleEvent) (dropped bool) {
	defer func() {
		if recover() != nil {
			dropped = false
		}
	}()

	select {
	case ch <- event:
		return false
	default:
		return true
	}
}
