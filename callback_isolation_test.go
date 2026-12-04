// SPDX-License-Identifier: MIT

package sunspec

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-modbus"
)

// Callback isolation rows (otfabric/engineering standards/concurrency.md, C1
// to C12) that the L-matrix tests of server_callback_test.go do not cover.
// TESTING.md lists every row.

// refusals counts the ServerEvents by refusal.
type refusals struct {
	mu  sync.Mutex
	got map[ServerRefusal]int
}

func (b *refusals) on(ev ServerEvent) {
	b.mu.Lock()
	if b.got == nil {
		b.got = map[ServerRefusal]int{}
	}
	b.got[ev.Refusal]++
	b.mu.Unlock()
}

func (b *refusals) of(r ServerRefusal) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.got[r]
}

// serveOnce starts srv.Serve on a fresh address and returns the address, the
// function that ends that Serve and the channel with its error.
func serveOnce(t *testing.T, srv *Server) (addr string, stop func(), served <-chan error) {
	t.Helper()
	addr = listenAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	served = goErr(func() error {
		return srv.Serve(ctx, &modbus.ServerConfig{URL: "tcp://" + addr, Logger: modbus.NopLogger()})
	})
	return addr, cancel, served
}

// C11 and C6 (SUNS-1): an OnWrite that ignores its context outlives the
// Serve that started it, and still counts in the next one: with
// MaxPendingDecisions 1, a write to the second Serve is refused at once
// with exception 6, without calling OnWrite. Once the abandoned call
// returns, the count is back to zero, the second Serve decides writes again,
// and no goroutine is left.
func TestC11PendingDecisionsOutliveServe(t *testing.T) {
	saved := serveShutdownTimeout
	serveShutdownTimeout = 50 * time.Millisecond
	t.Cleanup(func() { serveShutdownTimeout = saved })
	leaks := leakCheck(t)

	var calls atomic.Int32
	entered := make(chan struct{}, 4)
	release, letGo := gate(t)
	events := &refusals{}
	srv, rw := twoCtlServer(t, &ServerOptions{
		MaxPendingDecisions: 1,
		OnEvent:             events.on,
		OnWrite: func(context.Context, *ServerWrite) error {
			if calls.Add(1) == 1 {
				entered <- struct{}{}
				<-release // ignores ctx: a callback that does not end
			}
			return nil
		},
	})

	// The first Serve: its write blocks in OnWrite, and Serve returns at
	// its shutdown bound with the call still running.
	addr1, stop1, served1 := serveOnce(t, srv)
	client1 := dial(t, addr1, callbackTimeout)
	write1 := goErr(func() error { return client1.WriteRegisters(context.Background(), 1, rw[0], []uint16{33}) })
	recv(t, entered, "OnWrite")
	stop1()
	if err := recv(t, served1, "the first Serve to return"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first Serve: %v, want context.DeadlineExceeded", err)
	}

	// The second Serve starts with the abandoned call still counted.
	addr2, stop2, served2 := serveOnce(t, srv)
	client2 := dial(t, addr2, callbackTimeout)
	write2 := goErr(func() error { return client2.WriteRegisters(context.Background(), 1, rw[1], []uint16{44}) })
	if err := recv(t, write2, "the second Serve's write to be refused at once"); !errors.Is(err, modbus.ErrServerDeviceBusy) {
		t.Fatalf("write to the second Serve: %v, want modbus.ErrServerDeviceBusy", err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("OnWrite called %d times, want once: the refused write must not ask", n)
	}
	if n := srv.PendingDecisions(); n != 1 {
		t.Errorf("PendingDecisions = %d with the first Serve's OnWrite running, want 1", n)
	}
	if n := events.of(RefusedBusy); n != 1 {
		t.Errorf("%d RefusedBusy events, want 1", n)
	}

	// The abandoned call returns: the account is released, and the second
	// Serve decides and stores writes again.
	letGo()
	if err := recv(t, write1, "the first write to end"); err == nil {
		t.Error("the first write succeeded on a connection that was shut down")
	}
	// Its late allow is refused: the first Serve stopped while it ran.
	deadline := time.Now().Add(callbackTimeout)
	for srv.PendingDecisions() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("PendingDecisions = %d after the call returned", srv.PendingDecisions())
		}
		time.Sleep(time.Millisecond) // polling a condition with a deadline
	}
	if err := recv(t, goErr(func() error {
		return client2.WriteRegisters(context.Background(), 1, rw[1], []uint16{45})
	}), "a write after the release"); err != nil {
		t.Fatalf("write after the abandoned call returned: %v", err)
	}
	if dm, err := srv.Model(1); err != nil || dm.Point("Rw").RawValue != uint16(45) {
		t.Errorf("model 1 after the write: %v, %v", dm, err)
	}
	if n := events.of(RefusedDecisionEnded); n != 1 {
		t.Errorf("%d RefusedDecisionEnded events, want 1: the abandoned call's late allow", n)
	}
	if dm, err := srv.Model(0); err != nil || dm.Point("Rw").RawValue != uint16(22) {
		t.Errorf("model 0 after the late allow: %v, %v; want Rw unchanged", dm, err)
	}
	_ = client1.Close()
	_ = client2.Close()
	stop2()
	if err := recv(t, served2, "the second Serve to return"); err != nil {
		t.Errorf("second Serve: %v", err)
	}
	leaks()
}

