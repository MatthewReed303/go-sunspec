// SPDX-License-Identifier: MIT

package sunspec

import "sync"

// DefaultEventQueueLength is the number of events each of the two queues of
// ServerOptions.OnEvent and WriteOptions.OnEvent holds when their
// EventQueueLength is zero or negative. Since v0.16.0.
const DefaultEventQueueLength = 256

// EventStats counts what the two delivery lanes of an OnEvent did, the
// security lane and the ordinary one: those of a Server
// (Server.EventStats) or of a WriteOptions (WriteOptions.EventStats). Every
// field is for both lanes together, but SecurityDropped and
// SecurityDelivering. The counts start at zero and only grow;
// Queued and Delivering are the state when the stats were taken. They are
// read without calling OnEvent, and go on when OnEvent blocks. Since
// v0.16.0.
type EventStats struct {
	// Delivered counts the OnEvent calls that returned, those with a gap
	// event (ServerEventsDropped, WriteEventsDropped) included.
	Delivered uint64
	// Dropped counts the events that were not queued because their queue
	// was full. DroppedWrites counts those of them that report a write:
	// ServerWriteApplied on a Server; WriteAcknowledged and WriteFailed on
	// a client. They are in Dropped too.
	Dropped       uint64
	DroppedWrites uint64
	// SecurityDropped counts those of Dropped that the security lane lost:
	// refusals (see ServerOptions.OnEvent) and, on a client, writes refused
	// or failed (see WriteOptions.OnEvent). Dropped minus SecurityDropped is
	// what the ordinary lane lost. Since v0.21.0.
	SecurityDropped uint64
	// Failed counts the OnEvent calls that panicked or called
	// runtime.Goexit.
	Failed uint64
	// Queued is the number of events waiting to be delivered.
	Queued int
	// Delivering reports whether an OnEvent call is running, on either
	// lane. An OnEvent that blocks keeps it true: the events behind it on
	// its lane wait in the queue until it returns, or are dropped once that
	// queue is full.
	Delivering bool
	// SecurityDelivering reports whether an OnEvent call of the security
	// lane is running. Since v0.21.0.
	SecurityDelivering bool
}

// eventKinds is the number of event kinds a lane counts drops of.
const eventKinds = 3

// gapCounts holds dropped events by kind index.
type gapCounts [eventKinds]uint64

func (g *gapCounts) any() bool { return *g != gapCounts{} }

// queuedEvent is one event waiting in an eventLane, with the function it is
// for and the drops that happened just before it was queued.
type queuedEvent[E any] struct {
	fn  func(E)
	ev  E
	gap gapCounts
}

// eventLane delivers events to application functions on one goroutine of
// its own, in the order they were queued, from a queue of bounded length.
//
// The goroutine is started when an event is queued and none is running,
// and ends when the queue is empty, so an idle lane holds no goroutine. A
// function that panics is recovered and counted, and delivery goes on. One
// that calls runtime.Goexit ends the goroutine; the goroutine's last
// deferred call, after every frame of the function has unwound, counts it
// and starts a new one for what is queued. A function that blocks holds
// the goroutine and is never replaced: events behind it are dropped once
// the queue is full. The lane's lock is never held across a function.
//
// Drops are told in band: the drops since the previous event queued ride
// on the next event queued, and are delivered as one gap event (mark)
// before it; drops after the last event queued are delivered as a gap
// event once the queue is empty. Neither takes a place of the queue.
type eventLane[E any] struct {
	mark func(gapCounts) E

	mu sync.Mutex
	// buf is a ring of len(buf) events starting at head, n of them used.
	// Events not reserved may use len(buf)-reserve places.
	buf     []queuedEvent[E]
	head, n int
	reserve int
	// gap counts the drops since the last event queued; lastFn is the
	// function of that event, which a gap after it is delivered to.
	gap    gapCounts
	lastFn func(E)
	// running: a delivery goroutine exists. delivering: it is in a call.
	running, delivering bool
	// started counts the delivery goroutines started.
	started uint64
	stats   EventStats
}

// newEventLane returns a lane that queues length events (zero or negative:
// DefaultEventQueueLength), of which reserve places are kept for reserved
// events, and that delivers gaps as mark makes them.
func newEventLane[E any](length, reserve int, mark func(gapCounts) E) *eventLane[E] {
	if length <= 0 {
		length = DefaultEventQueueLength
	}
	return &eventLane[E]{buf: make([]queuedEvent[E], length), reserve: min(max(reserve, 0), length-1), mark: mark}
}

