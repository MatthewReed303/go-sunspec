// SPDX-License-Identifier: MIT

package sunspec

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-modbus"
)

// The client's decision point for what it writes (WriteOptions.Authorize), the
// facts of WritePoint (WriteOptions.OnEvent) and the typed discovery
// anomalies, against SEC-R02 and OBS-R02 of the engineering policy.

// TestE2EWritePointRefuseAllSweep: with Authorize refusing everything,
// no write WritePoint can issue, to any read-write point of any model of the
// registry as served, reaches the device. Every write that passes
// WritePoint's own checks is put to Authorize once, as encoded.
func TestE2EWritePointRefuseAllSweep(t *testing.T) {
	// Thousands of requests: under the race detector and coverage on a CI
	// runner this takes far longer than testCtx allows.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ids := registryIDs()
	const perDevice = 40
	var asked, notWritable int
	for start, seed := 0, int64(900); start < len(ids); start, seed = start+perDevice, seed+1 {
		end := min(start+perDevice, len(ids))
		var serverWrites atomic.Int64
		d := newServed(t, seed, &ServerOptions{OnWrite: func(context.Context, *ServerWrite) error {
			serverWrites.Add(1)
			return nil
		}}, ids[start:end]...)
		before := imageOf(d.srv)
		dev, err := Discover(ctx, e2eStart(t, d.srv), nil)
		if err != nil {
			t.Fatal(err)
		}
		var calls, askedHere int
		var last *PointWrite
		wo(dev).Authorize = func(_ context.Context, w *PointWrite) error {
			calls++
			last = w
			return errors.New("this component writes nothing")
		}
		evs := &sink[WriteEvent]{}
		wo(dev).OnEvent = evs.add
		wo(dev).EventQueueLength = 1 << 16
		for _, inst := range dev.Discovery.Models {
			dm, err := dev.ReadModel(ctx, inst)
			if err != nil {
				t.Fatal(err)
			}
			for _, pm := range inst.Schema.Group.Points {
				if pm.Access != "RW" {
					continue
				}
				regs := slices.Clone(dm.RawRegisters[pm.Offset : pm.Offset+pm.Size])
				_, err := dev.WritePoint(ctx, inst, pm.Name, regs)
				switch {
				case errors.Is(err, ErrPointNotWritable):
					// A count point, or a model the encoder cannot lay out
					// as the device does: refused before Authorize.
					notWritable++
					continue
				case !errors.Is(err, ErrWriteRefused):
					t.Fatalf("model %d point %s: %v, want ErrWriteRefused", inst.Header.ID, pm.Name, err)
				}
				askedHere++
				if last.ModelID != inst.Header.ID || last.Point != pm.Name || last.ModelAddress != inst.Header.StartAddress ||
					last.Address != inst.Header.StartAddress+uint16(pm.Offset) || !slices.Equal(last.Registers, regs) || last.Current == nil {
					t.Fatalf("model %d point %s: PointWrite %+v", inst.Header.ID, pm.Name, last)
				}
				got := settledWrites(t, wo(dev), evs)
				if e := got[len(got)-1]; e.Kind != WriteNotSent || !errors.Is(e.Err, ErrWriteRefused) || e.Point != pm.Name {
					t.Fatalf("event %+v, want not sent, refused", e)
				}
			}
		}
		if serverWrites.Load() != 0 || !slices.Equal(before, imageOf(d.srv)) {
			t.Fatalf("models %d..%d: %d writes reached the device", ids[start], ids[end-1], serverWrites.Load())
		}
		if calls != askedHere {
			t.Fatalf("models %d..%d: Authorize asked %d times for %d writes", ids[start], ids[end-1], calls, askedHere)
		}
		asked += askedHere
	}
	if asked < 500 {
		t.Errorf("%d writes put to Authorize (%d refused before), want at least 500", asked, notWritable)
	}
}

// wo returns the WriteOptions of d, which it gives it when it has none.
func wo(d *Device) *WriteOptions {
	if d.WriteOptions == nil {
		d.WriteOptions = &WriteOptions{}
	}
	return d.WriteOptions
}

// countingCtl serves the ctl model and counts the writes that reach it.
func countingCtl(t *testing.T) (*Device, *Server, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	dev, srv := writeTarget(t, ctlServer(t, &ServerOptions{OnWrite: func(context.Context, *ServerWrite) error {
		n.Add(1)
		return nil
	}}), modbus.Config{})
	return dev, srv, &n
}

