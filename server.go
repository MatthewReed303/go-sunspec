// SPDX-License-Identifier: MIT

package sunspec

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-modbus"
	gmsunspec "github.com/otfabric/go-modbus/sunspec"
	"github.com/otfabric/go-sunspec/registry"
)

// ServerModel defines one model of a served device.
//
// A model is given either by values, which are encoded with a schema, or by
// its data registers. The first form supports updates by point name and
// client writes; the second serves any model, including vendor models the
// registry does not know, as an opaque read-only block.
type ServerModel struct {
	// ID is the SunSpec model ID. It may be left zero when Schema is set.
	ID uint16
	// Schema is the schema the values are encoded with. Nil selects the
	// registry's schema for ID. It is ignored when Registers is set.
	Schema *registry.ModelMeta
	// Values holds the point values, see Values. Nil serves the model with
	// every point not implemented. It must be nil when Registers is set.
	Values *Values
	// Registers holds the model's data registers: what follows the ID and
	// length registers. When it is not nil the model is served from these
	// registers as they are, its length is len(Registers), and no schema is
	// applied. It must not be empty.
	Registers []uint16
}

// ServerOptions configures a Server. A nil *ServerOptions selects unit ID 1,
// base address 0 and holding registers.
type ServerOptions struct {
	// UnitID is the only Modbus unit ID the device answers. Zero selects
	// unit 1, as in DiscoverOptions.
	UnitID uint8
	// SilentToOtherUnits makes the device ignore requests for another unit
	// ID, the way a device on a serial line does: the client gets no answer
	// and runs into its timeout. By default such a request is answered with
	// exception 0x0B (gateway target device failed to respond), which tells
	// a client at once that the unit is not there. Added in v0.5.1.
	SilentToOtherUnits bool
	// BaseAddress is the register address of the "SunS" marker. The zero
	// value is address 0, one of the standard SunSpec base addresses; most
	// devices use 40000. A client only finds the device at an address it
	// probes (SunSpecDefaultBaseAddresses for this package's Discover).
	BaseAddress uint16
	// RegType is the register type the device map is served in. The zero
	// value is modbus.HoldingRegister, which is what nearly all SunSpec
	// devices use. With modbus.InputRegister the map is read-only: Modbus
	// has no function to write input registers.
	RegType modbus.RegType
	// OnWrite, when not nil, is called for every client write that passed the
	// Server's own checks, before it takes effect: the model-level decision
	// point for writes (see "Decision points" on Server). Returning nil
	// accepts the write. Returning an error rejects it: nothing changes and
	// the client receives that error as a Modbus exception (return
	// modbus.ErrIllegalDataValue to refuse a value, the answer SunSpec
	// devices give for a value out of range; an error that is not a Modbus
	// exception is reported as a server device failure).
	//
	// OnWrite runs on the go-modbus goroutine that serves the request, and
	// without the Server's lock held. What waits for it depends on the
	// transport of the go-modbus server:
	//
	//   - With connections (tcp, tcp+tls, rtuovertcp, asciiovertcp) each has
	//     a goroutine of its own: the requests of other connections, reads
	//     and writes, are served while OnWrite runs; the next request of the
	//     same connection waits for it, and the connection keeps its
	//     MaxClients slot.
	//   - A datagram server (udp, rtuoverudp) has 16 goroutines for the
	//     requests of all its clients: each OnWrite that runs holds one, and
	//     with all of them held no request is served. MaxPendingDecisions,
	//     10 by default, leaves some free; keep it below 16 there.
	//   - A serial line (rtu, ascii) has one goroutine: no request is served
	//     while OnWrite runs, so it must return at once.
	//
	// Except on a serial line, writes call OnWrite at the same time, so an
	// OnWrite that keeps state of its own protects it. ctx is the
	// connection's context, which go-modbus cancels
	// when the client disconnects, when the server stops and when the
	// application closes the connection (modbus.Server.CloseConnection),
	// and context.Cause(ctx) says which (modbus.ErrConnectionEnded,
	// modbus.ErrServerStopped, modbus.ErrConnectionClosed). Datagram and
	// serial servers have no connections: there only the server's stop
	// cancels it. It has no deadline, and nothing stops an OnWrite that
	// ignores it. OnWrite may call every method of the Server.
	//
	// The write takes effect when OnWrite returns nil and the model has not
	// changed since the write was checked. When another client write, an
	// update or SetRegisters changed the model in between, one made by
	// OnWrite itself included, the write is refused with
	// modbus.ErrServerDeviceFailure (exception 4) and nothing changes:
	// OnWrite may have seen a write that never took effect.
	//
	// A decision ends as go-modbus's own decision points end: with the
	// server's stop (Shutdown, Stop, the end of Serve's context) and with
	// modbus.Server.CloseConnection of its connection. An OnWrite that
	// returns nil after either, also when it began before, has refused, and
	// the write is refused with modbus.ErrServerDeviceFailure (since v0.13.0;
	// before, it took effect). A client that disconnects does not end it: a
	// write go-modbus read from it is decided and, allowed, stored, as
	// go-modbus serves it (since v0.14.0; v0.13.0 refused a write whose
	// client left while OnWrite ran). Called directly with a context that is
	// not go-modbus's, a decision ends when that context is cancelled while
	// OnWrite runs; one already cancelled when OnWrite was called stands.
	//
	// The ServerWrite belongs to OnWrite: changing it, its Points or its
	// Model changes nothing that is stored.
	//
	// When the Server runs behind a go-modbus server (Serve, modbus.NewServer),
	// a panic in OnWrite is recovered by go-modbus, which logs it with its
	// stack and answers the client with exception 4. An OnWrite that calls
	// runtime.Goexit leaves the request unanswered: with connections,
	// go-modbus (since v1.24.0) closes the connection and frees its slot; on
	// a datagram server or a serial line nothing is closed, and the next
	// request is served. In all cases the write does not take effect and the Server stays usable. A caller of
	// HandleHoldingRegisters gets the panic.
	//
	// Before v0.11.0 OnWrite ran with the Server locked, one call at a time,
	// and must not call its methods.
	OnWrite func(ctx context.Context, w *ServerWrite) error
	// OnRead, when not nil, is called for every client read that passed the
	// Server's own checks (the unit ID, the register type, a range inside
	// the device map), before any register is returned: the model-level
	// decision point for reads, for an application that serves the common
	// model 1 or another model only to some clients. Returning nil allows
	// the read. Returning an error refuses it: the client receives that error
	// as a Modbus exception (return modbus.ErrIllegalDataAddress, the answer
	// the Server gives for an address it does not serve; an error that is
	// not a Modbus exception is reported as a server device failure), and no
	// register is returned. It runs where OnWrite runs, with the same
	// context, and a decision that allows after the server stopped or the
	// connection was closed, panics or calls runtime.Goexit refuses as for
	// OnWrite.
	// Nil, the default, serves every read. Since v0.13.0.
	OnRead func(ctx context.Context, r *ServerRead) error
	// OnEvent, when not nil, receives a ServerEvent for every client write
	// the Server stored and every client read or write of holding or input
	// registers it refused, its own refusals and those of OnWrite and OnRead
	// included. Reads that are served are not reported: go-modbus reports
	// every request (ServerConfig.Metrics, PDUTap). Since v0.13.0.
	//
	// Delivery is asynchronous and best-effort (since v0.16.0; before, OnEvent
	// was called on the goroutine that served the request, before the
	// answer). The goroutine that serves the request queues the event once
	// its outcome is decided and goes on: it never waits for OnEvent.
	//
	// Events are delivered on two lanes, each with a queue of
	// EventQueueLength events and a goroutine of its own (since v0.21.0;
	// before, all shared one). Refusals are security events, and allowed
	// decisions are ordinary: the security lane carries every refusal but
	// RefusedUnit. The ordinary lane carries ServerWriteApplied and
	// RefusedUnit, requests for another device. So neither stored writes nor
	// the polling of other units can take the place of a refusal, and an
	// OnEvent that blocks on one does not hold a refusal up. Each lane calls
	// OnEvent one call at a time, in the order its events were queued; the
	// calls of the two lanes may overlap, and there is no order between
	// them, so an OnEvent that keeps state of its own protects it. A
	// lock or channel that OnEvent holds while it blocks joins the lanes
	// again: hold it for the change of that state only. ConnectionID and RequestSeq tell which request came first. A lane's
	// goroutine exists only while events are queued, so an idle Server holds
	// none.
	//
	// An event that finds its queue full is dropped and counted
	// (Server.EventStats, SecurityDropped for the security lane); the next
	// event OnEvent receives on that lane is then a ServerEventsDropped with
	// the number dropped of each kind. A quarter of the ordinary queue is
	// kept for ServerWriteApplied, which requests for other units cannot
	// take. A flood of refusals can fill the security lane, and a flood of
	// stored writes the ordinary one.
	//
	// OnEvent may block and may call every method of the Server: while it
	// blocks, requests are served and answered as before, Serve returns
	// within its bound, and events are queued on that lane and then dropped,
	// while the other lane goes on. A panic in
	// it is recovered and counted, and delivery goes on; a runtime.Goexit
	// ends the delivery goroutine, is counted, and a new one delivers the
	// rest. Neither changes an outcome. An OnEvent that never returns keeps
	// the goroutine of its lane, which is not replaced: at most two are left
	// after Serve returns (EventStats.Delivering, SecurityDelivering).
	//
	// OnEvent is a monitoring feed, not a system of record: what a Server
	// stores is what OnWrite allowed and what Server.Model reads, and
	// OnWrite sees every write before it is stored.
	OnEvent func(ServerEvent)
	// MaxPendingDecisions bounds the OnWrite and OnRead calls of the Server
	// that have not returned, across every go-modbus server it runs behind
	// and every Serve call: a call that ignores its context and outlives
	// the Serve that started it (Serve returns after five seconds) still
	// counts, and a later Serve does not start with a fresh count. When
	// that many are running, a request that needs a decision is refused
	// without calling OnWrite or OnRead, with modbus.ErrServerDeviceBusy
	// (exception 6) and RefusedBusy. Zero or negative selects
	// DefaultMaxPendingDecisions, 10 (since v0.21.0; before, it set no
	// bound). There is no unlimited value. A go-modbus server with a larger
	// MaxClients, or several that share the Server, may need more: with
	// the sum of their MaxClients no decision is refused while no abandoned
	// one runs. That does not hold on datagram servers, which have no
	// MaxClients.
	//
	// Reads and writes share the bound, and no client has a share of it: one
	// peer can use all of it, with 10 datagrams from one socket or with as
	// many TCP connections, and other clients' decisions are then refused
	// until its own return. modbus.ServerConfig.MaxClientsPerHost, unset by
	// default, limits one source on transports with connections; datagram
	// servers have no such limit. Server.PendingDecisions reports the count.
	// Since v0.15.0.
	MaxPendingDecisions int
	// EventQueueLength is the number of events each of OnEvent's two queues
	// holds. Zero or negative selects DefaultEventQueueLength. There is no
	// synchronous delivery. Since v0.16.0.
	EventQueueLength int
}