// enqueue queues ev for fn and reports whether it was queued. kind is the
// event's kind index, for the gap event. A reserved event may use the
// whole queue; others leave the reserve free. An event the queue has no
// place for is dropped and counted, in DroppedWrites too when write is set.
func (l *eventLane[E]) enqueue(fn func(E), ev E, kind int, reserved, write bool) bool {
	l.mu.Lock()
	limit := len(l.buf)
	if !reserved {
		limit -= l.reserve
	}
	if l.n >= limit {
		l.stats.Dropped++
		if write {
			l.stats.DroppedWrites++
		}
		l.gap[kind]++
		l.mu.Unlock()
		return false
	}
	l.buf[(l.head+l.n)%len(l.buf)] = queuedEvent[E]{fn: fn, ev: ev, gap: l.gap}
	l.gap = gapCounts{}
	l.lastFn = fn
	l.n++
	start := !l.running
	if start {
		l.running = true
		l.started++
	}
	l.mu.Unlock()
	if start {
		go l.run()
	}
	return true
}

// next takes what run delivers next, with l.mu held: the gap event riding
// on the event at the head, which stays queued, or that event; a gap after
// the last event queued once the queue is empty. ok is false when there is
// nothing to deliver.
func (l *eventLane[E]) next() (fn func(E), ev E, ok bool) {
	if l.n > 0 {
		q := &l.buf[l.head]
		if q.gap.any() {
			ev, q.gap = l.mark(q.gap), gapCounts{}
			return q.fn, ev, true
		}
		fn, ev = q.fn, q.ev
		*q = queuedEvent[E]{}
		l.head = (l.head + 1) % len(l.buf)
		l.n--
		return fn, ev, true
	}
	if l.gap.any() {
		ev, l.gap = l.mark(l.gap), gapCounts{}
		return l.lastFn, ev, true
	}
	return nil, ev, false
}

// run delivers until there is nothing to deliver.
func (l *eventLane[E]) run() {
	returned := false
	defer func() {
		if returned {
			return
		}
		// runtime.Goexit in a function: every frame of it has unwound.
		// Count it and hand what is queued to a new goroutine.
		l.mu.Lock()
		l.stats.Failed++
		l.delivering = false
		restart := l.n > 0 || l.gap.any()
		l.running = restart
		if restart {
			l.started++
		}
		l.mu.Unlock()
		if restart {
			go l.run()
		}
	}()
	for {
		l.mu.Lock()
		fn, ev, ok := l.next()
		if !ok {
			l.running = false
			l.mu.Unlock()
			returned = true
			return
		}
		l.delivering = true
		l.mu.Unlock()

		delivered := call(fn, ev)

		l.mu.Lock()
		l.delivering = false
		if delivered {
			l.stats.Delivered++
		} else {
			l.stats.Failed++
		}
		l.mu.Unlock()
	}
}

// call calls fn with ev and reports whether it returned; a panic is
// recovered.
func call[E any](fn func(E), ev E) (returned bool) {
	defer func() { _ = recover() }()
	fn(ev)
	return true
}

// snapshot returns the lane's counts and state.
func (l *eventLane[E]) snapshot() EventStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.stats
	st.Queued = l.n
	st.Delivering = l.delivering
	return st
}

// eventLanes is the delivery of one OnEvent: security-relevant events and
// ordinary ones each have a lane, with a queue and a goroutine of its own,
// so that ordinary events can neither take the places of security-relevant
// ones nor, when the function blocks on one, hold them up. The two
// goroutines may call the function at the same time, and there is no order
// between the lanes.
type eventLanes[E any] struct {
	security, ordinary *eventLane[E]
}

// newEventLanes returns two lanes of length events each (zero or negative:
// DefaultEventQueueLength). A fraction of the ordinary one, a quarter when
// reserve is set, is kept for reserved events.
func newEventLanes[E any](length int, reserve bool, mark func(gapCounts) E) *eventLanes[E] {
	if length <= 0 {
		length = DefaultEventQueueLength
	}
	kept := 0
	if reserve {
		kept = length / 4
	}
	return &eventLanes[E]{
		security: newEventLane(length, 0, mark),
		ordinary: newEventLane(length, kept, mark),
	}
}

// snapshot returns the counts and state of both lanes together. A nil
// eventLanes has none.
func (l *eventLanes[E]) snapshot() EventStats {
	if l == nil {
		return EventStats{}
	}
	sec, ord := l.security.snapshot(), l.ordinary.snapshot()
	return EventStats{
		Delivered:          sec.Delivered + ord.Delivered,
		Dropped:            sec.Dropped + ord.Dropped,
		DroppedWrites:      sec.DroppedWrites + ord.DroppedWrites,
		SecurityDropped:    sec.Dropped,
		Failed:             sec.Failed + ord.Failed,
		Queued:             sec.Queued + ord.Queued,
		Delivering:         sec.Delivering || ord.Delivering,
		SecurityDelivering: sec.Delivering,
	}
}
