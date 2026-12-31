// SPDX-License-Identifier: MIT

package sunspec

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-modbus"
)

// Callback isolation rows (TESTING.md) for ServerOptions.OnEvent and
// WriteOptions.OnEvent, the observers: delivered on a goroutine of the
// library's own, so that one that blocks, panics, calls runtime.Goexit or
// re-enters changes no outcome and holds up no request, Serve or
// WritePoint. Until v0.15.0 OnEvent ran on the goroutine of the request or
// of WritePoint, and every test here but the reentrant ones failed.

// mbap frames a Modbus TCP request for unit 1.
func mbap(txn uint16, pdu ...byte) []byte {
	b := make([]byte, 7+len(pdu))
	binary.BigEndian.PutUint16(b[0:], txn)
	binary.BigEndian.PutUint16(b[4:], uint16(1+len(pdu)))
	b[6] = 1
	copy(b[7:], pdu)
	return b
}

// pipelined sends frames in one write and returns the answers, by
// transaction ID, or the error of the read that found none.
func pipelined(t *testing.T, addr string, frames ...[]byte) (map[uint16][]byte, error) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write(slices.Concat(frames...)); err != nil {
		t.Fatal(err)
	}
	out := map[uint16][]byte{}
	for range frames {
		_ = conn.SetReadDeadline(time.Now().Add(callbackTimeout))
		hdr := make([]byte, 7)
		if _, err := io.ReadFull(conn, hdr); err != nil {
			return out, err
		}
		body := make([]byte, int(binary.BigEndian.Uint16(hdr[4:]))-1)
		if _, err := io.ReadFull(conn, body); err != nil {
			return out, err
		}
		out[binary.BigEndian.Uint16(hdr[0:])] = body
	}
	return out, nil
}

// onlyObserverLeft fails the test unless the goroutines that are not in
// before are exactly one, in the function named observer.
func onlyObserverLeft(t *testing.T, before map[string]string, observer string) {
	t.Helper()
	deadline := time.Now().Add(callbackTimeout)
	for {
		left := leakedGoroutines(before)
		if len(left) == 1 && strings.Contains(left[0], observer) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines left, want only the observer's (%s):\n%s", len(left), observer, strings.Join(left, "\n\n"))
		}
		time.Sleep(10 * time.Millisecond) // polling a condition with a deadline
	}
}

// C8 and C10 (SUNS-2): an OnEvent that panics or calls runtime.Goexit on
// every event, while two connections each pipeline two stored writes and a
// read: every request is answered, both writes are stored, the read sees
// the second, and every failed call is counted. Until v0.15.0 a Goexit
// ended the connection after its first write was stored: no answer, and
// the requests behind it dropped.
func TestC08ServerObserverFailsAfterCommit(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func()
	}{
		{"panic", func() { panic("observer failure") }},
		{"Goexit", runtime.Goexit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leaks := leakCheck(t)
			srv, rw := twoCtlServer(t, &ServerOptions{OnEvent: func(ServerEvent) { tc.fail() }})
			addr, ms := startModbus(t, srv)
			var wg sync.WaitGroup
			for i, a := range rw {
				wg.Go(func() {
					hi, lo := byte(a>>8), byte(a)
					v := byte(10 * (i + 1))
					answers, err := pipelined(t, addr,
						mbap(1, 16, hi, lo, 0, 1, 2, 0, v),
						mbap(2, 16, hi, lo, 0, 1, 2, 0, v+1),
						mbap(3, 3, hi, lo, 0, 1))
					if err != nil {
						t.Errorf("model %d: %d answers, then %v", i, len(answers), err)
						return
					}
					if a1, a2 := answers[1], answers[2]; len(a1) == 0 || a1[0] != 16 || len(a2) == 0 || a2[0] != 16 {
						t.Errorf("model %d: write answers % x, % x; want normal FC 16 answers", i, a1, a2)
					}
					if r := answers[3]; !slices.Equal(r, []byte{3, 2, 0, v + 1}) {
						t.Errorf("model %d: read answer % x, want the second write, %d", i, r, v+1)
					}
				})
			}
			wg.Wait()
			for i := range rw {
				if dm, _ := srv.Model(i); dm.Point("Rw").RawValue != uint16(10*(i+1)+1) {
					t.Errorf("model %d: Rw %v, want %d", i, dm.Point("Rw").RawValue, 10*(i+1)+1)
				}
			}
			settle(t, srv.events)
			if st := srv.EventStats(); st.Failed != 4 || st.Delivered != 0 || st.Dropped != 0 {
				t.Errorf("stats %+v, want 4 failed calls", st)
			}
			_ = ms.Stop()
			leaks()
		})
	}
}

