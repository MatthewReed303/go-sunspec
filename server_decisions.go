// SPDX-License-Identifier: MIT

package sunspec

import (
	"context"
	"errors"
	"slices"

	"github.com/otfabric/go-modbus"
)

// ServerRead describes a client read of a served device, as passed to
// ServerOptions.OnRead. It is a description that belongs to OnRead: changing
// it changes nothing the Server does. Since v0.13.0.
type ServerRead struct {
	// ClientAddr is the client's remote host:port as go-modbus reports it: a
	// network address, not an authenticated identity.
	ClientAddr string
	// ClientRole is the role of the client's certificate on a tcp+tls
	// connection, which go-modbus verified during the handshake; empty on
	// tcp and for a certificate without a usable role.
	ClientRole string
	// ConnectionID and RequestSeq are go-modbus's identifiers of the request:
	// the connection it arrived on and its position among the requests read
	// from it, as go-modbus's own reports of the same request carry them
	// (modbus.AuthorizationRequest, AuthorizationDecisionEvent,
	// ServerPDUExchange). Only the pair identifies a request; neither is a
	// metric label. Zero when the Server is called directly with a request
	// that has none. Since v0.14.0.
	ConnectionID modbus.ConnectionID
	RequestSeq   uint64
	// UnitID is the unit ID the request is addressed to: the Server's.
	UnitID uint8
	// FunctionCode is modbus.FCReadHoldingRegisters or
	// modbus.FCReadInputRegisters.
	FunctionCode modbus.FunctionCode
	// Address and Quantity are the registers read. The range lies inside the
	// device map.
	Address  uint16
	Quantity uint16
	// Models lists the models whose registers the read covers, header or
	// data, in chain order. It is empty for a read of the "SunS" marker or
	// the end marker alone.
	Models []ServerModelRef
}

// ServerModelRef names one model of a served device's chain. Since v0.13.0.
type ServerModelRef struct {
	// Index is the model's position in the chain, starting at 0: the index
	// the Server's methods take.
	Index int
	// ID is the model's SunSpec ID.
	ID uint16
}

// ServerEventKind says what a ServerEvent reports. Since v0.13.0.
type ServerEventKind uint8

const (
	// ServerWriteApplied: a client write was stored in the served registers.
	// The answer to the client is go-modbus's to write; this is not a report
	// that the client received it.
	ServerWriteApplied ServerEventKind = iota + 1
	// ServerWriteRefused: a client write was refused; nothing of it was
	// stored. Refusal says by what.
	ServerWriteRefused
	// ServerReadRefused: a client read was refused; no register was
	// returned. Refusal says by what.
	ServerReadRefused
	// ServerEventsDropped reports no request: a queue of OnEvent was full,
	// and Dropped says how many events of each kind it dropped. It is
	// delivered in their place on their lane, after the events queued before
	// them and before the first one queued after them. Its ReadRefused and
	// WriteRefused do not say which lane lost them, refusals for another
	// unit ID being ordinary: EventStats.SecurityDropped does. Since
	// v0.16.0.
	ServerEventsDropped
)

// ServerDrops counts the events of each kind a queue of a Server's OnEvent
// dropped, in a ServerEventsDropped event. Since v0.16.0.
type ServerDrops struct {
	WriteApplied uint64
	WriteRefused uint64
	ReadRefused  uint64
}

// String returns the name of the kind.
func (k ServerEventKind) String() string {
	switch k {
	case ServerWriteApplied:
		return "write applied"
	case ServerWriteRefused:
		return "write refused"
	case ServerReadRefused:
		return "read refused"
	case ServerEventsDropped:
		return "events dropped"
	default:
		return "unknown"
	}
}

// ServerRefusal says why the Server refused a request. Since v0.13.0.
type ServerRefusal uint8

