package autostandby

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// Each read waits for the test to supply its snapshot.
type gatedSource struct {
	stream *fakeConnectionStream
	reads  chan chan []Connection
}

func (s *gatedSource) OpenStream(context.Context) (ConnectionStream, error) {
	return s.stream, nil
}

func (s *gatedSource) ListConnections(ctx context.Context) ([]Connection, error) {
	reply := make(chan []Connection, 1)
	select {
	case s.reads <- reply:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case conns := <-reply:
		return conns, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestRunBatchesLifecycleAndConfirmationWhileProcessingLiveEvents(t *testing.T) {
	t.Parallel()
	expired := time.Now().Add(-time.Hour)
	first := idleTestInstance("first", "192.0.2.1", expired)
	store := newFakeInstanceStore([]Instance{first})
	store.events = make(chan InstanceEvent)
	stream := &fakeConnectionStream{events: make(chan ConnectionEvent)}
	source := &gatedSource{stream: stream, reads: make(chan chan []Connection, 4)}
	c := NewController(store, source, ControllerOptions{ReconcileDelay: time.Hour})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	nextRead := func() chan []Connection {
		t.Helper()
		select {
		case r := <-source.reads:
			return r
		case <-ctx.Done():
			t.Fatal("missing snapshot request")
			return nil
		}
	}
	nextRead() <- nil // startup
	confirmation := nextRead()
	// A NEW event racing a slow confirmation must win over its empty result.
	conn := Connection{
		OriginalSourceIP:      mustAddr("198.51.100.1"),
		OriginalDestinationIP: mustAddr(first.IP),
		TCPState:              TCPStateEstablished,
	}
	select {
	case stream.events <- ConnectionEvent{Type: ConnectionEventNew, Connection: conn}:
	case <-ctx.Done():
		t.Fatal("blocked reading connection events")
	}
	for i := range 300 {
		inst := idleTestInstance(fmt.Sprint(i), fmt.Sprintf("10.0.%d.%d", i/256, i%256), expired)
		select {
		case store.events <- InstanceEvent{Action: InstanceEventCreate, InstanceID: inst.ID, Instance: &inst}:
		case <-ctx.Done():
			t.Fatal("blocked reading lifecycle events")
		}
	}
	require.Equal(t, StatusActive, c.Describe(first).Status)
	require.Empty(t, source.reads, "only one dump can run at a time")
	confirmation <- nil
	nextRead() <- nil // all new instances share a seed
	// The seed is not a standby confirmation. A missed NEW is found by
	// the following read, shared across all 300 expired deadlines.
	fresh := nextRead()
	require.Empty(t, store.standbyCalls())
	conn.OriginalDestinationIP = mustAddr("10.0.0.0")
	fresh <- []Connection{conn}
	require.Eventually(t, func() bool { return len(store.standbyCalls()) == 299 }, time.Second, time.Millisecond)
	require.NotContains(t, store.standbyCalls(), "0")
	require.NotContains(t, store.standbyCalls(), first.ID)
	require.Empty(t, source.reads)
}

func TestQueuedConnectionsBeatCompletedConfirmation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		expired := time.Now().Add(-time.Hour)
		var guests []Instance
		for i := range 11 {
			guests = append(guests, idleTestInstance(fmt.Sprint(i), fmt.Sprintf("192.0.2.%d", i+1), expired))
		}
		store := newFakeInstanceStore(guests)
		stream := &fakeConnectionStream{events: make(chan ConnectionEvent, 7)}
		source := &gatedSource{stream: stream, reads: make(chan chan []Connection)}
		c := NewController(store, source, ControllerOptions{})
		done := make(chan error, 1)
		go func() { done <- c.Run(ctx) }()
		startup := <-source.reads
		startup <- nil
		confirmation := <-source.reads

		// Stall the loop on the first write while the read finishes.
		release := make(chan struct{})
		store.setRuntimeHook = func(id string, _ *Runtime) {
			if id == "0" {
				<-release
			}
		}
		connect := func(i int, state TCPState) {
			stream.events <- ConnectionEvent{Type: ConnectionEventNew, Connection: Connection{
				OriginalSourceIP:      mustAddr("198.51.100.1"),
				OriginalDestinationIP: mustAddr(guests[i].IP),
				TCPState:              state,
			}}
		}
		connect(0, TCPStateEstablished)
		synctest.Wait()
		confirmation <- nil
		for i := 1; i <= cap(stream.events); i++ {
			connect(i, TCPStateEstablished)
		}
		// The reader has already observed a SYN but is blocked on the full buffer.
		go connect(8, TCPStateSynSent)
		disabled := cloneInstance(guests[9])
		disabled.AutoStandby.Enabled = false
		store.events <- InstanceEvent{Action: InstanceEventUpdate, InstanceID: disabled.ID, Instance: &disabled}
		synctest.Wait()
		close(release)
		synctest.Wait()
		cancel()
		require.NoError(t, <-done)
		require.Equal(t, []string{"10"}, store.standbyCalls())
	})
}