// DefaultMaxPendingDecisions is the number of OnWrite and OnRead calls a
// Server lets run at once when ServerOptions.MaxPendingDecisions is zero or
// negative. It is go-modbus's default MaxClients: on a transport with
// connections, each of which has one request decided at a time, one server
// with that default is never refused a decision while no abandoned one runs.
// It is below the 16 requests a go-modbus datagram server serves at once, so
// that decisions cannot hold all of them; there an 11th decision at the same
// time is refused, whichever clients the others are for. Since v0.21.0.
const DefaultMaxPendingDecisions = 10

// ServerWrite describes a client write to a served device, as passed to
// ServerOptions.OnWrite.
type ServerWrite struct {
	// ClientAddr is the address of the client, as reported by go-modbus: a
	// network address, not an authenticated identity.
	ClientAddr string
	// ClientRole is the role of the client's certificate on a tcp+tls
	// connection, which go-modbus verified during the handshake (its
	// ServerConfig.ConnectionAuthorizer decides whether the connection is
	// served at all); empty on tcp and for a certificate without a usable
	// role. Since v0.13.0.
	ClientRole string
	// ConnectionID and RequestSeq identify the request as in ServerRead.
	// Since v0.14.0.
	ConnectionID modbus.ConnectionID
	RequestSeq   uint64
	// ModelIndex is the position of the written model in the device's chain,
	// starting at 0.
	ModelIndex int
	// ModelID is the SunSpec ID of the written model.
	ModelID uint16
	// Address is the address of the first register written.
	Address uint16
	// Registers holds the register values written.
	Registers []uint16
	// Points holds the points covered by the write, in register order,
	// decoded as they will be once the write is accepted. RegisterOffset
	// tells instances of a repeating group apart.
	Points []DecodedPoint
	// Model is the whole model as it will be once the write is accepted. Its
	// RawRegisters are a copy: changing them changes nothing that is stored.
	Model *DecodedModel
}

