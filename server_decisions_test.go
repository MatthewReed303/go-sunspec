// SPDX-License-Identifier: MIT

package sunspec

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-modbus"
)

// The decision points of a Server (ServerOptions.OnWrite, OnRead) and its
// facts (ServerOptions.OnEvent), against SEC-R02 and OBS-R02 of the
// engineering policy: a refuse-all sweep, decisions that panic, call
// runtime.Goexit or allow after their context ended, and the events of
// each outcome.

// events collects the ServerEvents of a Server.
type events struct {
	mu  sync.Mutex
	evs []ServerEvent
}

func (e *events) add(ev ServerEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.evs = append(e.evs, ev)
}

func (e *events) all() []ServerEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.evs)
}

// imageOf returns a copy of the Server's whole device map.
func imageOf(s *Server) []uint16 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.image)
}

// startModbusMax is startModbus with a client limit.
func startModbusMax(t testing.TB, handler modbus.RequestHandler, maxClients uint) (string, *modbus.Server) {
	t.Helper()
	var (
		ms   *modbus.Server
		addr string
		err  error
	)
	for range 10 {
		addr = listenAddr(t)
		ms, err = modbus.NewServer(&modbus.ServerConfig{
			URL: "tcp://" + addr, MaxClients: maxClients, Logger: modbus.NopLogger(), Timeout: 30 * time.Second,
		}, handler)
		if err != nil {
			t.Fatalf("modbus.NewServer: %v", err)
		}
		if err = ms.Start(); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	t.Cleanup(func() { _ = ms.Stop() })
	return addr, ms
}

// asNextClient runs fn with a new client of addr, a server whose client
// limit is one, until the server has freed the slot of the connection before
// it: until then it closes each new connection at once. It returns fn's
// error once fn got an answer, or the last one when callbackTimeout passed.
func asNextClient(t *testing.T, addr string, fn func(*modbus.Client) error) error {
	t.Helper()
	deadline := time.Now().Add(callbackTimeout)
	for {
		c := dial(t, addr, callbackTimeout)
		err := fn(c)
		_ = c.Close()
		var ex *modbus.ExceptionError
		if err == nil || errors.As(err, &ex) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestE2EServerRefuseAllSweep: with OnWrite and OnRead refusing everything,
// every writable point of every model of the registry, as served, written
// with FC 16 (and FC 06 where it is one register), and every model read, is
// refused with the decision's error; each decision is asked once per
// request, each refusal is reported, and the device map does not change.
func TestE2EServerRefuseAllSweep(t *testing.T) {
	// Thousands of requests: under the race detector and coverage on a CI
	// runner this takes far longer than testCtx allows.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ids := registryIDs()
	const perDevice = 40
	var writes, reads, pointsSeen int
	for start, seed := 0, int64(700); start < len(ids); start, seed = start+perDevice, seed+1 {
		end := min(start+perDevice, len(ids))
		var writeCalls, readCalls atomic.Int64
		ev := &events{}
		d := newServed(t, seed, &ServerOptions{
			OnWrite: func(context.Context, *ServerWrite) error {
				writeCalls.Add(1)
				return modbus.ErrIllegalDataValue
			},
			OnRead: func(context.Context, *ServerRead) error {
				readCalls.Add(1)
				return modbus.ErrIllegalDataAddress
			},
			OnEvent: ev.add,
		}, ids[start:end]...)
		srv := d.srv
		before := imageOf(srv)
		client := e2eStart(t, srv)
		n, r := 0, 0
		for i, m := range srv.models {
			for _, sl := range m.slots {
				if !sl.writable {
					continue
				}
				addr := mustUint16(int(srv.base) + m.start + sl.offset)
				regs := slices.Clone(srv.image[m.start+sl.offset : m.start+sl.offset+sl.meta.Size])
				err := client.WriteRegisters(ctx, 1, addr, regs)
				if !errors.Is(err, modbus.ErrIllegalDataValue) {
					t.Fatalf("model %d (index %d) point %s: FC16: %v, want the decision's exception 3", m.id, i, sl.meta.Name, err)
				}
				n++
				if sl.meta.Size == 1 {
					if err := client.WriteRegister(ctx, 1, addr, regs[0]^0x5A5A); !errors.Is(err, modbus.ErrIllegalDataValue) {
						t.Fatalf("model %d point %s: FC06: %v, want exception 3", m.id, sl.meta.Name, err)
					}
					n++
				}
			}
			for off := 0; off < m.length; off += 125 {
				q := min(125, m.length-off)
				_, err := client.ReadRegisters(ctx, 1, mustUint16(int(srv.base)+m.start+off), mustUint16(q), modbus.HoldingRegister)
				if !errors.Is(err, modbus.ErrIllegalDataAddress) {
					t.Fatalf("model %d: read: %v, want the decision's exception 2", m.id, err)
				}
				r++
			}
		}
		writes, reads = writes+n, reads+r
		if got := readCalls.Load(); got != int64(r) {
			t.Errorf("models %d..%d: OnRead asked %d times for %d reads", ids[start], ids[end-1], got, r)
		}
		if got := writeCalls.Load(); got != int64(n) {
			t.Errorf("models %d..%d: OnWrite asked %d times for %d writes", ids[start], ids[end-1], got, n)
		}
		if !slices.Equal(before, imageOf(srv)) {
			t.Errorf("models %d..%d: the device map changed under refused requests", ids[start], ids[end-1])
		}
		for _, e := range ev.all() {
			if e.Refusal != RefusedByDecision || (e.Kind != ServerWriteRefused && e.Kind != ServerReadRefused) {
				t.Fatalf("event %+v, want a refusal by decision", e)
			}
			if e.Kind == ServerWriteRefused {
				if len(e.Models) != 1 || len(e.Points) == 0 {
					t.Fatalf("write event without its model or points: %+v", e)
				}
				pointsSeen++
			}
		}
	}
	if writes < 1000 || reads < 100 || pointsSeen != writes {
		t.Errorf("%d writes, %d reads swept, %d write events; want at least 1000 and 100, and one event per write", writes, reads, pointsSeen)
	}
}

// rawExchange sends one MBAP frame for unit and pdu, and a Read Holding
// Registers request for unit 2, which the Server refuses itself, as a
// sentinel; it returns the answer to pdu, or ok false when there was none
// before the sentinel's. A connection the server closed is replaced.
func rawExchange(t *testing.T, conn *net.Conn, addr string, txn uint16, pdu []byte) (answer []byte, ok bool) {
	t.Helper()
	frame := func(txn uint16, unit byte, pdu []byte) []byte {
		b := make([]byte, 7+len(pdu))
		binary.BigEndian.PutUint16(b[0:], txn)
		binary.BigEndian.PutUint16(b[4:], uint16(1+len(pdu)))
		b[6] = unit
		copy(b[7:], pdu)
		return b
	}
	const sentinel = 0xFFFF
	out := append(frame(txn, 1, pdu), frame(sentinel, 2, []byte{3, 0, 0, 0, 1})...)
	if _, err := (*conn).Write(out); err != nil {
		t.Fatalf("write: %v", err)
	}
	for {
		_ = (*conn).SetReadDeadline(time.Now().Add(callbackTimeout))
		hdr := make([]byte, 7)
		if _, err := io.ReadFull(*conn, hdr); err != nil {
			// The server closed the connection on a frame it cannot parse.
			_ = (*conn).Close()
			c, derr := net.Dial("tcp", addr)
			if derr != nil {
				t.Fatalf("redial: %v", derr)
			}
			*conn = c
			return nil, false
		}
		body := make([]byte, int(binary.BigEndian.Uint16(hdr[4:]))-1)
		if _, err := io.ReadFull(*conn, body); err != nil {
			t.Fatalf("read body: %v", err)
		}
		switch binary.BigEndian.Uint16(hdr[0:]) {
		case sentinel:
			return answer, answer != nil
		case txn:
			answer = body
		}
	}
}

// TestE2EServerFunctionCodeSweep: with both decisions refusing, no function
// code reaches the device map, and no request gets a normal answer. Only
// FC 03 is asked of OnRead and only FC 06 and FC 16 of OnWrite; FC 04 is
// refused by the Server (holding registers), and every other code is
// answered with exception 1 or not at all, by go-modbus or the Server.
func TestE2EServerFunctionCodeSweep(t *testing.T) {
	var writeCalls, readCalls atomic.Int64
	srv, rw := twoCtlServer(t, &ServerOptions{
		OnWrite: func(context.Context, *ServerWrite) error { writeCalls.Add(1); return modbus.ErrIllegalDataValue },
		OnRead:  func(context.Context, *ServerRead) error { readCalls.Add(1); return modbus.ErrIllegalDataAddress },
	})
	before := imageOf(srv)
	addr, _ := startModbus(t, srv)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	a := rw[0]
	hi, lo := byte(a>>8), byte(a)
	for fc := range 256 {
		var pdu []byte
		switch fc {
		case 6:
			pdu = []byte{6, hi, lo, 0, 7}
		case 22:
			pdu = []byte{22, hi, lo, 0, 0, 0, 7}
		case 23:
			pdu = []byte{23, hi, lo, 0, 1, hi, lo, 0, 1, 2, 0, 7}
		case 1, 2, 3, 4:
			pdu = []byte{byte(fc), hi, lo, 0, 1}
		default:
			pdu = []byte{byte(fc), hi, lo, 0, 1, 2, 0, 7}
		}
		answer, ok := rawExchange(t, &conn, addr, uint16(fc), pdu)
		if ok && answer[0]&0x80 == 0 {
			t.Errorf("FC %#02x got a normal answer % x", fc, answer)
		}
	}
	if w, r := writeCalls.Load(), readCalls.Load(); w != 2 || r != 1 {
		t.Errorf("OnWrite asked %d times, OnRead %d times; want 2 (FC 06, FC 16) and 1 (FC 03)", w, r)
	}
	if !slices.Equal(before, imageOf(srv)) {
		t.Error("the device map changed")
	}
}

// TestServerDecisionDoesNotReturn: an OnWrite or OnRead that panics or calls
// runtime.Goexit refuses the request: no effect, no registers returned, the
// refusal reported as failed; go-modbus answers the panic with exception 4
// and closes the connection after the Goexit, and the next client (the
// limit is one) is served.
func TestServerDecisionDoesNotReturn(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write bool
		exit  bool
	}{
		{"OnWrite panics", true, false},
		{"OnWrite Goexit", true, true},
		{"OnRead panics", false, false},
		{"OnRead Goexit", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			fail := func() {
				if calls.Add(1) == 1 {
					if tc.exit {
						runtime.Goexit()
					}
					panic("decision failure")
				}
			}
			opts := &ServerOptions{}
			ev := &events{}
			opts.OnEvent = ev.add
			if tc.write {
				opts.OnWrite = func(context.Context, *ServerWrite) error { fail(); return nil }
			} else {
				opts.OnRead = func(context.Context, *ServerRead) error { fail(); return nil }
			}
			srv, rw := twoCtlServer(t, opts)
			addr, _ := startModbusMax(t, srv, 1)
			client := dial(t, addr, callbackTimeout)
			ctx := testCtx(t)
			var err error
			if tc.write {
				err = client.WriteRegisters(ctx, 1, rw[0], []uint16{33})
			} else {
				var regs []uint16
				regs, err = client.ReadRegisters(ctx, 1, rw[0], 1, modbus.HoldingRegister)
				if regs != nil {
					t.Errorf("read returned %v", regs)
				}
			}
			switch {
			case err == nil:
				t.Fatal("the request succeeded")
			case !tc.exit && !errors.Is(err, modbus.ErrServerDeviceFailure):
				t.Fatalf("error %v, want exception 4", err)
			}
			_ = client.Close()
			if m, _ := srv.Model(0); m.RawRegisters[3] != 22 {
				t.Fatalf("Rw is %d after the refused request, want 22", m.RawRegisters[3])
			}
			evs := ev.all()
			if len(evs) != 1 || evs[0].Refusal != RefusedDecisionFailed || evs[0].Err != nil {
				t.Fatalf("events %+v, want one refusal as failed", evs)
			}
			// The connection's slot is free: a second client is served, and
			// the decision, asked again, now allows.
			err = asNextClient(t, addr, func(second *modbus.Client) error {
				if tc.write {
					return second.WriteRegisters(ctx, 1, rw[0], []uint16{44})
				}
				_, err := second.ReadRegisters(ctx, 1, rw[0], 1, modbus.HoldingRegister)
				return err
			})
			if err != nil {
				t.Fatalf("second client: %v", err)
			}
		})
	}
}

// TestServerDecisionEndsWithItsContext: a decision that allows after the
// request's context was cancelled while it ran has refused (the client
// left, the server stopped); one asked with a context that was already done
// stands.
func TestServerDecisionEndsWithItsContext(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write bool
		end   func(ms *modbus.Server, c *modbus.Client)
	}{
		{"OnWrite, client leaves", true, func(_ *modbus.Server, c *modbus.Client) { _ = c.Close() }},
		{"OnWrite, server stops", true, func(ms *modbus.Server, _ *modbus.Client) { go func() { _ = ms.Stop() }() }},
		{"OnRead, server stops", false, func(ms *modbus.Server, _ *modbus.Client) { go func() { _ = ms.Stop() }() }},
		{"OnWrite stops the server itself", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered := make(chan struct{})
			returned := make(chan struct{})
			var ms atomic.Pointer[modbus.Server]
			wait := func(ctx context.Context) {
				close(entered)
				if tc.end == nil {
					// From the decision: the stop cancels the context of
					// its own connection too.
					_ = ms.Load().Stop()
				}
				<-ctx.Done()
			}
			ev := &events{}
			opts := &ServerOptions{OnEvent: func(e ServerEvent) { ev.add(e); close(returned) }}
			if tc.write {
				opts.OnWrite = func(ctx context.Context, _ *ServerWrite) error { wait(ctx); return nil }
			} else {
				opts.OnRead = func(ctx context.Context, _ *ServerRead) error { wait(ctx); return nil }
			}
			srv, rw := twoCtlServer(t, opts)
			addr, started := startModbus(t, srv)
			ms.Store(started)
			client := dial(t, addr, callbackTimeout)
			go func() {
				if tc.write {
					_ = client.WriteRegisters(context.Background(), 1, rw[0], []uint16{33})
				} else {
					_, _ = client.ReadRegisters(context.Background(), 1, rw[0], 1, modbus.HoldingRegister)
				}
			}()
			recv(t, entered, "the decision")
			if tc.end != nil {
				tc.end(started, client)
			}
			recv(t, returned, "the event")
			evs := ev.all()
			if len(evs) != 1 || evs[0].Refusal != RefusedDecisionEnded || !errors.Is(evs[0].Err, modbus.ErrServerDeviceFailure) {
				t.Fatalf("events %+v, want one refusal as ended", evs)
			}
			if m, _ := srv.Model(0); m.RawRegisters[3] != 22 {
				t.Fatalf("Rw is %d, want 22: a late allow took effect", m.RawRegisters[3])
			}
		})
	}

	// Called directly, the same: cancelled while OnWrite runs refuses; a
	// context already done when it is called stands.
	ctx, cancel := context.WithCancel(context.Background())
	srv, rw := twoCtlServer(t, &ServerOptions{OnWrite: func(context.Context, *ServerWrite) error { cancel(); return nil }})
	_, err := srv.HandleHoldingRegisters(ctx, &modbus.HoldingRegistersRequest{UnitID: 1, Addr: rw[0], IsWrite: true, Args: []uint16{33}})
	if !errors.Is(err, modbus.ErrServerDeviceFailure) {
		t.Fatalf("cancelled while OnWrite ran: %v, want exception 4", err)
	}
	_, err = srv.HandleHoldingRegisters(ctx, &modbus.HoldingRegistersRequest{UnitID: 1, Addr: rw[0], IsWrite: true, Args: []uint16{34}})
	if err != nil {
		t.Fatalf("already cancelled when OnWrite was called: %v", err)
	}
	if m, _ := srv.Model(0); m.RawRegisters[3] != 34 {
		t.Fatalf("Rw is %d, want 34", m.RawRegisters[3])
	}
}