func TestQueuedStandbyRechecksTargetWhenSlotOpens(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		expired := time.Now().Add(-time.Hour)
		busy := idleTestInstance("busy", "192.0.2.1", expired)
		idle := idleTestInstance("idle", "192.0.2.2", expired)
		store := newFakeInstanceStore([]Instance{busy, idle})
		stream := &fakeConnectionStream{events: make(chan ConnectionEvent, 4)}
		source := &gatedSource{stream: stream, reads: make(chan chan []Connection)}
		c := NewController(store, source, ControllerOptions{MaxConcurrentStandbys: 1})
		c.standbySlots <- struct{}{}
		done := make(chan error, 1)
		go func() { done <- c.Run(ctx) }()
		startup := <-source.reads
		startup <- nil
		confirmation := <-source.reads
		confirmation <- nil
		synctest.Wait()
		require.Equal(t, StatusStandbyRequested, c.Describe(busy).Status)

		// Both guests have been confirmed idle. A pending SYN must veto
		// just its own guest, without forcing a second read for the other.
		stream.events <- ConnectionEvent{Type: ConnectionEventNew, Connection: Connection{
			OriginalSourceIP:      mustAddr("198.51.100.1"),
			OriginalDestinationIP: mustAddr(busy.IP),
			TCPState:              TCPStateSynSent,
		}}
		<-c.standbySlots
		synctest.Wait()
		cancel()
		require.NoError(t, <-done)
		require.Equal(t, []string{idle.ID}, store.standbyCalls())
		require.Equal(t, StatusActive, c.Describe(busy).Status)
	})
}

func TestCloseRacingReconcileRequiresFreshIdleWindow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	inst := idleTestInstance("busy", "192.0.2.1", now.Add(-time.Hour))
	a := Connection{
		OriginalSourceIP:      mustAddr("198.51.100.1"),
		OriginalSourcePort:    50001,
		OriginalDestinationIP: mustAddr(inst.IP),
		TCPState:              TCPStateEstablished,
	}
	b := a
	b.OriginalSourcePort++
	source := &fakeConnectionSource{connections: []Connection{a}}
	c := NewController(newFakeInstanceStore([]Instance{inst}), source, ControllerOptions{Now: func() time.Time { return now }})
	defer c.stopAllTimers()
	require.NoError(t, c.startupResync(ctx))

	// B's NEW was lost. Only the reconcile saw B, but A's close races it.
	source.connections = []Connection{a, b}
	batch := c.planSnapshot(true)
	batch.read(ctx, c)
	c.handleConnectionEvent(ctx, ConnectionEvent{Type: ConnectionEventDestroy, Connection: a})
	c.applySnapshot(ctx, batch)
	require.Nil(t, c.Describe(inst).NextStandbyAt)
	source.connections = []Connection{b}
	c.flushSnapshot(ctx, true)
	require.Equal(t, StatusActive, c.Describe(inst).Status)
	now = now.Add(59 * time.Second)
	c.handleConnectionEvent(ctx, ConnectionEvent{Type: ConnectionEventDestroy, Connection: b})
	deadline := now.Add(time.Minute)
	require.Equal(t, &deadline, c.Describe(inst).NextStandbyAt)
}