// C1 and C11 (SUNS-2): while OnEvent blocks, two clients' reads and
// writes, stored and refused, are answered; the stored writes behind the
// blocked one are queued up to EventQueueLength and the rest dropped and
// counted, and the refusals are delivered past it (since v0.21.0).
// Serve then stops within its bound, without an error: the only goroutine
// left is the blocked observer's, which EventStats reports. Once it
// returns, the observer gets what was queued and then the gap, with the
// count of what was dropped, and no goroutine remains. Until v0.15.0 the
// blocked observer held its connection: the first client's next request
// was never answered, and Serve ran into its shutdown limit.
func TestC01ServerObserverBlocks(t *testing.T) {
	saved := serveShutdownTimeout
	serveShutdownTimeout = 2 * time.Second
	t.Cleanup(func() { serveShutdownTimeout = saved })
	leaks := leakCheck(t)
	before := goroutineStacks()

	entered := make(chan struct{}, 1)
	release, letGo := gate(t)
	var first atomic.Bool
	got := &sink[ServerEvent]{}
	srv, rw := twoCtlServer(t, &ServerOptions{
		EventQueueLength: 4,
		OnEvent: func(e ServerEvent) {
			if first.CompareAndSwap(false, true) {
				entered <- struct{}{}
				<-release // ignores everything: an observer that does not return
			}
			got.add(e)
		},
	})
	addr, stop, served := serveOnce(t, srv)
	a, b := dial(t, addr, callbackTimeout), dial(t, addr, callbackTimeout)
	ctx := testCtx(t)
	if err := a.WriteRegisters(ctx, 1, rw[0], []uint16{33}); err != nil {
		t.Fatalf("first write: %v", err)
	}
	recv(t, entered, "OnEvent")
	for i := range 10 {
		for j, c := range []*modbus.Client{a, b} {
			v := uint16(100*j + i)
			if err := c.WriteRegisters(ctx, 1, rw[j], []uint16{v}); err != nil {
				t.Fatalf("client %d write %d with OnEvent blocked: %v", j, i, err)
			}
			if _, err := c.ReadRegisters(ctx, 1, 1, 1, modbus.HoldingRegister); !errors.Is(err, modbus.ErrIllegalDataAddress) {
				t.Fatalf("client %d refused read %d with OnEvent blocked: %v", j, i, err)
			}
			if regs, err := c.ReadRegisters(ctx, 1, rw[j], 1, modbus.HoldingRegister); err != nil || regs[0] != v {
				t.Fatalf("client %d read %d with OnEvent blocked: %v, %v; want %d", j, i, regs, err, v)
			}
		}
	}
	// The first write blocks the ordinary lane: of the 20 stored writes
	// behind it 4 are queued and 16 dropped. The security lane goes on: the
	// 20 refusals are delivered, or dropped when they came faster than that.
	settleSecurity := func() EventStats {
		deadline := time.Now().Add(callbackTimeout)
		for !srv.events.security.idle() {
			if time.Now().After(deadline) {
				t.Fatalf("refusals not delivered with OnEvent blocked on a stored write: %+v", srv.EventStats())
			}
			time.Sleep(time.Millisecond) // polling a condition with a deadline
		}
		return srv.EventStats()
	}
	st := settleSecurity()
	if st.Queued != 4 || st.DroppedWrites != 16 || st.Dropped != 16+st.SecurityDropped || !st.Delivering || st.SecurityDelivering {
		t.Fatalf("stats %+v with OnEvent blocked, want 4 queued and 16 stored writes dropped", st)
	}
	refusals := uint64(0)
	for _, e := range got.all() {
		switch e.Kind {
		case ServerReadRefused:
			refusals++
		case ServerEventsDropped:
			refusals += e.Dropped.ReadRefused
		default:
			t.Fatalf("event %+v delivered past the blocked one", e)
		}
	}
	if refusals != 20 {
		t.Errorf("%d refusals delivered or told as dropped, want 20", refusals)
	}
	atRelease := len(got.all())
	_ = a.Close()
	_ = b.Close()
	stop()
	if err := recv(t, served, "Serve to return"); err != nil {
		t.Fatalf("Serve with OnEvent blocked: %v, want nil", err)
	}
	onlyObserverLeft(t, before, "TestC01ServerObserverBlocks.func")

	letGo()
	settle(t, srv.events)
	// In order: the blocked write, the four queued, and the gap of the
	// rest, told once the queue was empty.
	evs := got.all()[atRelease:]
	kinds := make([]ServerEventKind, len(evs))
	for i, e := range evs {
		kinds[i] = e.Kind
	}
	wantKinds := []ServerEventKind{ServerWriteApplied, ServerWriteApplied, ServerWriteApplied, ServerWriteApplied, ServerWriteApplied, ServerEventsDropped}
	if !slices.Equal(kinds, wantKinds) {
		t.Fatalf("events after the release %v, want %v", kinds, wantKinds)
	}
	if evs[5].Dropped != (ServerDrops{WriteApplied: 16}) {
		t.Errorf("gap %+v, want 16 writes", evs[5].Dropped)
	}
	if st := srv.EventStats(); st.Queued != 0 || st.Delivering {
		t.Errorf("stats after the release %+v", st)
	}
	leaks()
}

