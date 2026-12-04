// SPDX-License-Identifier: MIT

package sunspec

import (
	"slices"
	"sync"
	"testing"
	"time"
)

// sink collects the events of an OnEvent.
type sink[E any] struct {
	mu  sync.Mutex
	evs []E
}

func (s *sink[E]) add(e E) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evs = append(s.evs, e)
}

func (s *sink[E]) all() []E {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.evs)
}

// idle reports whether the lane has delivered all it queued and holds no
// goroutine.
func (l *eventLane[E]) idle() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.running
}

// settle waits until l has delivered every event queued so far: events are
// queued before the request they report is answered or WritePoint returns,
// so after that the observer has seen them all. A nil lane has nothing to
// deliver.
func settle[E any](t testing.TB, l *eventLane[E]) {
	t.Helper()
	if l == nil {
		return
	}
	deadline := time.Now().Add(callbackTimeout)
	for !l.idle() {
		if time.Now().After(deadline) {
			t.Fatalf("events not delivered within %v: %+v", callbackTimeout, l.snapshot())
		}
		time.Sleep(time.Millisecond) // polling a condition with a deadline
	}
}

// settled waits until srv's OnEvent has received every event queued so far
// and returns what ev collected.
func (e *events) settled(t testing.TB, srv *Server) []ServerEvent {
	t.Helper()
	settle(t, srv.events)
	return e.all()
}

// settledWrites waits until o's OnEvent has received every event queued so
// far and returns what s collected.
func settledWrites(t testing.TB, o *WriteOptions, s *sink[WriteEvent]) []WriteEvent {
	t.Helper()
	settle(t, o.lane())
	return s.all()
}