const (
	// RefusedUnit: the request is for another unit ID, or is a broadcast
	// (unit ID 0). It is answered with exception 0x0B, or not at all
	// (ServerOptions.SilentToOtherUnits, broadcasts).
	RefusedUnit ServerRefusal = iota + 1
	// RefusedAddress: the Server's own checks refused the range: it is not
	// wholly inside the device map, it is for the register type the map is
	// not served in, or, for a write, it does not cover whole writable
	// points of one model served from values and nothing else (a read-only
	// point, a count point, a header, the marker, a model served from raw
	// registers). Exception 2.
	RefusedAddress
	// RefusedByDecision: ServerOptions.OnWrite or OnRead returned an error.
	// Err is that error.
	RefusedByDecision
	// RefusedDecisionFailed: OnWrite or OnRead did not return: it panicked
	// or called runtime.Goexit. go-modbus answers a panic with exception 4
	// and a Goexit not at all: it closes the connection, or, on a datagram
	// server or a serial line, nothing, and serves the next request. Err is
	// nil.
	RefusedDecisionFailed
	// RefusedDecisionEnded: OnWrite or OnRead allowed, but after an event
	// that ends a decision: the server stopped or the application closed the
	// connection (modbus.DecisionEnded), or a context that is not
	// go-modbus's was cancelled while it ran. A client that left does not
	// end a decision (since v0.14.0). Exception 4, which go-modbus does not
	// send after a stop or a close.
	RefusedDecisionEnded
	// RefusedModelChanged: the model changed while OnWrite ran (another
	// write, an update), so the write OnWrite allowed is not the one that
	// would be stored. Exception 4.
	RefusedModelChanged
	// RefusedBusy: ServerOptions.MaxPendingDecisions OnWrite and OnRead
	// calls were running, so the request was refused without asking.
	// Exception 6 (modbus.ErrServerDeviceBusy). Since v0.15.0.
	RefusedBusy
)

// String returns the name of the refusal.
func (r ServerRefusal) String() string {
	switch r {
	case RefusedUnit:
		return "other unit"
	case RefusedAddress:
		return "address"
	case RefusedByDecision:
		return "refused by decision"
	case RefusedDecisionFailed:
		return "decision failed"
	case RefusedDecisionEnded:
		return "decision ended"
	case RefusedModelChanged:
		return "model changed"
	case RefusedBusy:
		return "busy"
	default:
		return "none"
	}
}

// ServerEvent is a fact a Server reports to ServerOptions.OnEvent: a client
// write it stored, or a client read or write it refused; or, with
// ServerEventsDropped, how many of those its queue dropped. Since v0.13.0.
//
// It belongs to OnEvent: the Server keeps no reference to it, and its
// slices are built for it alone (since v0.16.0).
//
// It is the model-level counterpart of what go-modbus reports for the same
// request (ServerConfig.Metrics, Authorizer decisions, PDUTap), and joins
// them by key: ConnectionID and RequestSeq are those of the go-modbus
// reports of the same request (since v0.14.0; before, a ServerEvent was
// joined by the client's address and the order of the connection's
// requests).
type ServerEvent struct {
	Kind ServerEventKind
	// Refusal says why a request was refused; zero for ServerWriteApplied.
	Refusal ServerRefusal
	// Err is the error the request was refused with, which go-modbus turns
	// into the exception it answers: the Modbus exception error of the
	// Server's own checks, the error a decision returned, or
	// modbus.ErrServerDeviceFailure. It is nil for ServerWriteApplied and
	// RefusedDecisionFailed.
	Err error
	// ClientAddr and ClientRole identify the client as in ServerRead.
	ClientAddr string
	ClientRole string
	// ConnectionID and RequestSeq identify the request as in ServerRead.
	// Since v0.14.0.
	ConnectionID modbus.ConnectionID
	RequestSeq   uint64
	// UnitID, FunctionCode, Address and Quantity are those of the request.
	UnitID       uint8
	FunctionCode modbus.FunctionCode
	Address      uint16
	Quantity     uint16
	// Models lists the models the request's registers cover, as in
	// ServerRead; nil when the range is outside the device map and for
	// RefusedUnit.
	Models []ServerModelRef
	// Points holds, for a write the Server's checks let through, the points
	// it covers, decoded as they are once the write is applied, as in
	// ServerWrite; nil otherwise.
	Points []DecodedPoint
	// Dropped counts, for ServerEventsDropped, the events of each kind
	// that were dropped; zero otherwise, as is every other field of a
	// ServerEventsDropped event but Kind. Since v0.16.0.
	Dropped ServerDrops
}