// C2, C3 and C4: OnEvent calls the Server that reports to it: it reads a
// model, updates one, sends the Server a request (whose own event is
// queued behind it) and finally ends the Serve that serves it. Nothing
// deadlocks, and Serve returns nil.
func TestC02ServerObserverReenters(t *testing.T) {
	leaks := leakCheck(t)
	var srv *Server
	var calls atomic.Int32
	done := make(chan error, 1)
	var stop func()
	got := &sink[ServerEvent]{}
	srv, rw := twoCtlServer(t, &ServerOptions{OnEvent: func(e ServerEvent) {
		got.add(e)
		if calls.Add(1) != 1 {
			return
		}
		done <- func() error {
			if _, err := srv.Model(0); err != nil {
				return err
			}
			if err := srv.SetPoint(1, "Rw", 77); err != nil {
				return err
			}
			if _, err := srv.HandleHoldingRegisters(context.Background(), &modbus.HoldingRegistersRequest{UnitID: 1, Addr: 1, Quantity: 1}); err == nil {
				return errors.New("a read outside the map was served")
			}
			_ = srv.EventStats()
			stop()
			return nil
		}()
	}})
	addr, stopServe, served := serveOnce(t, srv)
	stop = stopServe
	client := dial(t, addr, callbackTimeout)
	_ = client.WriteRegisters(testCtx(t), 1, rw[0], []uint16{33})
	if err := recv(t, done, "the reentrant OnEvent"); err != nil {
		t.Fatalf("OnEvent calling the Server: %v", err)
	}
	if err := recv(t, served, "Serve to return"); err != nil {
		t.Errorf("Serve ended by OnEvent: %v", err)
	}
	_ = client.Close()
	settle(t, srv.events)
	if evs := got.all(); len(evs) != 2 || evs[0].Kind != ServerWriteApplied || evs[1].Refusal != RefusedAddress {
		t.Errorf("events %+v, want the write, then the refusal OnEvent caused", evs)
	}
	if dm, _ := srv.Model(1); dm.Point("Rw").RawValue != uint16(77) {
		t.Errorf("Rw of model 1 = %v, want 77, set by OnEvent", dm.Point("Rw").RawValue)
	}
	leaks()
}

