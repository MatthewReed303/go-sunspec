// SPDX-License-Identifier: MIT

package sunspec

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/otfabric/go-modbus"
)

// The delivery lane of OnEvent (events.go): order, the bound, the gap
// event, the reserve for stored writes, and observers that panic, call
// runtime.Goexit or block. Inside a synctest bubble, synctest.Wait returns
// once the lane's goroutine has delivered everything or is blocked in the
// observer, so no test here waits on time.

// laneEvent is a ServerEvent that says which request it is for, by
// RequestSeq, or, for ServerEventsDropped, the drops.
func laneEvent(kind ServerEventKind, seq uint64) ServerEvent {
	return ServerEvent{Kind: kind, RequestSeq: seq}
}

// seqs returns what evs say: the RequestSeq of each event, and 0 for a
// gap event.
func seqs(evs []ServerEvent) []uint64 {
	out := make([]uint64, len(evs))
	for i, e := range evs {
		if e.Kind != ServerEventsDropped {
			out[i] = e.RequestSeq
		}
	}
	return out
}

// TestEventLaneOrder: events are delivered one at a time, in the order
// they were queued, also when they are queued from several goroutines; the
// goroutine of the lane ends when the queue is empty.
func TestEventLaneOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var inCall, overlap atomic.Int32
		got := &sink[ServerEvent]{}
		fn := func(e ServerEvent) {
			if inCall.Add(1) > 1 {
				overlap.Add(1)
			}
			got.add(e)
			runtime.Gosched()
			inCall.Add(-1)
		}
		l := newEventLane(64, 0, serverDropsEvent)
		for i := range uint64(50) {
			l.enqueue(fn, laneEvent(ServerWriteApplied, i+1), 0, true, true)
		}
		synctest.Wait()
		want := make([]uint64, 50)
		for i := range want {
			want[i] = uint64(i + 1)
		}
		if g := seqs(got.all()); !slices.Equal(g, want) {
			t.Fatalf("delivered %v, want %v", g, want)
		}
		if overlap.Load() != 0 {
			t.Error("observer calls overlapped")
		}
		if !l.idle() {
			t.Error("the lane holds a goroutine with nothing queued")
		}
		if st := l.snapshot(); st.Delivered != 50 || st.Dropped != 0 || st.Queued != 0 || st.Delivering {
			t.Errorf("stats %+v", st)
		}

		// Queued from several goroutines: each goroutine's events keep
		// their order.
		got2 := &sink[ServerEvent]{}
		for g := range uint64(4) {
			go func() {
				for i := range uint64(10) {
					l.enqueue(got2.add, laneEvent(ServerWriteApplied, g*100+i), 0, true, true)
				}
			}()
		}
		synctest.Wait()
		last := map[uint64]uint64{}
		all := got2.all()
		if len(all) != 40 {
			t.Fatalf("%d events delivered, want 40", len(all))
		}
		for _, e := range all {
			g, i := e.RequestSeq/100, e.RequestSeq%100
			if prev, ok := last[g]; ok && i != prev+1 {
				t.Fatalf("goroutine %d: event %d after %d", g, i, prev)
			}
			last[g] = i
		}
	})
}