// TestWritePointAuthorizeDoesNotReturn: an Authorize that panics
// refuses; one that calls runtime.Goexit ends the caller's goroutine with
// nothing sent; the Device goes on.
func TestWritePointAuthorizeDoesNotReturn(t *testing.T) {
	dev, srv, writes := countingCtl(t)
	ctx := testCtx(t)
	ctl := dev.Discovery.Models[0]
	sk := &sink[WriteEvent]{}
	wo(dev).OnEvent = sk.add

	wo(dev).Authorize = func(context.Context, *PointWrite) error { panic("decision failure") }
	if _, err := dev.WritePoint(ctx, ctl, "Rw", 33); !errors.Is(err, ErrWriteRefused) {
		t.Fatalf("panicking Authorize: %v, want ErrWriteRefused", err)
	}

	wo(dev).Authorize = func(context.Context, *PointWrite) error { runtime.Goexit(); return nil }
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = dev.WritePoint(ctx, ctl, "Rw", 34)
		t.Error("WritePoint returned after Authorize called Goexit")
	}()
	recv(t, done, "the goroutine to end")

	if writes.Load() != 0 || servedPoint(t, srv, 0, "Rw") != uint16(22) {
		t.Fatalf("%d writes reached the device", writes.Load())
	}
	evs := settledWrites(t, wo(dev), sk)
	if len(evs) != 2 || evs[0].Kind != WriteNotSent || !errors.Is(evs[0].Err, ErrWriteRefused) ||
		evs[1].Kind != WriteNotSent || !errors.Is(evs[1].Err, ErrWriteRefused) {
		t.Fatalf("events %+v, want two refusals", evs)
	}
	wo(dev).Authorize = nil
	if p, err := dev.WritePoint(ctx, ctl, "Rw", 35); err != nil || p.RawValue != uint16(35) {
		t.Fatalf("WritePoint afterwards: %v, %v", p, err)
	}
}

// TestWritePointAuthorizeLate: an Authorize that allows after the
// call's context ended has refused; one that closes the client and allows
// sends nothing either.
func TestWritePointAuthorizeLate(t *testing.T) {
	dev, srv, writes := countingCtl(t)
	ctl := dev.Discovery.Models[0]
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wo(dev).Authorize = func(context.Context, *PointWrite) error { cancel(); return nil }
	if _, err := dev.WritePoint(ctx, ctl, "Rw", 33); !errors.Is(err, ErrWriteRefused) || !errors.Is(err, context.Canceled) {
		t.Fatalf("allowed after the context ended: %v, want ErrWriteRefused and context.Canceled", err)
	}
	wo(dev).Authorize = func(context.Context, *PointWrite) error { return dev.Client.Close() }
	if _, err := dev.WritePoint(testCtx(t), ctl, "Rw", 34); !errors.Is(err, modbus.ErrClientNotOpen) {
		t.Fatalf("allowed after the client was closed: %v, want modbus.ErrClientNotOpen", err)
	}
	if writes.Load() != 0 || servedPoint(t, srv, 0, "Rw") != uint16(22) {
		t.Fatalf("%d writes reached the device", writes.Load())
	}
}