// C8 and C10 (SUNS-2), client side: a WriteOptions.OnEvent that calls
// runtime.Goexit or panics changes nothing WritePoint returns: the write is
// stored, WritePoint returns the point as read back, and the next
// WritePoint works. Until v0.15.0 a Goexit ended the caller's goroutine
// after the write was sent, and WritePoint never returned.
func TestC08WritePointObserverFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func()
	}{
		{"panic", func() { panic("observer failure") }},
		{"Goexit", runtime.Goexit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dev, srv, _ := countingCtl(t)
			ctl := dev.Discovery.Models[0]
			wo(dev).OnEvent = func(WriteEvent) { tc.fail() }
			type result struct {
				p   *DecodedPoint
				err error
			}
			for _, v := range []uint16{33, 34} {
				res := make(chan result, 1)
				go func() {
					p, err := dev.WritePoint(testCtx(t), ctl, "Rw", v)
					res <- result{p, err}
				}()
				r := recv(t, res, "WritePoint to return")
				if r.err != nil || r.p.RawValue != v {
					t.Fatalf("WritePoint(%d) with a failing OnEvent: %v, %v", v, r.p, r.err)
				}
				if got := servedPoint(t, srv, 0, "Rw"); got != v {
					t.Fatalf("served Rw = %v, want %d", got, v)
				}
			}
			settle(t, wo(dev).lanes())
			if st := wo(dev).EventStats(); st.Failed != 2 || st.Delivered != 0 {
				t.Errorf("stats %+v, want 2 failed calls", st)
			}
		})
	}
}

// C1 and C11 (SUNS-2), client side: while WriteOptions.OnEvent blocks,
// WritePoint calls return their results at once; events behind it are
// queued up to EventQueueLength and the rest dropped and counted; the only
// goroutine the library holds is the blocked observer's. Released, it gets
// the queued events and then the gap, before the next event. Until v0.15.0
// the first WritePoint did not return while OnEvent blocked.
func TestC01WritePointObserverBlocks(t *testing.T) {
	dev, srv, _ := countingCtl(t)
	ctl := dev.Discovery.Models[0]
	before := goroutineStacks()
	entered := make(chan struct{}, 1)
	release, letGo := gate(t)
	var first atomic.Bool
	got := &sink[WriteEvent]{}
	wo(dev).EventQueueLength = 2
	wo(dev).OnEvent = func(e WriteEvent) {
		if first.CompareAndSwap(false, true) {
			entered <- struct{}{}
			<-release
		}
		got.add(e)
	}
	write := func(v uint16) {
		t.Helper()
		errc := goErr(func() error {
			_, err := dev.WritePoint(testCtx(t), ctl, "Rw", v)
			return err
		})
		if err := recv(t, errc, "WritePoint to return"); err != nil {
			t.Fatalf("WritePoint(%d) with OnEvent blocked: %v", v, err)
		}
	}
	write(1)
	recv(t, entered, "OnEvent")
	for v := range uint16(5) {
		write(v + 2) // 2 and 3 queued, 4 to 6 dropped
	}
	if _, err := dev.WritePoint(testCtx(t), ctl, "Nope", 1); !errors.Is(err, ErrPointNotFound) { // dropped, not a write
		t.Fatalf("unknown point: %v", err)
	}
	if got := servedPoint(t, srv, 0, "Rw"); got != uint16(6) {
		t.Errorf("served Rw = %v, want 6", got)
	}
	if st := wo(dev).EventStats(); st.Queued != 2 || st.Dropped != 4 || st.DroppedWrites != 3 || !st.Delivering {
		t.Fatalf("stats %+v with OnEvent blocked, want 2 queued, 4 dropped, 3 of them writes", st)
	}
	onlyObserverLeft(t, before, "TestC01WritePointObserverBlocks.func")
	letGo()
	settle(t, wo(dev).lanes())
	write(7)
	settle(t, wo(dev).lanes())
	evs := got.all()
	var regs []uint16
	for _, e := range evs {
		regs = append(regs, e.Registers...)
	}
	if len(evs) != 5 || !slices.Equal(regs, []uint16{1, 2, 3, 7}) || evs[3].Kind != WriteEventsDropped ||
		evs[3].Dropped != (WriteDrops{Acknowledged: 3, NotSent: 1}) {
		t.Fatalf("events %+v, want 1, 2, 3, the gap of 3 acknowledged and 1 not sent, then 7", evs)
	}
	for _, k := range []WriteEventKind{WriteEventsDropped} {
		if k.String() != "events dropped" {
			t.Errorf("kind %d is named %q", k, k)
		}
	}
}