// TestEventLaneGap: with the observer blocked and the queue full, events
// are dropped and counted, and the observer then gets one gap event with
// the exact counts by kind, before the first event queued after the drops;
// drops after the last event queued are told once the queue is empty.
func TestEventLaneGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		got := &sink[ServerEvent]{}
		fn := func(e ServerEvent) {
			if e.RequestSeq == 1 {
				<-release
			}
			got.add(e)
		}
		l := newEventLane(2, 0, serverDropsEvent)
		write := func(kind ServerEventKind, seq uint64) bool {
			return l.enqueue(fn, laneEvent(kind, seq), int(kind)-1, true, kind == ServerWriteApplied)
		}
		write(ServerWriteApplied, 1) // in the call
		synctest.Wait()
		write(ServerWriteApplied, 2) // queued
		write(ServerReadRefused, 3)  // queued
		for seq, kind := range map[uint64]ServerEventKind{4: ServerWriteApplied, 5: ServerReadRefused, 6: ServerReadRefused, 7: ServerWriteRefused} {
			if write(kind, seq) {
				t.Fatalf("event %d queued in a full queue", seq)
			}
		}
		if st := l.snapshot(); st.Dropped != 4 || st.DroppedWrites != 1 || st.Queued != 2 || !st.Delivering {
			t.Fatalf("stats with the queue full %+v", st)
		}
		close(release)
		synctest.Wait()
		write(ServerWriteApplied, 8) // after the drops: the gap comes first
		synctest.Wait()
		evs := got.all()
		if g := seqs(evs); !slices.Equal(g, []uint64{1, 2, 3, 0, 8}) {
			t.Fatalf("delivered %v, want 1 2 3, the gap, 8", g)
		}
		if d := evs[3].Dropped; evs[3].Kind != ServerEventsDropped || d != (ServerDrops{WriteApplied: 1, WriteRefused: 1, ReadRefused: 2}) {
			t.Errorf("gap event %+v, want 1 write applied, 1 write refused, 2 reads refused", evs[3])
		}

		// Drops after the last event queued: told when the queue is
		// empty, to the function of that event.
		release2 := make(chan struct{})
		got2 := &sink[ServerEvent]{}
		fn2 := func(e ServerEvent) {
			if e.RequestSeq == 10 {
				<-release2
			}
			got2.add(e)
		}
		l2 := newEventLane(1, 0, serverDropsEvent)
		l2.enqueue(fn2, laneEvent(ServerWriteApplied, 10), 0, true, true)
		synctest.Wait()
		l2.enqueue(fn2, laneEvent(ServerWriteApplied, 11), 0, true, true)
		l2.enqueue(fn2, laneEvent(ServerWriteRefused, 12), 1, true, false)
		close(release2)
		synctest.Wait()
		evs = got2.all()
		if g := seqs(evs); !slices.Equal(g, []uint64{10, 11, 0}) || evs[2].Dropped != (ServerDrops{WriteRefused: 1}) {
			t.Fatalf("delivered %+v, want 10, 11, then a gap of one write refused", evs)
		}
		if st := l2.snapshot(); st.Delivered != 3 || st.Dropped != 1 || st.DroppedWrites != 0 || !l2.idle() {
			t.Errorf("stats %+v", st)
		}
	})
}

// TestEventLaneReserve: events that are not reserved leave the reserve
// free, so a flood of them does not crowd out a reserved one; reserved
// events beyond the whole queue are dropped and counted as writes.
func TestEventLaneReserve(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		fn := func(ServerEvent) { <-release }
		l := newEventLane(8, 2, serverDropsEvent)
		l.enqueue(fn, laneEvent(ServerReadRefused, 1), 2, false, false) // in the call
		synctest.Wait()
		queued := 0
		for i := range 100 {
			if l.enqueue(fn, laneEvent(ServerReadRefused, uint64(i+2)), 2, false, false) {
				queued++
			}
		}
		if queued != 6 {
			t.Errorf("%d refusals queued in a queue of 8 with 2 reserved, want 6", queued)
		}
		for i := range 2 {
			if !l.enqueue(fn, laneEvent(ServerWriteApplied, uint64(200+i)), 0, true, true) {
				t.Fatalf("stored write %d dropped with the reserve free", i)
			}
		}
		if l.enqueue(fn, laneEvent(ServerWriteApplied, 300), 0, true, true) {
			t.Fatal("a stored write was queued in a full queue")
		}
		if st := l.snapshot(); st.Dropped != 95 || st.DroppedWrites != 1 || st.Queued != 8 {
			t.Errorf("stats %+v, want 95 dropped, 1 of them a write, 8 queued", st)
		}
		close(release)
		synctest.Wait()
	})
}

// TestEventLaneObserverFails: an observer that panics is counted and
// delivery goes on on the same goroutine; one that calls runtime.Goexit is
// counted, and the rest is delivered, in order, by a goroutine started only
// once the one before has unwound. At no time do two goroutines deliver.
func TestEventLaneObserverFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var inCall, overlap atomic.Int32
		got := &sink[ServerEvent]{}
		fn := func(e ServerEvent) {
			if inCall.Add(1) > 1 {
				overlap.Add(1)
			}
			defer inCall.Add(-1)
			got.add(e)
			switch e.RequestSeq % 3 {
			case 1:
				panic("observer failure")
			case 2:
				runtime.Goexit()
			}
		}
		l := newEventLane(32, 0, serverDropsEvent)
		for i := range uint64(30) {
			l.enqueue(fn, laneEvent(ServerWriteApplied, i), 0, true, true)
		}
		synctest.Wait()
		want := make([]uint64, 30)
		for i := range want {
			want[i] = uint64(i)
		}
		if g := seqs(got.all()); !slices.Equal(g, want) {
			t.Fatalf("delivered %v, want %v", g, want)
		}
		if overlap.Load() != 0 {
			t.Error("two goroutines delivered at once")
		}
		if st := l.snapshot(); st.Delivered != 10 || st.Failed != 20 || st.Queued != 0 || st.Delivering || !l.idle() {
			t.Errorf("stats %+v, want 10 delivered and 20 failed", st)
		}
		// One goroutine to start with and one after each Goexit: 10.
		if l.started != 10 {
			t.Errorf("%d goroutines started, want 10", l.started)
		}

		// A Goexit with nothing behind it starts no goroutine.
		l.enqueue(func(ServerEvent) { runtime.Goexit() }, ServerEvent{}, 0, true, true)
		synctest.Wait()
		if !l.idle() {
			t.Error("a goroutine was started for an empty queue")
		}
	})
}

