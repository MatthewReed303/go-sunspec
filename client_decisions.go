// SPDX-License-Identifier: MIT

package sunspec

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/otfabric/go-modbus"
)

// PointWrite describes a write Device.WritePoint is about to send, as passed
// to Device.AuthorizeWrite. It is a description that belongs to
// AuthorizeWrite: changing it changes nothing that is sent. Since v0.13.0.
type PointWrite struct {
	// UnitID is the unit ID the write is addressed to.
	UnitID uint8
	// ModelID and ModelAddress are the model's SunSpec ID and the address of
	// its ID register, as discovered.
	ModelID      uint16
	ModelAddress uint16
	// Point is the name of the top-level point written.
	Point string
	// Value is the value WritePoint was given, before encoding.
	Value any
	// Address and Registers are what the Write Multiple Registers request
	// (FC 16) carries: the point's first register and its registers, encoded
	// with the device's current scale factor.
	Address   uint16
	Registers []uint16
	// Current is the point as the device reported it in WritePoint's read
	// before the write.
	Current *DecodedPoint
}

// WriteEventKind says what a WriteEvent reports. Since v0.13.0.
type WriteEventKind uint8

const (
	// WriteNotSent: WritePoint sent no write. Err says why: its own checks
	// (ErrPointNotWritable, ErrPointNotFound, an *EncodeError), its read of
	// the model, AuthorizeWrite (ErrWriteRefused), or the go-modbus client,
	// which refused the function code before sending
	// (modbus.ErrFunctionCodeNotAllowed).
	WriteNotSent WriteEventKind = iota + 1
	// WriteAcknowledged: the device answered the write with a normal
	// response. That is what the device reported, not what it did; the point
	// as it reads afterwards is what WritePoint returns.
	WriteAcknowledged
	// WriteFailed: the write was handed to the go-modbus client and failed:
	// an exception from the device, which refused it, or a transport error
	// or timeout, after which it is not known whether the device applied it.
	WriteFailed
)

// String returns the name of the kind.
func (k WriteEventKind) String() string {
	switch k {
	case WriteNotSent:
		return "not sent"
	case WriteAcknowledged:
		return "acknowledged"
	case WriteFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// WriteEvent is a fact Device.WritePoint reports to Device.OnWriteEvent, once
// per call. Since v0.13.0.
type WriteEvent struct {
	Kind WriteEventKind
	// Err is why the write was not sent or failed; nil for
	// WriteAcknowledged. The error of WritePoint's read after an
	// acknowledged write is WritePoint's, not the event's.
	Err error
	// UnitID, ModelID, ModelAddress and Point are as in PointWrite.
	UnitID       uint8
	ModelID      uint16
	ModelAddress uint16
	Point        string
	// Address and Registers are the write as encoded, or zero and nil when
	// WritePoint stopped before encoding it.
	Address   uint16
	Registers []uint16
}

// DiscoveryAnomalyKind says what a DiscoveryAnomaly reports. Since v0.13.0.
type DiscoveryAnomalyKind uint8

const (
	// AnomalyNoSchema: a model whose ID the registry has no schema for, a
	// vendor model among them. It is kept, readable as raw registers.
	AnomalyNoSchema DiscoveryAnomalyKind = iota + 1
	// AnomalyChainNotTerminated: the walk read MaxModels headers without
	// reaching the end marker. The chain is cut there; it may be incomplete,
	// or not a model chain at all.
	AnomalyChainNotTerminated
)

// String returns the name of the kind.
func (k DiscoveryAnomalyKind) String() string {
	switch k {
	case AnomalyNoSchema:
		return "no schema"
	case AnomalyChainNotTerminated:
		return "chain not terminated"
	default:
		return "unknown"
	}
}

// DiscoveryAnomaly is a typed note about a discovered model chain, in
// DiscoveryResult.Anomalies. Since v0.13.0.
type DiscoveryAnomaly struct {
	Kind DiscoveryAnomalyKind
	// ModelIndex is the index in DiscoveryResult.Models of the model
	// concerned, or -1 for the chain as a whole.
	ModelIndex int
	// ModelID is the model's ID; zero for the chain as a whole.
	ModelID uint16
	// Address is the address of the model's ID register, or, for
	// AnomalyChainNotTerminated, the address after the last header read.
	Address uint16
}

// errAuthorizeDidNotReturn is the event's Err while AuthorizeWrite runs: what
// is reported when it calls runtime.Goexit.
var errAuthorizeDidNotReturn = fmt.Errorf("%w: AuthorizeWrite did not return", ErrWriteRefused)

// authorizeWrite asks AuthorizeWrite and returns nil when it allowed in
// time, otherwise an error matching ErrWriteRefused.
func (d *Device) authorizeWrite(ctx context.Context, w *PointWrite) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: AuthorizeWrite panicked: %v", ErrWriteRefused, r)
		}
	}()
	if err := d.AuthorizeWrite(ctx, w); err != nil {
		return fmt.Errorf("%w: %w", ErrWriteRefused, err)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: it allowed after the context ended: %w", ErrWriteRefused, err)
	}
	return nil
}

// emitWrite calls OnWriteEvent. A panic in it is recovered and ignored.
func (d *Device) emitWrite(ev *WriteEvent) {
	defer func() { _ = recover() }()
	d.OnWriteEvent(*ev)
}

// sendWrite asks AuthorizeWrite, when set, and sends the write, recording
// the outcome in ev.
func (d *Device) sendWrite(ctx context.Context, inst ModelInstance, name string, value any, current *DecodedPoint, addr uint16, regs []uint16, ev *WriteEvent) error {
	ev.Address, ev.Registers = addr, slices.Clone(regs)
	if d.AuthorizeWrite != nil {
		var cur *DecodedPoint
		if current != nil {
			c := *current
			cur = &c
		}
		w := &PointWrite{
			UnitID: d.UnitID, ModelID: inst.Header.ID, ModelAddress: inst.Header.StartAddress,
			Point: name, Value: value, Address: addr, Registers: slices.Clone(regs), Current: cur,
		}
		ev.Err = errAuthorizeDidNotReturn
		if err := d.authorizeWrite(ctx, w); err != nil {
			ev.Err = err
			return err
		}
		ev.Err = nil
	}
	err := d.Client.WriteRegisters(ctx, d.UnitID, addr, regs)
	switch {
	case err == nil:
		ev.Kind = WriteAcknowledged
	case errors.Is(err, modbus.ErrFunctionCodeNotAllowed):
		ev.Err = err
	default:
		ev.Kind, ev.Err = WriteFailed, err
	}
	return err
}