// Server is a SunSpec device held in memory and served over Modbus: the
// "SunS" marker at the base address, then each model (ID and length
// registers, data), then the end marker.
//
// A Server is a go-modbus RequestHandler. It does not listen itself: pass it
// to modbus.NewServer, which owns the listener, the connections, logging,
// metrics and TLS, or call Serve for the common case.
//
//	srv, err := sunspec.NewServer(&sunspec.ServerOptions{BaseAddress: 40000}, models...)
//	ms, err := modbus.NewServer(&modbus.ServerConfig{URL: "tcp://0.0.0.0:1502"}, srv)
//	err = ms.Start()
//
// # Requests
//
// Reads of the configured register type are answered for any range inside the
// device map, also one that spans several models. A range that touches an
// address outside the map is answered with exception 2 (illegal data
// address), as is any request for the other register type. A request for
// another unit ID is answered with exception 0x0B (gateway target device
// failed to respond), or not at all with ServerOptions.SilentToOtherUnits. A
// request for unit ID 0, the Modbus broadcast address, is never answered and
// never carried out. Coils and discrete inputs do not exist: exception 1 (illegal function).
//
// # Writes
//
// A client may write (function codes 6 and 16) the points whose schema access
// is "RW", in a model served from values. A write must cover whole points and
// nothing else. Writing anything else is refused with exception 2 and changes
// nothing: read-only points, the marker, the ID and length registers, the
// count point of a group, part of a multi-register point, a model served from
// raw registers, an address outside the map. The Server stores the registers
// of an accepted write as they are; it does not judge values. Give an OnWrite
// function to validate or refuse writes, and an OnEvent function to observe
// them. Function codes 22 (mask write) and 23 (read/write) are not supported.
//
// # Decision points
//
// Two layers decide a request. go-modbus decides the Modbus request by what
// it knows: the connection (ServerConfig.AllowClient, ConnectionAuthorizer)
// and the function code, unit ID and register range of each request
// (ServerConfig.Authorizer), before the Server is called; go-modbus waits
// for each of those hooks at most its own timeout and refuses when it has
// not answered by then (go-modbus v1.32.0). The Server decides
// what only it knows, the SunSpec meaning of those registers: which model
// and which points a request reads or writes. Its own checks come first (the
// unit ID, the register type, the range, a write of whole writable points);
// then ServerOptions.OnRead and ServerOptions.OnWrite are asked. Both are
// supplemental: they can only refuse what the checks before them let
// through. Each grants one request; the next one is asked again. No request
// of holding or input registers reaches the device map without passing
// them, and nothing else does: coils, discrete inputs and every other
// function code are refused (exception 1) by the Server or by go-modbus.
// What a decision gets is a description: changing it changes nothing.
//
// # Updates and concurrency
//
// All methods are safe for concurrent use with each other and with requests
// being served. Each update (SetPoint, SetValues, Update, SetRegisters) and
// each accepted client write replaces a model's registers atomically: a
// single Modbus read never sees half of it. No callback, neither
// ServerOptions.OnWrite nor the function given to Update, runs with the
// Server's lock held, so a callback can call the Server's methods. A slow
// decision holds up the requests of its own connection, or, on a datagram
// or serial server, one of the goroutines all clients share; see
// ServerOptions.OnWrite. A client that
// needs several requests for one model (more than 125 registers) can see
// different updates in different requests, as with any Modbus device.
//
// The layout is fixed when the Server is created. An update cannot change the
// length of a model.
type Server struct {
	unitID  uint8
	silent  bool
	base    uint16
	regType modbus.RegType
	onWrite func(ctx context.Context, w *ServerWrite) error
	onRead  func(ctx context.Context, r *ServerRead) error
	onEvent func(ServerEvent)
	// events delivers to onEvent; nil when onEvent is.
	events *eventLanes[ServerEvent]

	// pending counts the OnWrite and OnRead calls that have not returned;
	// maxPending bounds it.
	pending    atomic.Int64
	maxPending int64

	mu sync.RWMutex
	// image holds the device map from the marker to the end marker;
	// image[0] is the register at base.
	image  []uint16
	models []*servedModel
}