// TestEventLaneBlockedObserverIsNotReplaced: an observer that never
// returns keeps the lane's one goroutine; events behind it are dropped
// once the queue is full, and no other goroutine is started for them.
func TestEventLaneBlockedObserverIsNotReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var calls atomic.Int32
		fn := func(ServerEvent) {
			calls.Add(1)
			<-release
		}
		l := newEventLane(4, 0, serverDropsEvent)
		for i := range 1000 {
			l.enqueue(fn, laneEvent(ServerWriteApplied, uint64(i)), 0, true, true)
			if i%100 == 0 {
				synctest.Wait()
			}
		}
		synctest.Wait()
		if n := l.started; n != 1 {
			t.Errorf("%d goroutines started for a blocked observer, want 1", n)
		}
		if calls.Load() != 1 {
			t.Errorf("%d observer calls, want 1", calls.Load())
		}
		if st := l.snapshot(); st.Dropped != 1000-1-4 || st.Queued != 4 || !st.Delivering {
			t.Errorf("stats %+v", st)
		}
		close(release)
		synctest.Wait()
		if st := l.snapshot(); st.Delivered != 6 || !l.idle() { // 5 events and the gap
			t.Errorf("stats after the release %+v", st)
		}
	})
}

// floodServer returns a Server with queues of 8 whose observer blocks on
// the request with RequestSeq 1 until letGo, and functions that send it
// requests with increasing RequestSeq: a refused read, a stored write and a
// read for another unit ID. The Server is called directly, as go-modbus
// calls it.
func floodServer(t *testing.T) (srv *Server, got *sink[ServerEvent], refused, foreign func(), write func(v uint16), letGo func()) {
	release := make(chan struct{})
	got = &sink[ServerEvent]{}
	srv, rw := twoCtlServer(t, &ServerOptions{
		EventQueueLength: 8, // 2 of the ordinary lane reserved for stored writes
		OnEvent: func(e ServerEvent) {
			if e.RequestSeq == 1 {
				<-release
			}
			got.add(e)
		},
	})
	ctx := context.Background()
	seq := uint64(0)
	read := func(unit uint8) {
		seq++
		if _, err := srv.HandleHoldingRegisters(ctx, &modbus.HoldingRegistersRequest{UnitID: unit, Addr: 1, Quantity: 1, RequestSeq: seq}); err == nil {
			t.Fatal("a read outside the map or for another unit was served")
		}
	}
	write = func(v uint16) {
		seq++
		if _, err := srv.HandleHoldingRegisters(ctx, &modbus.HoldingRegistersRequest{UnitID: 1, Addr: rw[0], Quantity: 1, IsWrite: true, Args: []uint16{v}, RequestSeq: seq}); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	letGo = sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo) // so that a failed test does not leave the observer blocked
	return srv, got, func() { read(1) }, func() { read(2) }, write, letGo
}

// TestServerEventFlood: on a Server, a flood of refused requests against a
// blocked observer is bounded and counted as security losses, and neither
// drops nor delays the report of a stored write; released, the observer
// gets the refusals queued, in order, then the gap with the exact counts.
func TestServerEventFlood(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, got, refused, _, write, letGo := floodServer(t)
		refused() // seq 1: in the call
		synctest.Wait()
		for range 50 { // seq 2..51: 8 queued, 42 dropped
			refused()
		}
		write(1) // seq 52, on the ordinary lane
		write(2) // seq 53
		synctest.Wait()
		if g := seqs(got.all()); !slices.Equal(g, []uint64{52, 53}) {
			t.Fatalf("delivered %v while the observer blocks on a refusal, want the stored writes 52 and 53", g)
		}
		if n := srv.events.security.started; n != 1 {
			t.Errorf("%d goroutines started for a flood of refusals, want 1", n)
		}
		want := EventStats{Delivered: 2, Dropped: 42, SecurityDropped: 42, Queued: 8, Delivering: true, SecurityDelivering: true}
		if st := srv.EventStats(); st != want {
			t.Fatalf("stats %+v, want %+v", st, want)
		}
		letGo()
		synctest.Wait()
		evs := got.all()
		if g := seqs(evs); !slices.Equal(g, []uint64{52, 53, 1, 2, 3, 4, 5, 6, 7, 8, 9, 0}) {
			t.Fatalf("delivered %v, want 52 53, then 1 to 9 and the gap", g)
		}
		gap := evs[len(evs)-1]
		if gap.Dropped != (ServerDrops{ReadRefused: 42}) || gap.ClientAddr != "" || gap.Models != nil || gap.Points != nil {
			t.Errorf("gap event %+v, want 42 reads refused and no request fields", gap)
		}
	})
}