func TestSnapshotDiscardsDeletedAndDisabledInstances(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	a := idleTestInstance("deleted", "192.0.2.1", time.Now().Add(-time.Hour))
	b := idleTestInstance("disabled", "192.0.2.2", time.Now().Add(-time.Hour))
	store := newFakeInstanceStore([]Instance{a, b})
	c := NewController(store, &fakeConnectionSource{}, ControllerOptions{})
	require.NoError(t, c.startupResync(ctx))
	batch := c.planSnapshot(false)
	require.Len(t, batch.checks, 2)
	batch.read(ctx, c)
	require.NoError(t, c.handleInstanceEvent(ctx, InstanceEvent{Action: InstanceEventDelete, InstanceID: a.ID}))
	b.AutoStandby.Enabled = false
	require.NoError(t, c.trackInstance(ctx, b))
	c.applySnapshot(ctx, batch)
	c.standbyWG.Wait()
	require.Empty(t, store.standbyCalls())
	require.NotContains(t, c.states, a.ID)
	require.Nil(t, c.states[b.ID].timer)
}

func TestInventoryRepairsLostDelete(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	inst := idleTestInstance("gone", "192.0.2.1", time.Now())
	store := newFakeInstanceStore([]Instance{inst})
	c := NewController(store, &fakeConnectionSource{}, ControllerOptions{})
	require.NoError(t, c.startupResync(ctx))
	state := c.states[inst.ID]
	require.NotNil(t, state.timer)
	store.instances = nil
	store.listErr = errors.New("inventory unavailable")
	require.Error(t, c.loadInventory(ctx))
	require.Contains(t, c.states, inst.ID)
	store.listErr = nil
	require.NoError(t, c.loadInventory(ctx))
	require.NotNil(t, state.timer, "a partial scan must not cancel the timer")
	store.instances = []Instance{inst}
	require.NoError(t, c.loadInventory(ctx))
	c.flushSnapshot(ctx, false)
	store.instances = nil
	require.NoError(t, c.loadInventory(ctx))
	require.Contains(t, c.states, inst.ID, "the intervening scan reset the miss")
	require.NoError(t, c.loadInventory(ctx))
	require.Empty(t, c.states)
	require.Nil(t, state.timer)
}

func TestActivityDuringSeedDoesNotStartIdleBeforeOlderFlowCloses(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	inst := idleTestInstance("busy", "192.0.2.1", now.Add(-time.Hour))
	older := Connection{
		OriginalSourceIP:      mustAddr("198.51.100.1"),
		OriginalSourcePort:    50001,
		OriginalDestinationIP: mustAddr(inst.IP),
		TCPState:              TCPStateEstablished,
	}
	source := &fakeConnectionSource{connections: []Connection{older}}
	c := NewController(newFakeInstanceStore(nil), source, ControllerOptions{Now: func() time.Time { return now }})
	defer c.stopAllTimers()
	require.NoError(t, c.trackInstance(ctx, inst))
	batch := c.planSnapshot(false)
	batch.read(ctx, c)

	newer := older
	newer.OriginalSourcePort++
	c.handleConnectionEvent(ctx, ConnectionEvent{Type: ConnectionEventNew, Connection: newer})
	c.applySnapshot(ctx, batch)
	c.handleConnectionEvent(ctx, ConnectionEvent{Type: ConnectionEventDestroy, Connection: newer})
	require.Nil(t, c.Describe(inst).NextStandbyAt, "the stream has not seen the older flow")

	c.flushSnapshot(ctx, true)
	require.Equal(t, StatusActive, c.Describe(inst).Status)
	now = now.Add(45 * time.Second)
	c.handleConnectionEvent(ctx, ConnectionEvent{Type: ConnectionEventDestroy, Connection: older})
	deadline := now.Add(time.Minute)
	require.Equal(t, &deadline, c.Describe(inst).NextStandbyAt)
}