// servedModel is one model in a Server's map.
type servedModel struct {
	id uint16
	// schema is nil for a model served from raw registers.
	schema *registry.ModelMeta
	// values are the values the registers were last encoded from, or decoded
	// from after a client write.
	values *Values
	// start is the index in image of the model's ID register; the model
	// occupies length registers from there, header included.
	start, length int
	slots         []pointSlot
	// gen counts the changes of the model: every update and every accepted
	// client write adds one. A callback runs without the lock on what the
	// model held at generation gen; its result is committed only when gen
	// has not moved since.
	gen uint64
}

// NewServer lays out a device from the given models, in order.
//
// It returns the error of EncodeModel for a model whose values cannot be
// encoded, an error matching ErrUnknownModel for a model given without
// registers whose ID has no schema in the registry, and an error matching
// ErrModelLayout when a model has no data registers, uses the end marker's ID
// 65535, is longer than 65535 registers, or the chain does not fit between
// the base address and address 65535. A device without models is valid: it
// serves the marker and the end marker.
//
// The models' values and registers are copied.
func NewServer(opts *ServerOptions, models ...ServerModel) (*Server, error) {
	s := &Server{unitID: 1, maxPending: DefaultMaxPendingDecisions}
	if opts != nil {
		if opts.UnitID != 0 {
			s.unitID = opts.UnitID
		}
		s.silent = opts.SilentToOtherUnits
		s.base = opts.BaseAddress
		s.regType = opts.RegType
		s.onWrite = opts.OnWrite
		s.onRead = opts.OnRead
		s.onEvent = opts.OnEvent
		if opts.MaxPendingDecisions > 0 {
			s.maxPending = int64(opts.MaxPendingDecisions)
		}
		if s.onEvent != nil {
			s.events = newEventLanes(opts.EventQueueLength, true, serverDropsEvent)
		}
	}
	if s.regType != modbus.HoldingRegister && s.regType != modbus.InputRegister {
		return nil, fmt.Errorf("sunspec: server: invalid register type %d: %w", s.regType, modbus.ErrUnexpectedParameters)
	}

	s.image = []uint16{gmsunspec.MarkerReg0, gmsunspec.MarkerReg1}
	for i := range models {
		sm, regs, err := buildServedModel(&models[i])
		if err != nil {
			return nil, fmt.Errorf("sunspec: server: model %d of the chain: %w", i, err)
		}
		if sm.id == gmsunspec.EndModelID {
			return nil, fmt.Errorf("sunspec: server: model %d of the chain: ID %d is the end marker: %w", i, sm.id, ErrModelLayout)
		}
		if len(regs) <= 2 || len(regs) > maxModelRegisters {
			return nil, fmt.Errorf("sunspec: server: model %d of the chain (ID %d): %d data registers, need 1 to 65535: %w",
				i, sm.id, len(regs)-2, ErrModelLayout)
		}
		sm.start, sm.length = len(s.image), len(regs)
		s.image = append(s.image, regs...)
		s.models = append(s.models, sm)
		if int(s.base)+len(s.image)+2 > 0x10000 {
			return nil, fmt.Errorf("sunspec: server: model %d of the chain (ID %d) ends past address 65535 from base address %d: %w",
				i, sm.id, s.base, ErrModelLayout)
		}
	}
	s.image = append(s.image, gmsunspec.EndModelID, gmsunspec.EndModelLength)
	if int(s.base)+len(s.image) > 0x10000 {
		return nil, fmt.Errorf("sunspec: server: the device map does not fit at base address %d: %w", s.base, ErrModelLayout)
	}
	return s, nil
}