// C5 (SUNS-1): with MaxPendingDecisions decisions running, a read that
// needs OnRead is refused at once on another connection, without calling
// OnRead, and a read on a connection of the same Serve is still served when
// no decision is asked for it.
func TestC05PendingDecisionsAtCapacity(t *testing.T) {
	leaks := leakCheck(t)
	entered := make(chan struct{}, 1)
	release, letGo := gate(t)
	var reads atomic.Int32
	srv, rw := twoCtlServer(t, &ServerOptions{
		MaxPendingDecisions: 1,
		OnWrite: func(context.Context, *ServerWrite) error {
			entered <- struct{}{}
			<-release
			return nil
		},
		OnRead: func(context.Context, *ServerRead) error {
			reads.Add(1)
			return nil
		},
	})
	addr, stop, served := serveOnce(t, srv)
	writer := dial(t, addr, callbackTimeout)
	reader := dial(t, addr, callbackTimeout)
	write := goErr(func() error { return writer.WriteRegisters(context.Background(), 1, rw[0], []uint16{33}) })
	recv(t, entered, "OnWrite")

	if _, err := recvRead(t, reader, rw[1]); !errors.Is(err, modbus.ErrServerDeviceBusy) {
		t.Fatalf("read at capacity: %v, want modbus.ErrServerDeviceBusy", err)
	}
	if n := reads.Load(); n != 0 {
		t.Errorf("OnRead called %d times at capacity, want 0", n)
	}
	letGo()
	if err := recv(t, write, "the write"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := recvRead(t, reader, rw[1]); err != nil {
		t.Fatalf("read after the decision returned: %v", err)
	}
	_ = writer.Close()
	_ = reader.Close()
	stop()
	if err := recv(t, served, "Serve to return"); err != nil {
		t.Errorf("Serve: %v", err)
	}
	leaks()
}

// C10 (SUNS-1): a decision that panics or calls runtime.Goexit releases
// its count, so the bound is not used up by failed decisions.
func TestC10FailedDecisionReleasesItsCount(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func()
	}{
		{"panic", func() { panic("decision failed") }},
		{"Goexit", runtime.Goexit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, rw := twoCtlServer(t, &ServerOptions{
				MaxPendingDecisions: 1,
				OnWrite: func(context.Context, *ServerWrite) error {
					tc.fail()
					return nil
				},
			})
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() { _ = recover() }()
				_, _ = srv.HandleHoldingRegisters(context.Background(), &modbus.HoldingRegistersRequest{
					UnitID: 1, Addr: rw[0], Quantity: 1, IsWrite: true, Args: []uint16{5},
				})
			}()
			recv(t, done, "the failed decision")
			if n := srv.PendingDecisions(); n != 0 {
				t.Errorf("PendingDecisions = %d after a decision that did not return, want 0", n)
			}
		})
	}
}

// C2 (SUNS-3): an Update whose function changes its own model through the
// Server each time it is called gives up after MaxUpdateAttempts calls with
// ErrContended, and its own values are not stored. The function stops
// re-entering after 100 calls, so that a loop without bound ends too.
func TestC02ReentrantUpdateGivesUp(t *testing.T) {
	srv, _ := twoCtlServer(t, nil)
	var calls int
	errc := goErr(func() error {
		return srv.Update(0, func(v *Values) error {
			calls++
			if calls <= 100 {
				if err := srv.SetPoint(0, "Rw", uint16(calls)); err != nil {
					return err
				}
			}
			v.Set("Ro", 99)
			return nil
		})
	})
	err := recv(t, errc, "Update")
	if !errors.Is(err, ErrContended) {
		t.Fatalf("Update = %v after %d calls of its function, want ErrContended", err, calls)
	}
	if calls != MaxUpdateAttempts {
		t.Errorf("the function ran %d times, want %d", calls, MaxUpdateAttempts)
	}
	dm, err := srv.Model(0)
	if err != nil {
		t.Fatal(err)
	}
	if ro, rw := dm.Point("Ro").RawValue, dm.Point("Rw").RawValue; ro != uint16(11) || rw != uint16(MaxUpdateAttempts) {
		t.Errorf("model after the refused Update: Ro %v, Rw %v; want 11 and %d", ro, rw, MaxUpdateAttempts)
	}
}

// C1 (SUNS-4): while OnRead blocks for one client, another client of the
// same Serve reads and writes; the blocked read is answered once OnRead
// returns.
func TestC01SlowOnRead(t *testing.T) {
	entered := make(chan struct{}, 1)
	var blocked atomic.Bool
	release, letGo := gate(t)
	srv, rw := twoCtlServer(t, &ServerOptions{OnRead: func(_ context.Context, r *ServerRead) error {
		if blocked.CompareAndSwap(false, true) {
			entered <- struct{}{}
			<-release
		}
		return nil
	}})
	addr, _ := startModbus(t, srv)
	slowReader, other := dial(t, addr, callbackTimeout), dial(t, addr, callbackTimeout)
	ctx := context.Background()

	type read struct {
		regs []uint16
		err  error
	}
	slow := make(chan read, 1)
	go func() {
		regs, err := slowReader.ReadRegisters(ctx, 1, rw[0], 1, modbus.HoldingRegister)
		slow <- read{regs, err}
	}()
	recv(t, entered, "OnRead")

	if regs, err := recvRead(t, other, rw[1]); err != nil || regs[0] != 22 {
		t.Fatalf("read while OnRead blocks: %v, %v", regs, err)
	}
	if err := recv(t, goErr(func() error { return other.WriteRegisters(ctx, 1, rw[1], []uint16{44}) }),
		"a write while OnRead blocks"); err != nil {
		t.Fatalf("write while OnRead blocks: %v", err)
	}
	letGo()
	if r := recv(t, slow, "the slow read"); r.err != nil || r.regs[0] != 22 {
		t.Fatalf("slow read: %v, %v", r.regs, r.err)
	}
}