func TestCloseDuringSeedInvalidatesPersistedIdle(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	inst := idleTestInstance("busy", "192.0.2.1", now.Add(-time.Hour))
	conn := Connection{
		OriginalSourceIP:      mustAddr("198.51.100.1"),
		OriginalDestinationIP: mustAddr(inst.IP),
		TCPState:              TCPStateEstablished,
	}
	source := &fakeConnectionSource{connections: []Connection{conn}}
	c := NewController(newFakeInstanceStore([]Instance{inst}), source, ControllerOptions{Now: func() time.Time { return now }})
	defer c.stopAllTimers()
	require.NoError(t, c.startupResync(ctx))

	// The persisted idle timestamp predates the close, but not the open.
	now = now.Add(time.Minute)
	stale := idleTestInstance(inst.ID, inst.IP, now)
	now = now.Add(time.Minute)
	require.NoError(t, c.trackInstance(ctx, stale))
	batch := c.planSnapshot(false)
	batch.read(ctx, c)
	c.handleConnectionEvent(ctx, ConnectionEvent{Type: ConnectionEventDestroy, Connection: conn})
	c.applySnapshot(ctx, batch)
	require.Nil(t, c.Describe(inst).NextStandbyAt)

	source.connections = nil
	c.flushSnapshot(ctx, true)
	require.Equal(t, &now, c.Describe(inst).IdleSince)
}

func TestSeedRetriesAfterFailedDump(t *testing.T) {
	t.Parallel()
	inst := idleTestInstance("retry", "192.0.2.1", time.Now().Add(-time.Hour))
	source := &fakeConnectionSource{listErr: errors.New("dump failed")}
	store := newFakeInstanceStore(nil)
	c := NewController(store, source, ControllerOptions{})
	require.NoError(t, c.trackInstance(t.Context(), inst))
	c.flushSnapshot(t.Context(), false)
	require.Nil(t, c.Describe(inst).NextStandbyAt)

	source.listErr = nil
	c.flushSnapshot(t.Context(), true)
	require.NotNil(t, c.Describe(inst).NextStandbyAt)
	require.Empty(t, store.standbyCalls())
	c.flushSnapshot(t.Context(), false)
	c.standbyWG.Wait()
	require.Equal(t, []string{inst.ID}, store.standbyCalls())
}

func TestRepeatedDumpFailuresPreserveCountdownAndReportDegraded(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	inst := idleTestInstance("idle", "192.0.2.1", time.Now())
	source := &fakeConnectionSource{}
	c := NewController(newFakeInstanceStore([]Instance{inst}), source, ControllerOptions{})
	defer c.stopAllTimers()
	require.NoError(t, c.startupResync(ctx))
	deadline := c.Describe(inst).NextStandbyAt
	require.NotNil(t, deadline)

	source.listErr = errors.New("dump failed")
	require.NoError(t, c.loadInventory(ctx))
	c.flushSnapshot(ctx, false)
	require.Equal(t, deadline, c.Describe(inst).NextStandbyAt)
	c.flushSnapshot(ctx, true)
	require.Equal(t, ReasonObserverError, c.Describe(inst).Reason)

	source.listErr = nil
	c.flushSnapshot(ctx, true)
	require.Equal(t, StatusIdleCountdown, c.Describe(inst).Status)
	require.Equal(t, deadline, c.Describe(inst).NextStandbyAt)
}

func BenchmarkSnapshotBatch(b *testing.B) {
	conns := make([]Connection, 350_000)
	for i := range conns {
		conns[i] = Connection{
			OriginalSourceIP:      mustAddr("198.51.100.1"),
			OriginalDestinationIP: netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}),
			TCPState:              TCPStateEstablished,
		}
	}
	c := NewController(newFakeInstanceStore(nil), &fakeConnectionSource{connections: conns}, ControllerOptions{})
	for i := range 128 {
		inst := idleTestInstance(fmt.Sprint(i), conns[i].OriginalDestinationIP.String(), time.Now())
		require.NoError(b, c.trackInstance(b.Context(), inst))
	}
	b.ReportAllocs()
	for b.Loop() {
		batch := c.planSnapshot(true)
		batch.read(b.Context(), c)
		c.applySnapshot(b.Context(), batch)
	}
}