// buildServedModel encodes one ServerModel. The returned registers hold the
// whole model, header included.
func buildServedModel(m *ServerModel) (*servedModel, []uint16, error) {
	if m.Registers != nil {
		if m.Values != nil {
			return nil, nil, &EncodeError{ModelID: m.ID, Message: "both Values and Registers are given"}
		}
		n, ok := toUint16(len(m.Registers))
		if !ok {
			return nil, nil, fmt.Errorf("model %d: %d data registers: %w", m.ID, len(m.Registers), ErrModelLayout)
		}
		regs := make([]uint16, 2, len(m.Registers)+2)
		regs[0], regs[1] = m.ID, n
		return &servedModel{id: m.ID}, append(regs, m.Registers...), nil
	}
	schema := m.Schema
	if schema == nil {
		schema = registry.ByID(m.ID)
	}
	if schema == nil {
		return nil, nil, fmt.Errorf("%w: model %d has no schema in the registry, give its registers", ErrUnknownModel, m.ID)
	}
	if m.ID != 0 && m.ID != schema.ID {
		return nil, nil, &EncodeError{ModelID: m.ID, Message: fmt.Sprintf("the schema given is that of model %d", schema.ID)}
	}
	values := m.Values.Clone()
	regs, slots, err := encodeModel(schema, values)
	if err != nil {
		return nil, nil, err
	}
	return &servedModel{id: schema.ID, schema: schema, values: values, slots: slots}, regs, nil
}

// UnitID returns the Modbus unit ID the device answers.
func (s *Server) UnitID() uint8 { return s.unitID }

// BaseAddress returns the register address of the "SunS" marker.
func (s *Server) BaseAddress() uint16 { return s.base }

// RegType returns the register type the device map is served in.
func (s *Server) RegType() modbus.RegType { return s.regType }

// Models returns where each model sits in the device map, in chain order,
// without the end marker: what a client's discovery finds. The position of a
// model in the result is the index the other methods take.
func (s *Server) Models() []ModelHeader {
	out := make([]ModelHeader, len(s.models))
	for i, m := range s.models {
		// NewServer checked that the map, end marker included, fits below
		// address 65536.
		start := int(s.base) + m.start
		out[i] = ModelHeader{
			ID:           m.id,
			Length:       mustUint16(m.length - 2),
			StartAddress: mustUint16(start),
			EndAddress:   mustUint16(start + m.length - 1),
			NextAddress:  mustUint16(start + m.length),
		}
	}
	return out
}

// model returns the model at index, or an error matching ErrUnknownModel.
func (s *Server) model(index int) (*servedModel, error) {
	if index < 0 || index >= len(s.models) {
		return nil, fmt.Errorf("%w: the server has no model at index %d (%d models)", ErrUnknownModel, index, len(s.models))
	}
	return s.models[index], nil
}

// registers returns the model's registers inside the image. The caller holds
// the lock.
func (s *Server) registers(m *servedModel) []uint16 {
	return s.image[m.start : m.start+m.length]
}

// Model returns the model at index of the chain as it is served right now,
// decoded the way a client reads it; client writes that were accepted are
// visible in it. The result is a snapshot that the caller owns.
//
// A model served from raw registers yields a DecodedModel holding only the
// data registers in RawRegisters and a warning, as Device.ReadModel does for
// a model without schema. Model returns an error matching ErrUnknownModel
// for an index outside the chain.
func (s *Server) Model(index int) (*DecodedModel, error) {
	m, err := s.model(index)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	regs := append([]uint16(nil), s.registers(m)...)
	s.mu.RUnlock()

	addr := mustUint16(int(s.base) + m.start)
	if m.schema == nil {
		return &DecodedModel{
			ModelID:         m.id,
			Name:            fmt.Sprintf("unknown_%d", m.id),
			InstanceAddress: addr,
			RawRegisters:    regs[2:],
			Warnings:        []string{"no schema available, returning raw registers only"},
		}, nil
	}
	return DecodeModel(regs, m.schema, addr)
}

// Update changes the values of the model at index of the chain in one atomic
// step. fn receives a copy of the model's current values, including what
// clients wrote, and modifies it; when fn returns nil the model is encoded
// from the result and replaces the served registers.
//
// Nothing changes when Update returns an error: the error fn returned,
// ErrContended (see below), the error of EncodeModel for values that cannot
// be encoded, an error matching
// ErrModelLayout when the new values would change the model's length (a
// different number of group instances), ErrUnknownModel for an index outside
// the chain, or ErrEncode for a model served from raw registers (use
// SetRegisters).
//
// fn runs on the goroutine that called Update, without the Server's lock
// held: requests are served while it runs, updates made on other goroutines
// run their functions at the same time, and fn may call the Server's methods
// to read. When the model changes while fn runs (a client write, another
// update), Update calls fn again with a copy of the new values, so fn may be
// called more than once and must do nothing but change its v. After
// MaxUpdateAttempts calls that each saw the model change, Update returns an
// error matching ErrContended and nothing changes: an fn that changes this
// model through the Server each time it is called gets it, as does an
// update that clients' writes to the model keep overtaking (since v0.15.0;
// before, Update called fn for ever). v belongs to that call of fn and is valid only until fn
// returns: what fn leaves in it becomes the model's values, so keep v.Clone()
// to use the values later. A panic in fn reaches the caller of Update, and
// nothing changes.
//
// Before v0.11.0 fn ran with the Server locked, once, and must not call the
// Server's methods.
func (s *Server) Update(index int, fn func(v *Values) error) error {
	m, err := s.model(index)
	if err != nil {
		return err
	}
	if m.schema == nil {
		return &EncodeError{ModelID: m.id, Message: "the model is served from raw registers and has no values; use SetRegisters"}
	}
	for attempt := 1; ; attempt++ {
		s.mu.RLock()
		values := m.values.Clone()
		gen := m.gen
		s.mu.RUnlock()

		if values == nil {
			values = &Values{}
		}
		if fn != nil {
			if err := fn(values); err != nil {
				return err
			}
		}
		regs, slots, err := encodeModel(m.schema, values)
		if err != nil {
			return err
		}
		if len(regs) != m.length {
			return fmt.Errorf("sunspec: server: model %d would change from %d to %d registers: %w",
				m.id, m.length-2, len(regs)-2, ErrModelLayout)
		}
		if s.commitIf(m, gen, regs, values, slots) {
			return nil
		}
		// The model changed while fn ran: run it again on the new values,
		// a bounded number of times.
		if attempt == MaxUpdateAttempts {
			return fmt.Errorf("sunspec: server: model %d changed during each of %d attempts: %w",
				m.id, MaxUpdateAttempts, ErrContended)
		}
	}
}