// TestServerEvents: each outcome is reported with its kind, refusal, error,
// client and the models and points it concerns, from a real exchange.
func TestServerEvents(t *testing.T) {
	ev := &events{}
	srv := ctlServer(t, &ServerOptions{
		OnWrite: func(_ context.Context, w *ServerWrite) error {
			if w.Registers[0] == 99 {
				return modbus.ErrIllegalDataValue
			}
			return nil
		},
		OnRead: func(_ context.Context, r *ServerRead) error {
			if r.Address == 40012 {
				return modbus.ErrIllegalDataAddress
			}
			return nil
		},
		OnEvent: ev.add,
	})
	client := e2eStart(t, srv)
	ctx := testCtx(t)
	_ = client.WriteRegisters(ctx, 1, 40005, []uint16{33})                // Rw: applied
	_ = client.WriteRegisters(ctx, 1, 40005, []uint16{99})                // refused by OnWrite
	_ = client.WriteRegisters(ctx, 1, 40004, []uint16{1})                 // Ro: refused by the Server
	_ = client.WriteRegisters(ctx, 2, 40005, []uint16{1})                 // another unit
	_, _ = client.ReadRegisters(ctx, 1, 40012, 3, modbus.HoldingRegister) // refused by OnRead
	_, _ = client.ReadRegisters(ctx, 1, 40004, 2, modbus.HoldingRegister) // served, not reported
	_, _ = client.ReadRegisters(ctx, 1, 0, 2, modbus.HoldingRegister)     // outside the map
	_, _ = client.ReadRegisters(ctx, 1, 40004, 1, modbus.InputRegister)   // other register type

	want := []struct {
		kind   ServerEventKind
		why    ServerRefusal
		err    error
		models []ServerModelRef
		points []string
	}{
		{ServerWriteApplied, 0, nil, []ServerModelRef{{0, 64010}}, []string{"Rw"}},
		{ServerWriteRefused, RefusedByDecision, modbus.ErrIllegalDataValue, []ServerModelRef{{0, 64010}}, []string{"Rw"}},
		{ServerWriteRefused, RefusedAddress, modbus.ErrIllegalDataAddress, []ServerModelRef{{0, 64010}}, nil},
		{ServerWriteRefused, RefusedUnit, modbus.ErrGWTargetFailedToRespond, nil, nil},
		{ServerReadRefused, RefusedByDecision, modbus.ErrIllegalDataAddress, []ServerModelRef{{1, 64999}}, nil},
		{ServerReadRefused, RefusedAddress, modbus.ErrIllegalDataAddress, nil, nil},
		{ServerReadRefused, RefusedAddress, modbus.ErrIllegalDataAddress, nil, nil},
	}
	got := ev.all()
	if len(got) != len(want) {
		t.Fatalf("%d events, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		var names []string
		for _, p := range g.Points {
			names = append(names, p.Name)
		}
		if g.Kind != w.kind || g.Refusal != w.why || (w.err == nil) != (g.Err == nil) || (w.err != nil && !errors.Is(g.Err, w.err)) ||
			!slices.Equal(g.Models, w.models) || !slices.Equal(names, w.points) {
			t.Errorf("event %d = %v/%v err %v models %v points %v; want %v/%v err %v models %v points %v",
				i, g.Kind, g.Refusal, g.Err, g.Models, names, w.kind, w.why, w.err, w.models, w.points)
		}
		if g.ClientAddr == "" || g.UnitID == 0 && w.why != RefusedUnit {
			t.Errorf("event %d without its client or unit: %+v", i, g)
		}
	}
	if got[0].Points[0].RawValue != uint16(33) || got[0].Address != 40005 || got[0].Quantity != 1 || got[0].FunctionCode != modbus.FCWriteMultipleRegisters {
		t.Errorf("applied write event %+v", got[0])
	}
}

// TestServerEventsOfTheServerAlone: without decisions the Server reports the
// writes it stores and the requests it refuses; with a decision a write the
// model changed under is reported as such.
func TestServerEventsOfTheServerAlone(t *testing.T) {
	ev := &events{}
	srv, rw := twoCtlServer(t, &ServerOptions{OnEvent: ev.add})
	ctx := context.Background()
	if _, err := srv.HandleHoldingRegisters(ctx, &modbus.HoldingRegistersRequest{UnitID: 1, Addr: rw[1], IsWrite: true, Args: []uint16{5}}); err != nil {
		t.Fatal(err)
	}
	_, _ = srv.HandleHoldingRegisters(ctx, &modbus.HoldingRegistersRequest{UnitID: 1, Addr: 1, IsWrite: true, Args: []uint16{5}})
	_, _ = srv.HandleHoldingRegisters(ctx, &modbus.HoldingRegistersRequest{UnitID: 1, Addr: rw[1], IsWrite: true, Args: make([]uint16, 70000)})
	_, _ = srv.HandleInputRegisters(ctx, &modbus.InputRegistersRequest{UnitID: 1, Addr: rw[1], Quantity: 1})
	_, _ = srv.HandleInputRegisters(ctx, &modbus.InputRegistersRequest{UnitID: 9, Addr: rw[1], Quantity: 1})
	got := ev.all()
	if len(got) != 5 || got[0].Kind != ServerWriteApplied || got[0].Models[0].Index != 1 || got[0].Points[0].Name != "Rw" ||
		got[1].Refusal != RefusedAddress || got[2].Refusal != RefusedAddress || got[3].Refusal != RefusedAddress || got[4].Refusal != RefusedUnit {
		t.Fatalf("events %+v", got)
	}

	ev2 := &events{}
	var srv2 *Server
	srv2, rw2 := twoCtlServer(t, &ServerOptions{OnEvent: ev2.add, OnWrite: func(context.Context, *ServerWrite) error {
		return srv2.SetPoint(0, "Ro", 1)
	}})
	if _, err := srv2.HandleHoldingRegisters(ctx, &modbus.HoldingRegistersRequest{UnitID: 1, Addr: rw2[0], IsWrite: true, Args: []uint16{5}}); !errors.Is(err, modbus.ErrServerDeviceFailure) {
		t.Fatalf("write the model changed under: %v", err)
	}
	if got := ev2.all(); len(got) != 1 || got[0].Refusal != RefusedModelChanged {
		t.Fatalf("events %+v, want one refusal as model changed", got)
	}
	for _, s := range []ServerEventKind{0, ServerWriteApplied, ServerWriteRefused, ServerReadRefused} {
		if s.String() == "" {
			t.Errorf("kind %d has no name", s)
		}
	}
	for r := ServerRefusal(0); r <= RefusedModelChanged; r++ {
		if r.String() == "" {
			t.Errorf("refusal %d has no name", r)
		}
	}
}

// TestServerEventCannotChangeTheOutcome: an OnEvent that panics leaves the
// write applied and answered; one that calls runtime.Goexit ends its
// connection, and the Server and the next client go on.
func TestServerEventCannotChangeTheOutcome(t *testing.T) {
	var calls atomic.Int64
	srv, rw := twoCtlServer(t, &ServerOptions{OnEvent: func(ServerEvent) {
		switch calls.Add(1) {
		case 1:
			panic("observer failure")
		case 2:
			runtime.Goexit()
		}
	}})
	addr, _ := startModbusMax(t, srv, 1)
	ctx := testCtx(t)
	client := dial(t, addr, callbackTimeout)
	if err := client.WriteRegisters(ctx, 1, rw[0], []uint16{33}); err != nil {
		t.Fatalf("write with a panicking OnEvent: %v", err)
	}
	if err := client.WriteRegisters(ctx, 1, rw[0], []uint16{34}); err == nil {
		t.Fatal("write with an OnEvent that calls Goexit was answered")
	}
	_ = client.Close()
	var regs []uint16
	err := asNextClient(t, addr, func(second *modbus.Client) error {
		var err error
		regs, err = second.ReadRegisters(ctx, 1, rw[0], 1, modbus.HoldingRegister)
		return err
	})
	if err != nil || regs[0] != 34 {
		t.Fatalf("second client reads %v, %v; want 34, the write stored before the observer ran", regs, err)
	}
}

// TestServerDecisionInputs: OnWrite and OnRead are given the client's
// address and role, and what the request covers; changing what they are
// given changes nothing.
func TestServerDecisionInputs(t *testing.T) {
	var gotW *ServerWrite
	var gotR *ServerRead
	srv := ctlServer(t, &ServerOptions{
		OnWrite: func(_ context.Context, w *ServerWrite) error { gotW = w; w.Registers[0] = 1; return nil },
		OnRead:  func(_ context.Context, r *ServerRead) error { gotR = r; r.Models = nil; r.Quantity = 0; return nil },
	})
	ctx := context.Background()
	if _, err := srv.HandleHoldingRegisters(ctx, &modbus.HoldingRegistersRequest{
		ClientAddr: "192.0.2.1:5020", ClientRole: "operator", UnitID: 1, FunctionCode: modbus.FCWriteSingleRegister,
		Addr: 40005, Quantity: 1, IsWrite: true, Args: []uint16{33},
	}); err != nil {
		t.Fatal(err)
	}
	if gotW.ClientAddr != "192.0.2.1:5020" || gotW.ClientRole != "operator" || gotW.ModelID != 64010 {
		t.Errorf("ServerWrite %+v", gotW)
	}
	regs, err := srv.HandleHoldingRegisters(ctx, &modbus.HoldingRegistersRequest{
		ClientAddr: "192.0.2.1:5020", ClientRole: "operator", UnitID: 1, FunctionCode: modbus.FCReadHoldingRegisters,
		Addr: 40000, Quantity: 15,
	})
	if err != nil || len(regs) != 15 || regs[5] != 33 {
		t.Fatalf("read: %v, %v; want 15 registers with Rw 33", regs, err)
	}
	if gotR.ClientAddr != "192.0.2.1:5020" || gotR.ClientRole != "operator" || gotR.UnitID != 1 ||
		gotR.FunctionCode != modbus.FCReadHoldingRegisters || gotR.Address != 40000 {
		t.Errorf("ServerRead %+v", gotR)
	}
}

// TestServerDecisionModelsOfARead: ServerRead.Models names every model whose
// registers a read covers, and none for the markers alone.
func TestServerDecisionModelsOfARead(t *testing.T) {
	var got []ServerModelRef
	srv := ctlServer(t, &ServerOptions{OnRead: func(_ context.Context, r *ServerRead) error { got = slices.Clone(r.Models); return nil }})
	ctx := context.Background()
	end := srv.Models()[2].NextAddress
	for _, tc := range []struct {
		addr, n uint16
		want    []ServerModelRef
	}{
		{40000, 2, nil},
		{40000, 3, []ServerModelRef{{0, 64010}}},
		{40011, 2, []ServerModelRef{{0, 64010}, {1, 64999}}},
		{40000, end - 40000 + 2, []ServerModelRef{{0, 64010}, {1, 64999}, {2, curveSchema().ID}}},
		{end, 2, nil},
	} {
		got = nil
		if _, err := srv.HandleHoldingRegisters(ctx, &modbus.HoldingRegistersRequest{UnitID: 1, Addr: tc.addr, Quantity: tc.n}); err != nil {
			t.Fatalf("read %d+%d: %v", tc.addr, tc.n, err)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("read %d+%d: models %v, want %v", tc.addr, tc.n, got, tc.want)
		}
	}
}

// TestServerHotPathAllocationBudget pins what a request costs with nothing
// configured: a read allocates its answer and nothing else, a refused read
// nothing, a write what the check, the decode and the commit take. Measured
// with go1.27.4 on darwin/arm64: 1, 0 and 31, the same as v0.12.3, before
// the decision points and events were added.
func TestServerHotPathAllocationBudget(t *testing.T) {
	srv, rw := twoCtlServer(t, nil)
	ctx := context.Background()
	read := &modbus.HoldingRegistersRequest{UnitID: 1, FunctionCode: modbus.FCReadHoldingRegisters, Addr: rw[0], Quantity: 4}
	write := &modbus.HoldingRegistersRequest{UnitID: 1, FunctionCode: modbus.FCWriteMultipleRegisters, Addr: rw[0], Quantity: 1, IsWrite: true, Args: []uint16{7}}
	in := &modbus.InputRegistersRequest{UnitID: 1, Addr: rw[0], Quantity: 4}
	if n := testing.AllocsPerRun(200, func() { _, _ = srv.HandleHoldingRegisters(ctx, read) }); n > 1 {
		t.Errorf("read: %.0f allocations, want at most 1", n)
	}
	if n := testing.AllocsPerRun(200, func() { _, _ = srv.HandleInputRegisters(ctx, in) }); n > 0 {
		t.Errorf("refused input read: %.0f allocations, want 0", n)
	}
	if n := testing.AllocsPerRun(200, func() { _, _ = srv.HandleHoldingRegisters(ctx, write) }); n > serverWriteAllocs {
		t.Errorf("write: %.0f allocations, want at most %d", n, serverWriteAllocs)
	}
}

// serverWriteAllocs is the allocation budget of a write of one register of
// the ctl model with nothing configured.
const serverWriteAllocs = 31

// TestServerOptionsForwardedByDevicefile is in package devicefile; this
// checks that every callback of ServerOptions is a field there too, so that
// the device-file layer does not drop one.
func TestServerOptionsCallbacks(t *testing.T) {
	var names []string
	ty := reflect.TypeFor[ServerOptions]()
	for i := range ty.NumField() {
		if ty.Field(i).Type.Kind() == reflect.Func {
			names = append(names, ty.Field(i).Name)
		}
	}
	if !slices.Equal(names, []string{"OnWrite", "OnRead", "OnEvent"}) {
		t.Fatalf("ServerOptions callbacks %v: update devicefile.ServerOptions and its test", names)
	}
}