// TestWritePointEvents: each outcome of WritePoint is reported once, from a
// real exchange, and a panicking OnEvent changes nothing.
func TestWritePointEvents(t *testing.T) {
	dev, _ := writeTarget(t, ctlServer(t, &ServerOptions{OnWrite: func(_ context.Context, w *ServerWrite) error {
		if w.Registers[0] == 99 {
			return modbus.ErrIllegalDataValue
		}
		return nil
	}}), modbus.Config{})
	ctx := testCtx(t)
	ctl := dev.Discovery.Models[0]
	sk := &sink[WriteEvent]{}
	wo(dev).OnEvent = func(e WriteEvent) { sk.add(e); panic("observer failure") }

	if p, err := dev.WritePoint(ctx, ctl, "Rw", 33); err != nil || p.RawValue != uint16(33) {
		t.Fatalf("acknowledged write: %v, %v", p, err)
	}
	settle(t, wo(dev).lanes()) // the lanes keep no order between them
	if _, err := dev.WritePoint(ctx, ctl, "Rw", 99); !errors.Is(err, modbus.ErrIllegalDataValue) {
		t.Fatalf("write the device refuses: %v", err)
	}
	if _, err := dev.WritePoint(ctx, ctl, "Ro", 1); !errors.Is(err, ErrPointNotWritable) {
		t.Fatalf("read-only point: %v", err)
	}
	settle(t, wo(dev).lanes())
	if _, err := dev.WritePoint(ctx, ctl, "Nope", 1); !errors.Is(err, ErrPointNotFound) {
		t.Fatalf("unknown point: %v", err)
	}
	want := []struct {
		kind WriteEventKind
		err  error
		regs []uint16
	}{
		{WriteAcknowledged, nil, []uint16{33}},
		{WriteFailed, modbus.ErrIllegalDataValue, []uint16{99}},
		{WriteNotSent, ErrPointNotWritable, nil},
		{WriteNotSent, ErrPointNotFound, nil},
	}
	evs := settledWrites(t, wo(dev), sk)
	if len(evs) != len(want) {
		t.Fatalf("%d events, want %d: %+v", len(evs), len(want), evs)
	}
	for i, w := range want {
		e := evs[i]
		if e.Kind != w.kind || (w.err == nil) != (e.Err == nil) || (w.err != nil && !errors.Is(e.Err, w.err)) ||
			!slices.Equal(e.Registers, w.regs) || e.ModelID != 64010 || e.UnitID != 1 || e.ModelAddress != ctl.Header.StartAddress {
			t.Errorf("event %d = %+v, want %v %v %v", i, e, w.kind, w.err, w.regs)
		}
	}
	if evs[0].Address != ctl.Header.StartAddress+3 {
		t.Errorf("acknowledged write at %d, want %d", evs[0].Address, ctl.Header.StartAddress+3)
	}

	// A client that may only read: the function code is refused before
	// anything is sent, and so reported.
	ro, _ := writeTarget(t, ctlServer(t, nil), modbus.Config{AllowedFunctionCodes: ReadFunctionCodes()})
	roSink := &sink[WriteEvent]{}
	wo(ro).OnEvent = roSink.add
	if _, err := ro.WritePoint(ctx, ro.Discovery.Models[0], "Rw", 1); !errors.Is(err, modbus.ErrFunctionCodeNotAllowed) {
		t.Fatalf("read-only client: %v", err)
	}
	if roEvs := settledWrites(t, wo(ro), roSink); len(roEvs) != 1 || roEvs[0].Kind != WriteNotSent || !errors.Is(roEvs[0].Err, modbus.ErrFunctionCodeNotAllowed) {
		t.Fatalf("read-only client events %+v", roSink.all())
	}
	if st := wo(dev).EventStats(); st.Delivered != 0 || st.Failed != 4 || st.Dropped != 0 {
		t.Errorf("stats %+v, want 4 failed calls (the observer panics)", st)
	}
	for _, k := range []WriteEventKind{0, WriteNotSent, WriteAcknowledged, WriteFailed, WriteEventsDropped} {
		if k.String() == "" {
			t.Errorf("kind %d has no name", k)
		}
	}
}

// TestWritePointAuthorizeInput: what Authorize changes in its
// PointWrite is not sent.
func TestWritePointAuthorizeInput(t *testing.T) {
	dev, srv, _ := countingCtl(t)
	ctl := dev.Discovery.Models[0]
	wo(dev).Authorize = func(_ context.Context, w *PointWrite) error {
		if w.Value != 33 || w.Current.RawValue != uint16(22) || w.UnitID != 1 {
			t.Errorf("PointWrite %+v", w)
		}
		w.Registers[0] = 1000
		w.Current.RawValue = uint16(0)
		return nil
	}
	if _, err := dev.WritePoint(testCtx(t), ctl, "Rw", 33); err != nil {
		t.Fatal(err)
	}
	if v := servedPoint(t, srv, 0, "Rw"); v != uint16(33) {
		t.Fatalf("device holds %v, want 33", v)
	}
}

// TestDiscoveryAnomalies: a model without a schema and a chain cut off at
// MaxModels are reported as typed anomalies next to their warnings.
func TestDiscoveryAnomalies(t *testing.T) {
	ctx := testCtx(t)
	client := e2eStart(t, ctlServer(t, nil))
	dev, err := Discover(ctx, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := dev.Discovery.Anomalies
	// 64010 and 64002 are vendor models the registry has; 64999 is not.
	want := []DiscoveryAnomaly{{Kind: AnomalyNoSchema, ModelIndex: 1, ModelID: 64999, Address: 40012}}
	if !slices.Equal(got, want) || len(dev.Discovery.Warnings) != 1 {
		t.Fatalf("anomalies %+v, warnings %q; want %+v", got, dev.Discovery.Warnings, want)
	}
	dev, err = Discover(ctx, client, &DiscoverOptions{MaxModels: 2})
	if err != nil {
		t.Fatal(err)
	}
	got = dev.Discovery.Anomalies
	if n := len(got); n != 2 || got[0] != want[0] || got[1] != (DiscoveryAnomaly{Kind: AnomalyChainNotTerminated, ModelIndex: -1, Address: 40017}) {
		t.Fatalf("anomalies %+v, want 64999 without schema and the chain not terminated at 40017", got)
	}
	for _, k := range []DiscoveryAnomalyKind{0, AnomalyNoSchema, AnomalyChainNotTerminated} {
		if k.String() == "" {
			t.Errorf("kind %d has no name", k)
		}
	}
}