// MaxUpdateAttempts is the number of times Update calls its function before
// it gives up with ErrContended because the model changed while each call
// ran. Since v0.15.0.
const MaxUpdateAttempts = 16

// commitIf replaces the model's registers, values and slots when its
// generation is still gen, and reports whether it did. slots nil keeps the
// model's slots.
func (s *Server) commitIf(m *servedModel, gen uint64, regs []uint16, values *Values, slots []pointSlot) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.gen != gen {
		return false
	}
	s.commit(m, regs, values, slots)
	return true
}

// commit replaces the model's registers, values and slots (nil: kept) and
// moves its generation on. The caller holds the lock.
func (s *Server) commit(m *servedModel, regs []uint16, values *Values, slots []pointSlot) {
	copy(s.registers(m), regs)
	m.values = values
	if slots != nil {
		m.slots = slots
	}
	m.gen++
}

// SetValues replaces all values of the model at index of the chain: points
// that values does not hold become not implemented. It is Update with a
// function that discards the current values, and returns the same errors.
// values is copied.
func (s *Server) SetValues(index int, values *Values) error {
	values = values.Clone()
	return s.Update(index, func(v *Values) error {
		*v = Values{}
		if values != nil {
			*v = *values
		}
		return nil
	})
}

// SetPoint sets one point of the top-level group of the model at index of
// the chain, leaving every other value as it is. A nil value makes the point
// not implemented. Use Update to change points of nested groups or several
// points at once. It returns the errors of Update.
func (s *Server) SetPoint(index int, name string, value any) error {
	return s.Update(index, func(v *Values) error {
		v.Set(name, value)
		return nil
	})
}

// SetRegisters replaces the data registers (what follows the ID and length
// registers) of the model at index of the chain. It works for every model.
// For a model served from values, those values are replaced by what the new
// registers decode to, and the registers must describe the same group
// structure as before: the same counts, nothing left over.
//
// Nothing changes when SetRegisters returns an error: one matching
// ErrModelLayout when len(data) is not the model's length or the registers
// would change the group structure, or ErrUnknownModel for an index outside
// the chain. data is copied.
func (s *Server) SetRegisters(index int, data []uint16) error {
	m, err := s.model(index)
	if err != nil {
		return err
	}
	if len(data) != m.length-2 {
		return fmt.Errorf("sunspec: server: model %d has %d data registers, %d given: %w",
			m.id, m.length-2, len(data), ErrModelLayout)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.schema == nil {
		copy(s.registers(m)[2:], data)
		m.gen++
		return nil
	}

	regs := make([]uint16, m.length)
	copy(regs, s.registers(m)[:2])
	copy(regs[2:], data)
	dm, decErr := DecodeModel(regs, m.schema, 0)
	values := dm.Values()
	_, slots, err := encodeModel(m.schema, values)
	if decErr != nil || err != nil || !sameLayout(slots, m.slots) {
		return fmt.Errorf("sunspec: server: model %d: the registers describe a different group structure: %w", m.id, ErrModelLayout)
	}
	s.commit(m, regs, values, nil)
	return nil
}

// sameLayout reports whether two encodings place the same points at the same
// offsets.
func sameLayout(a, b []pointSlot) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].offset != b[i].offset || a[i].meta != b[i].meta {
			return false
		}
	}
	return true
}

// HandleCoils rejects every coil request with modbus.ErrIllegalFunction: a
// SunSpec device map has no coils.
func (s *Server) HandleCoils(_ context.Context, _ *modbus.CoilsRequest) ([]bool, error) {
	return nil, modbus.ErrIllegalFunction
}

// HandleDiscreteInputs rejects every discrete input request with
// modbus.ErrIllegalFunction.
func (s *Server) HandleDiscreteInputs(_ context.Context, _ *modbus.DiscreteInputsRequest) ([]bool, error) {
	return nil, modbus.ErrIllegalFunction
}