// OBS-R03, client side: with OnEvent blocked on an acknowledged write and
// the ordinary queue overflowing, a write Authorize refuses is reported at
// once, and the losses are counted as ordinary ones only. Up to v0.20.0
// both shared one queue: the refusal was dropped.
func TestWritePointRefusalPastAcknowledgedFlood(t *testing.T) {
	dev, _, _ := countingCtl(t)
	ctl := dev.Discovery.Models[0]
	entered := make(chan struct{}, 1)
	refused := make(chan WriteEvent, 1)
	release, letGo := gate(t)
	wo(dev).EventQueueLength = 2
	wo(dev).Authorize = func(_ context.Context, w *PointWrite) error {
		if w.Value == uint16(99) {
			return errors.New("not this value")
		}
		return nil
	}
	wo(dev).OnEvent = func(e WriteEvent) {
		if e.Kind == WriteNotSent {
			refused <- e
			return
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	}
	for v := range uint16(6) {
		if _, err := dev.WritePoint(testCtx(t), ctl, "Rw", v+1); err != nil {
			t.Fatal(err)
		}
		if v == 0 {
			recv(t, entered, "OnEvent")
		}
	}
	if _, err := dev.WritePoint(testCtx(t), ctl, "Rw", uint16(99)); !errors.Is(err, ErrWriteRefused) {
		t.Fatalf("refused write: %v", err)
	}
	if e := recv(t, refused, "the report of the refusal while OnEvent blocks"); !errors.Is(e.Err, ErrWriteRefused) {
		t.Errorf("event %+v, want the refusal", e)
	}
	if st := wo(dev).EventStats(); st.Dropped != 3 || st.DroppedWrites != 3 || st.SecurityDropped != 0 || st.Queued != 2 {
		t.Errorf("stats %+v, want 2 queued and 3 acknowledged writes dropped", st)
	}
	letGo()
	settle(t, wo(dev).lanes())
}

// C2 and C3, client side: WriteOptions.OnEvent calls the Device that
// reports to it: it reads the point back and writes it again, and that
// write's event is delivered after it returns.
func TestC02WritePointObserverReenters(t *testing.T) {
	dev, srv, _ := countingCtl(t)
	ctl := dev.Discovery.Models[0]
	var calls atomic.Int32
	done := make(chan error, 1)
	got := &sink[WriteEvent]{}
	wo(dev).OnEvent = func(e WriteEvent) {
		got.add(e)
		if calls.Add(1) != 1 {
			return
		}
		done <- func() error {
			p, err := dev.ReadPoint(testCtx(t), ctl, "Rw")
			if err != nil {
				return err
			}
			if p.RawValue != uint16(33) {
				return errors.New("OnEvent read a value the write did not store")
			}
			_, err = dev.WritePoint(testCtx(t), ctl, "Rw", 34)
			return err
		}()
	}
	if _, err := dev.WritePoint(testCtx(t), ctl, "Rw", 33); err != nil {
		t.Fatal(err)
	}
	if err := recv(t, done, "the reentrant OnEvent"); err != nil {
		t.Fatalf("OnEvent calling the Device: %v", err)
	}
	settle(t, wo(dev).lanes())
	if evs := got.all(); len(evs) != 2 || evs[1].Registers[0] != 34 {
		t.Errorf("events %+v, want the write and then OnEvent's own", evs)
	}
	if v := servedPoint(t, srv, 0, "Rw"); v != uint16(34) {
		t.Errorf("served Rw = %v, want 34", v)
	}
}