// serverDropsEvent is the ServerEventsDropped event of g, counts by kind
// index (ServerEventKind - 1).
func serverDropsEvent(g gapCounts) ServerEvent {
	return ServerEvent{Kind: ServerEventsDropped, Dropped: ServerDrops{
		WriteApplied: g[ServerWriteApplied-1], WriteRefused: g[ServerWriteRefused-1], ReadRefused: g[ServerReadRefused-1],
	}}
}

// access describes the request being served, for decisions and events.
type access struct {
	clientAddr, clientRole string
	connID                 modbus.ConnectionID
	seq                    uint64
	unitID                 uint8
	fc                     modbus.FunctionCode
	addr, quantity         uint16
	write                  bool
	// lo and hi are the image indexes of the range, valid when inMap.
	lo, hi int
	inMap  bool
}

// modelsIn returns the models whose registers, header or data, lie in the
// image indexes [lo, hi).
func (s *Server) modelsIn(lo, hi int) []ServerModelRef {
	var out []ServerModelRef
	for i, m := range s.models {
		if m.start < hi && m.start+m.length > lo {
			out = append(out, ServerModelRef{Index: i, ID: m.id})
		}
	}
	return out
}

// refuse reports a refusal of a when OnEvent is set and returns err, the
// error the request is answered with.
func (s *Server) refuse(a *access, why ServerRefusal, err error, points []DecodedPoint) error {
	if s.onEvent != nil {
		kind := ServerReadRefused
		if a.write {
			kind = ServerWriteRefused
		}
		reportErr := err
		if why == RefusedDecisionFailed {
			reportErr = nil
		}
		s.emit(a, kind, why, reportErr, points)
	}
	return err
}

// emit queues an event for OnEvent; see eventLanes. Nothing OnEvent does
// changes what the Server does or delays it.
//
// Refusals go to the security lane. A stored write is the effect of a
// request, not a decision, and a request for another unit ID is another
// device's traffic (every frame another slave is polled with, on a shared
// line): both are ordinary. A quarter of the ordinary queue is kept for
// stored writes, which requests for other units cannot take.
func (s *Server) emit(a *access, kind ServerEventKind, why ServerRefusal, err error, points []DecodedPoint) {
	ev := ServerEvent{
		Kind: kind, Refusal: why, Err: err,
		ClientAddr: a.clientAddr, ClientRole: a.clientRole,
		ConnectionID: a.connID, RequestSeq: a.seq,
		UnitID: a.unitID, FunctionCode: a.fc, Address: a.addr, Quantity: a.quantity,
		Points: points,
	}
	if a.inMap {
		ev.Models = s.modelsIn(a.lo, a.hi)
	}
	write := kind == ServerWriteApplied
	lane := s.events.security
	if write || why == RefusedUnit {
		lane = s.events.ordinary
	}
	lane.enqueue(s.onEvent, ev, int(kind)-1, write, write)
}

// EventStats returns the counts of the delivery of ServerOptions.OnEvent:
// the events delivered and dropped, the calls that failed, and what is
// queued. All zero when OnEvent is nil. Since v0.16.0.
func (s *Server) EventStats() EventStats {
	return s.events.snapshot()
}