// HandleHoldingRegisters serves reads and writes of holding registers as
// described on Server. A nil request is answered with
// modbus.ErrServerDeviceFailure.
func (s *Server) HandleHoldingRegisters(ctx context.Context, req *modbus.HoldingRegistersRequest) ([]uint16, error) {
	if req == nil {
		return nil, modbus.ErrServerDeviceFailure
	}
	a := access{
		clientAddr: req.ClientAddr, clientRole: req.ClientRole,
		connID: req.ConnectionID, seq: req.RequestSeq,
		unitID: req.UnitID, fc: req.FunctionCode, addr: req.Addr, quantity: req.Quantity, write: req.IsWrite,
	}
	if req.IsWrite {
		// Quantity is what the request says; Args is what is written.
		if n, ok := toUint16(len(req.Args)); ok {
			a.quantity = n
		}
	}
	if err := s.unit(req.UnitID); err != nil {
		return nil, s.refuse(&a, RefusedUnit, err, nil)
	}
	if s.regType != modbus.HoldingRegister {
		return nil, s.refuse(&a, RefusedAddress, modbus.ErrIllegalDataAddress, nil)
	}
	if req.IsWrite {
		return nil, s.write(ctx, &a, req.Args)
	}
	return s.read(ctx, &a)
}

// HandleInputRegisters serves reads of input registers when the Server was
// created with RegType modbus.InputRegister; otherwise every address is
// answered with modbus.ErrIllegalDataAddress. A nil request is answered with
// modbus.ErrServerDeviceFailure.
func (s *Server) HandleInputRegisters(ctx context.Context, req *modbus.InputRegistersRequest) ([]uint16, error) {
	if req == nil {
		return nil, modbus.ErrServerDeviceFailure
	}
	a := access{
		clientAddr: req.ClientAddr, clientRole: req.ClientRole,
		connID: req.ConnectionID, seq: req.RequestSeq,
		unitID: req.UnitID, fc: req.FunctionCode, addr: req.Addr, quantity: req.Quantity,
	}
	if err := s.unit(req.UnitID); err != nil {
		return nil, s.refuse(&a, RefusedUnit, err, nil)
	}
	if s.regType != modbus.InputRegister {
		return nil, s.refuse(&a, RefusedAddress, modbus.ErrIllegalDataAddress, nil)
	}
	return s.read(ctx, &a)
}

// unit decides whether a request for unitID is this device's: nil when it
// is, otherwise what go-modbus is to do with it.
func (s *Server) unit(unitID uint8) error {
	switch {
	case unitID == s.unitID:
		return nil
	case unitID == 0 || s.silent:
		// A broadcast is never answered; it is not carried out either.
		return modbus.ErrNoResponse
	default:
		return modbus.ErrGWTargetFailedToRespond
	}
}

// span returns the image indexes [lo, hi) of a register range, or ok false
// when the range is empty or not wholly inside the device map.
func (s *Server) span(addr, quantity uint16) (lo, hi int, ok bool) {
	lo = int(addr) - int(s.base)
	hi = lo + int(quantity)
	return lo, hi, quantity > 0 && lo >= 0 && hi <= len(s.image)
}

func (s *Server) read(ctx context.Context, a *access) ([]uint16, error) {
	lo, hi, ok := s.span(a.addr, a.quantity)
	if !ok {
		return nil, s.refuse(a, RefusedAddress, modbus.ErrIllegalDataAddress, nil)
	}
	a.lo, a.hi, a.inMap = lo, hi, true
	if s.onRead != nil {
		if err := s.decideRead(ctx, a); err != nil {
			return nil, err
		}
	}
	out := make([]uint16, hi-lo)
	s.mu.RLock()
	copy(out, s.image[lo:hi])
	s.mu.RUnlock()
	return out, nil
}