// OBS-R03, admission, saturation, delivery and separate counts: with the
// observer blocked on an ordinary event and the ordinary queue overflowing,
// with stored writes or with requests for another unit ID, a refusal is
// admitted and delivered at once, and the losses are counted as ordinary
// ones only. Up to v0.20.0 both kinds shared one queue: the refusal was
// dropped.
func TestServerRefusalPastOrdinaryFlood(t *testing.T) {
	for _, tc := range []struct {
		name string
		want EventStats // while the observer blocks
	}{
		// 49 behind the blocked one: 8 queued, or 6 with 2 places reserved.
		{"stored writes", EventStats{Delivered: 1, Dropped: 41, DroppedWrites: 41, Queued: 8, Delivering: true}},
		{"other units", EventStats{Delivered: 1, Dropped: 43, Queued: 6, Delivering: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv, got, refused, foreign, write, letGo := floodServer(t)
				for i := range uint16(50) {
					if tc.want.DroppedWrites > 0 {
						write(i)
					} else {
						foreign()
					}
					if i == 0 {
						synctest.Wait() // seq 1: in the call
					}
				}
				refused() // seq 51
				synctest.Wait()
				if evs := got.all(); len(evs) != 1 || evs[0].RequestSeq != 51 || evs[0].Refusal != RefusedAddress {
					t.Errorf("delivered %+v while the observer blocks on an ordinary event, want the refusal", evs)
				}
				if st := srv.EventStats(); st != tc.want {
					t.Errorf("stats %+v, want %+v", st, tc.want)
				}
				letGo()
				synctest.Wait()
			})
		})
	}
}

// Requests for another unit ID cannot take the quarter of the ordinary
// queue kept for stored writes.
func TestServerOtherUnitsLeaveTheReserve(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, _, _, foreign, write, letGo := floodServer(t)
		foreign()
		synctest.Wait()
		for range 50 {
			foreign()
		}
		write(1)
		write(2)
		write(3) // dropped
		if st := srv.EventStats(); st.DroppedWrites != 1 || st.Dropped != 45 || st.SecurityDropped != 0 || st.Queued != 8 {
			t.Errorf("stats %+v, want 45 dropped, 1 of them a write, none of the security lane, 8 queued", st)
		}
		letGo()
		synctest.Wait()
	})
}

// Which lane a WriteEvent takes.
func TestWriteEventSecurityRelevant(t *testing.T) {
	for _, tc := range []struct {
		ev   WriteEvent
		want bool
	}{
		{WriteEvent{Kind: WriteAcknowledged}, false},
		{WriteEvent{Kind: WriteFailed, Err: modbus.ErrRequestTimedOut}, true},
		{WriteEvent{Kind: WriteNotSent, Err: errAuthorizeDidNotReturn}, true},
		{WriteEvent{Kind: WriteNotSent, Err: fmt.Errorf("write: %w", ErrPointNotWritable)}, true},
		{WriteEvent{Kind: WriteNotSent, Err: ErrModelChanged}, true},
		{WriteEvent{Kind: WriteNotSent, Err: modbus.ErrFunctionCodeNotAllowed}, true},
		{WriteEvent{Kind: WriteNotSent, Err: ErrPointNotFound}, false},
		{WriteEvent{Kind: WriteNotSent, Err: &EncodeError{Message: "x"}}, false},
		{WriteEvent{Kind: WriteNotSent, Err: modbus.ErrRequestTimedOut}, false},
	} {
		if got := tc.ev.securityRelevant(); got != tc.want {
			t.Errorf("%v with %v: security-relevant %v, want %v", tc.ev.Kind, tc.ev.Err, got, tc.want)
		}
	}
}

// TestServerEventStatsWithoutOnEvent: a Server without OnEvent has no
// lane and reports zero.
func TestServerEventStatsWithoutOnEvent(t *testing.T) {
	srv, _ := twoCtlServer(t, nil)
	if srv.events != nil || srv.EventStats() != (EventStats{}) {
		t.Errorf("lane %v, stats %+v", srv.events, srv.EventStats())
	}
	var o WriteOptions
	if o.EventStats() != (EventStats{}) || o.events != nil {
		t.Errorf("WriteOptions stats %+v before any event", o.EventStats())
	}
}