// decide asks a decision point, fn, and returns nil when it allowed in time.
// Otherwise it reports the refusal and returns the error the request is
// answered with: the decision's error; modbus.ErrServerDeviceFailure for a
// decision that allowed after an event that ends it (see decisionEnded). A
// decision that panics or calls runtime.Goexit is reported as failed and not
// recovered: go-modbus answers the panic with exception 4 and does not
// answer after the Goexit (see RefusedDecisionFailed), and nothing of the request takes effect. A
// decision is counted in PendingDecisions while fn runs; with
// MaxPendingDecisions running, fn is not called and the request is refused
// with modbus.ErrServerDeviceBusy.
func (s *Server) decide(ctx context.Context, a *access, points []DecodedPoint, fn func() error) error {
	if !s.admitDecision() {
		return s.refuse(a, RefusedBusy, modbus.ErrServerDeviceBusy, points)
	}
	endedBefore := ctx.Err() != nil
	returned := false
	defer func() {
		// Released however fn ends, runtime.Goexit included.
		s.pending.Add(-1)
		if !returned {
			_ = s.refuse(a, RefusedDecisionFailed, nil, points)
		}
	}()
	err := fn()
	returned = true
	if err != nil {
		return s.refuse(a, RefusedByDecision, err, points)
	}
	if decisionEnded(ctx, endedBefore) {
		return s.refuse(a, RefusedDecisionEnded, modbus.ErrServerDeviceFailure, points)
	}
	return nil
}

// admitDecision counts a decision about to be asked, unless
// MaxPendingDecisions are running; it reports whether it counted it.
func (s *Server) admitDecision() bool {
	for {
		n := s.pending.Load()
		if n >= s.maxPending {
			return false
		}
		if s.pending.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// PendingDecisions returns the number of OnWrite and OnRead calls that have
// not returned, across every Serve and go-modbus server of the Server; see
// ServerOptions.MaxPendingDecisions. Since v0.15.0.
func (s *Server) PendingDecisions() int {
	return int(s.pending.Load())
}

// decisionEnded reports whether a decision that returned on ctx has ended,
// as go-modbus's own decision points end: when the server stopped or the
// application closed the connection, at any time before the decision
// returned (modbus.DecisionEnded, which also sees a stop after the client
// left). A client that left does not end it: go-modbus cancels the context
// then with a cause that matches modbus.ErrConnectionEnded, and serves the
// requests already read. A context that is not go-modbus's (the Server
// called directly) ends a decision when it is cancelled while the decision
// runs; one already done when it was called (endedBefore) does not.
func decisionEnded(ctx context.Context, endedBefore bool) bool {
	if modbus.DecisionEnded(ctx) != nil {
		return true
	}
	if endedBefore || ctx.Err() == nil {
		return false
	}
	return !errors.Is(context.Cause(ctx), modbus.ErrConnectionEnded)
}

// decideRead asks OnRead about a read inside the device map.
func (s *Server) decideRead(ctx context.Context, a *access) error {
	r := &ServerRead{
		ClientAddr: a.clientAddr, ClientRole: a.clientRole,
		ConnectionID: a.connID, RequestSeq: a.seq,
		UnitID: a.unitID, FunctionCode: a.fc, Address: a.addr, Quantity: a.quantity,
		Models: s.modelsIn(a.lo, a.hi),
	}
	return s.decide(ctx, a, nil, func() error { return s.onRead(ctx, r) })
}

// writtenPoints decodes regs, a candidate of m with the write to the image
// indexes [lo, hi) applied, and returns the points the write covers, in
// register order. The result shares nothing with regs.
func (s *Server) writtenPoints(m *servedModel, regs []uint16, lo, hi int) []DecodedPoint {
	dm, _ := DecodeModel(slices.Clone(regs), m.schema, mustUint16(int(s.base)+m.start))
	var out []DecodedPoint
	dm.Group.Walk(func(g *DecodedGroup) {
		for i := range g.Points {
			if off := m.start + g.Points[i].RegisterOffset; off >= lo && off < hi {
				out = append(out, g.Points[i])
			}
		}
	})
	return out
}