// write applies a client write, or returns the Modbus exception that refuses
// it.
func (s *Server) write(ctx context.Context, a *access, args []uint16) error {
	quantity, ok := toUint16(len(args))
	if !ok {
		return s.refuse(a, RefusedAddress, modbus.ErrIllegalDataAddress, nil)
	}
	lo, hi, ok := s.span(a.addr, quantity)
	if !ok {
		return s.refuse(a, RefusedAddress, modbus.ErrIllegalDataAddress, nil)
	}
	a.lo, a.hi, a.inMap = lo, hi, true
	// A valid write lies inside the data of one model: anything longer
	// crosses a header.
	index := -1
	for i, m := range s.models {
		if lo >= m.start+2 && hi <= m.start+m.length {
			index = i
			break
		}
	}
	if index < 0 || s.models[index].schema == nil {
		return s.refuse(a, RefusedAddress, modbus.ErrIllegalDataAddress, nil)
	}
	m := s.models[index]
	addr := mustUint16(int(s.base) + m.start)

	if s.onWrite == nil {
		s.mu.Lock()
		regs, err := s.candidate(m, lo, hi, args)
		if err != nil {
			s.mu.Unlock()
			return s.refuse(a, RefusedAddress, err, nil)
		}
		// The model keeps its length and its counts, so it decodes as before.
		dm, _ := DecodeModel(regs, m.schema, addr)
		s.commit(m, regs, dm.Values(), nil)
		s.mu.Unlock()
		if s.onEvent != nil {
			s.emit(a, ServerWriteApplied, 0, nil, s.writtenPoints(m, regs, lo, hi))
		}
		return nil
	}

	// OnWrite runs without the lock, on a candidate built from a snapshot;
	// the candidate is committed only if the model has not changed since.
	s.mu.RLock()
	regs, err := s.candidate(m, lo, hi, args)
	gen := m.gen
	s.mu.RUnlock()
	if err != nil {
		return s.refuse(a, RefusedAddress, err, nil)
	}
	// OnWrite gets a model of its own: what it does with it changes neither
	// regs nor values.
	dm, _ := DecodeModel(slices.Clone(regs), m.schema, addr)
	values := dm.Values()
	w := &ServerWrite{
		ClientAddr:   a.clientAddr,
		ClientRole:   a.clientRole,
		ConnectionID: a.connID,
		RequestSeq:   a.seq,
		ModelIndex:   index,
		ModelID:      m.id,
		Address:      a.addr,
		Registers:    append([]uint16(nil), args...),
		Model:        dm,
	}
	dm.Group.Walk(func(g *DecodedGroup) {
		for i := range g.Points {
			if off := m.start + g.Points[i].RegisterOffset; off >= lo && off < hi {
				w.Points = append(w.Points, g.Points[i])
			}
		}
	})
	// The event gets points of its own, decoded apart from what OnWrite is
	// given.
	var points []DecodedPoint
	if s.onEvent != nil {
		points = s.writtenPoints(m, regs, lo, hi)
	}
	if err := s.decide(ctx, a, points, func() error { return s.onWrite(ctx, w) }); err != nil {
		return err
	}
	if !s.commitIf(m, gen, regs, values, nil) {
		return s.refuse(a, RefusedModelChanged, modbus.ErrServerDeviceFailure, points)
	}
	if s.onEvent != nil {
		s.emit(a, ServerWriteApplied, 0, nil, points)
	}
	return nil
}

// candidate checks that a write of args to the image indexes [lo, hi) of m
// covers whole writable points and nothing else, and returns the model's
// registers, header included, with the write applied. The caller holds the
// lock, for reading at least.
func (s *Server) candidate(m *servedModel, lo, hi int, args []uint16) ([]uint16, error) {
	// Every register of the write must belong to a point. A caller's schema
	// may have overlapping points, so the registers are marked rather than
	// the point sizes summed.
	covered := make([]bool, hi-lo)
	for i := range m.slots {
		sl := &m.slots[i]
		from, to := m.start+sl.offset, m.start+sl.offset+sl.meta.Size
		if to <= lo || from >= hi {
			continue
		}
		if !sl.writable || from < lo || to > hi {
			return nil, modbus.ErrIllegalDataAddress
		}
		for r := from; r < to; r++ {
			covered[r-lo] = true
		}
	}
	if slices.Contains(covered, false) {
		return nil, modbus.ErrIllegalDataAddress
	}
	regs := append([]uint16(nil), s.registers(m)...)
	copy(regs[lo-m.start:], args)
	return regs, nil
}

// serveShutdownTimeout bounds how long Serve waits for connections to end.
// Tests shorten it.
var serveShutdownTimeout = 5 * time.Second

// Serve listens as conf says and serves the device until ctx is done, then
// shuts the listener and its connections down and returns nil. It is a
// convenience for
//
//	ms, err := modbus.NewServer(conf, s)
//	err = ms.Start()
//	<-ctx.Done()
//	err = ms.Shutdown(...)
//
// and the one place where this package opens a listener; use those calls
// directly to control the lifecycle yourself. conf.URL selects the
// transport, and Serve passes it to go-modbus as it is: "tcp://host:port"
// and "tcp+tls://host:port"; "rtu:///dev/ttyUSB0", one slave on a serial
// line with the line settings of conf (since go-modbus v1.34.0); and, since
// go-modbus v1.35.0, "ascii://" (serial), "udp://", "rtuovertcp://",
// "rtuoverudp://" and "asciiovertcp://" (go-modbus API.md, "Server
// transports"). On the serial framings set conf.UnitIDs to the device's
// unit ID, so that go-modbus drops the frames of other units unanswered:
// go-modbus requires it on ascii://, and ServerOptions.SilentToOtherUnits
// has the same effect on the others. conf also carries the idle timeout,
// client limit, TLS material, logger and metrics.
//
// Serve returns the go-modbus error when conf is invalid or the address
// cannot be listened on, and the shutdown error when connections do not end
// within five seconds: one matching context.DeadlineExceeded, when a
// request is still being served then (an OnWrite that does not return, say).
// Serve does not wait for that request. Each call builds a new go-modbus
// server, whose MaxClients counts only its own connections; an OnWrite or
// OnRead left running by an earlier Serve counts in PendingDecisions and
// against ServerOptions.MaxPendingDecisions until it returns.
func (s *Server) Serve(ctx context.Context, conf *modbus.ServerConfig) error {
	ms, err := modbus.NewServer(conf, s)
	if err != nil {
		return err
	}
	if err := ms.Start(); err != nil {
		return err
	}
	<-ctx.Done()
	sctx, cancel := context.WithTimeout(context.Background(), serveShutdownTimeout)
	defer cancel()
	return ms.Shutdown(sctx)
}
