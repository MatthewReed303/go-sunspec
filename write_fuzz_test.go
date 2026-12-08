// SPDX-License-Identifier: MIT

package sunspec

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"reflect"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/otfabric/go-modbus"
)

// FuzzWritePoint writes arbitrary values to arbitrary point names of the ctl
// test device over loopback TCP; with the high bit of model set, the name
// is a point of the schema instead. WritePoint must not panic; it fails only
// with a documented error, and then the device is unchanged; when it
// succeeds, only the point's registers changed and it reports what the
// device now holds.
//
// With cut set, the device drops the connection before the call, as a
// device does with one left idle past its timeout (the fake device's is
// 30 s, which a fuzz worker that gets no input for a while runs into). The
// call may then fail with the error of the lost connection, which go-modbus
// returns as is (io.EOF, a reset, ...; ERRORS.md, "Inherited Modbus
// behaviour"), and the device must be unchanged; the call after it
// reconnects, and is checked like any other.
func FuzzWritePoint(f *testing.F) {
	f.Add(uint8(0), "Rw", uint8(0), int64(33), 0.0, "", []byte{}, false)
	f.Add(uint8(0), "Lim", uint8(1), int64(0), 2.5, "", []byte{}, false)
	f.Add(uint8(0), "Name", uint8(2), int64(0), 0.0, "zz", []byte{}, false)
	f.Add(uint8(0), "Wide", uint8(3), int64(0), 0.0, "", []byte{0, 1, 0, 2}, false)
	f.Add(uint8(0), "Ro", uint8(0), int64(1), 0.0, "", []byte{}, false)
	f.Add(uint8(2), "NCrv", uint8(0), int64(1), 0.0, "", []byte{}, false)
	f.Add(uint8(2), "En", uint8(4), int64(0), 0.0, "ON", []byte{}, false)
	f.Add(uint8(1), "X", uint8(0), int64(1), 0.0, "", []byte{}, false)
	f.Add(uint8(0), "Lim_SF", uint8(0), int64(-40), 0.0, "", []byte{}, false)
	f.Add(uint8(0), "Rw", uint8(0), int64(-29), 0.0, "", []byte{}, true)
	f.Add(uint8(2), "Crv[1].En", uint8(4), int64(0), 0.0, "OFF", []byte{}, false)
	f.Add(uint8(2), "Crv[1].Pt[1].X", uint8(1), int64(0), 2.5, "", []byte{}, false)
	f.Add(uint8(2), "Crv[1].Pt[1].Y", uint8(0), int64(1), 0.0, "", []byte{}, false)
	f.Add(uint8(2), "Crv[1].X_SF", uint8(0), int64(-2), 0.0, "", []byte{}, false)
	f.Add(uint8(2), "Crv.En", uint8(0), int64(1), 0.0, "", []byte{}, false)

	var proxy *chaosProxy
	dev, srv := writeTargetVia(f, ctlServer(f, nil), modbus.Config{Timeout: 2 * time.Second}, func(addr string) string {
		proxy = startChaosProxy(f, addr, 1, chaosDelay)
		f.Cleanup(proxy.stop)
		return proxy.addr
	})
	curves := &Values{}
	curves.Add("Crv", (&Values{}).Set("X_SF", -1)).Add("Pt", (&Values{}).Set("X", 1.5).Set("Y", 3))
	snapshot := func() []uint16 {
		srv.mu.RLock()
		defer srv.mu.RUnlock()
		return slices.Clone(srv.image)
	}

	f.Fuzz(func(t *testing.T, model uint8, name string, kind uint8, i int64, x float64, s string, data []byte, cut bool) {
		if err := srv.SetValues(0, ctlValues()); err != nil {
			t.Fatal(err)
		}
		if err := srv.SetValues(2, curves); err != nil {
			t.Fatal(err)
		}
		before := snapshot()
		inst := dev.Discovery.Models[int(model)%len(dev.Discovery.Models)]
		// Half the inputs name a point of the schema, so that most of them
		// reach the device; the others are any name.
		if model&0x80 != 0 && inst.Schema != nil && inst.Schema.Group != nil {
			points := inst.Schema.Group.Points
			name = points[len(name)%len(points)].Name
		}
		var value any
		switch kind % 5 {
		case 0:
			value = i
		case 1:
			value = x
		case 2:
			value = s
		case 3:
			regs := make([]uint16, len(data)/2)
			for k := range regs {
				regs[k] = binary.BigEndian.Uint16(data[2*k:])
			}
			value = regs
		case 4:
			value = []string{s}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if cut {
			proxy.killAll()
		}
		p, err := dev.WritePoint(ctx, inst, name, value)
		if err != nil && linkLost(err) {
			if !reflect.DeepEqual(before, snapshot()) {
				t.Fatalf("WritePoint(%q, %#v) lost the connection (%v) and changed the device", name, value, err)
			}
			p, err = dev.WritePoint(ctx, inst, name, value)
		}
		after := snapshot()
		if err != nil {
			if !errors.Is(err, ErrPointNotWritable) && !errors.Is(err, ErrPointNotFound) && !errors.Is(err, ErrEncode) && !isException(err) {
				t.Fatalf("WritePoint(%q, %#v): undocumented error %v", name, value, err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("WritePoint(%q, %#v) failed with %v and changed the device", name, value, err)
			}
			return
		}
		// A write leaves the layout as it was (count points are not
		// written), so the point is where it was.
		index := slices.IndexFunc(dev.Discovery.Models, func(m ModelInstance) bool { return m.Header.StartAddress == inst.Header.StartAddress })
		dm, err := srv.Model(index)
		if err != nil {
			t.Fatal(err)
		}
		held := dm.PointAt(name)
		if held == nil {
			t.Fatalf("WritePoint(%q) succeeded on a point the model does not hold", name)
		}
		lo := int(inst.Header.StartAddress) - int(srv.BaseAddress()) + held.RegisterOffset
		hi := lo + held.RegisterCount
		for k := range after {
			if (k < lo || k >= hi) && after[k] != before[k] {
				t.Fatalf("WritePoint(%q, %#v) changed register %d", name, value, int(srv.BaseAddress())+k)
			}
		}
		if !reflect.DeepEqual(held.RawValue, p.RawValue) {
			t.Fatalf("WritePoint(%q, %#v) reports %#v, the device holds %+v", name, value, p.RawValue, held)
		}
	})
}

// linkLost reports whether err is the error of a connection that is gone,
// which go-modbus returns as is; its next request dials a new one.
func linkLost(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}
