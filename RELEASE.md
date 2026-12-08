# go-sunspec Releases

## Unreleased

Points in groups are written and read by their point path: the DER controls of IEEE 1547 (the power factor settings of model 704, the curves of models 705 to 712) are in groups, and `WritePoint` wrote the top-level group only.

### Added

- **Point paths.** `"PFWInj.PF"` names point `PF` of the group `PFWInj` (which occurs once), `"Crv[2].Pt[3].V"` point `V` of the third `Pt` of the second `Crv`; instances are counted from 1, as `DecodedGroup.Index` counts them. `DecodedModel.PointAt(path)` returns the point a path names.
- **`WritePoint` takes a point path.** It writes the point of that group instance, scaled by the scale factor the decoder resolves for it (its own group instance first, then the enclosing ones), with the same checks as a top-level point: access `RW`, not a count point, a usable scale factor, nothing sent before every check passed. A path that names no point of the schema, a repeating group without its instance or an instance the device does not hold fails with `ErrPointNotFound` before anything is sent.
- **`ReadPoint` takes a point path.** A name without a dot or a bracket is looked up as before.

### Changed

- A name with a dot or a bracket given to `WritePoint` or `ReadPoint` is read as a point path. No point of the SunSpec models has such a name; before, it failed with `ErrPointNotFound`.

### Tests

- `TestWritePointPath`, `TestWritePointPathRefusals`, `TestWritePointPathGroupOnce`: points of repeating, nested and once-occurring groups written and read back, their neighbours unchanged, every refusal before anything is sent.
- `TestWritePointPathOfRegistryModels`: model 704 `PFWInj.PF` (scaled by the top-level `PF_SF`) and `PFWInj.Ext`, model 705 `Crv[1].Pt[2].V`.
- `TestParsePointPath`, `TestPointAt`.

---

## v0.21.0

**Date:** 2026-12-23
**Previous release:** v0.20.0

The repository follows otfabric/engineering policy 1.11 (was 1.7). `OnEvent` delivers refusals and ordinary events from a queue and a goroutine each, so that ordinary traffic can no longer take the place of a refusal or hold it up, and the `OnWrite` and `OnRead` calls that have not returned are bounded by default. Nothing changes on the wire, except that a request beyond that bound is answered with exception 6. Exported API: additions only.

### Breaking

Behaviour changes in a minor, as remediation of resource-bounding defects (otfabric/engineering ADR-0021, ADR-0022). No option restores the old behaviour: a shared queue would let ordinary traffic drop reports of refusals again, and an unlimited value would bring back the unbounded growth.

- **`ServerOptions.OnEvent` and `WriteOptions.OnEvent` are called from two goroutines.**
  - Before: one queue of `EventQueueLength` events and one goroutine carried everything. With `OnEvent` slow or blocked, 257 stored writes, or 193 requests for other unit IDs on a shared line, were enough to drop the report of a write `OnWrite` refused.
  - Now: two lanes, each with a queue of `EventQueueLength` events and a goroutine of its own. The security lane carries the refusals, all but `RefusedUnit`; on a client `WriteFailed`, and `WriteNotSent` for `ErrWriteRefused`, `ErrPointNotWritable`, `ErrModelChanged` and `modbus.ErrFunctionCodeNotAllowed`. The ordinary lane carries `ServerWriteApplied` and `RefusedUnit`; on a client `WriteAcknowledged` and every other `WriteNotSent`.
  - **Overlap and order.** Each lane still makes one call at a time, in order. A call of one lane may overlap one of the other, and a refusal may be reported before a stored write that preceded it.
  - **Gap events.** `ServerEventsDropped` and `WriteEventsDropped` tell the drops of the lane they are delivered on, so there can be two.
  - **The reserve.** A quarter of the ordinary queue stays reserved for `ServerWriteApplied`, against requests for other units; refusals are no longer in that queue. The two queues of a `Server` or `WriteOptions` take twice the memory of the one (92 KiB at the default length).
  - Who notices: an `OnEvent` that keeps state without a lock, or that relies on the order of refusals and stored writes; a test that checks that order.
- **`MaxPendingDecisions` zero or negative is 10, not unlimited** (`DefaultMaxPendingDecisions`; also in `devicefile.ServerOptions`).
  - Before: no bound. Each `Serve` builds a go-modbus server with a `MaxClients` budget of its own, so an `OnWrite` that ignores its context left more calls behind with each `Serve`: with `MaxClients: 1`, three calls after three `Serve`. On `udp://`, 16 such calls held every goroutine of the server.
  - Now: with 10 `OnWrite` and `OnRead` calls running, a request that needs a decision is refused at once with exception 6 (`modbus.ErrServerDeviceBusy`, `RefusedBusy`).
  - Why 10: it is go-modbus's default `MaxClients`, and a connection has one request decided at a time, so on a transport with connections one server with that default is never refused a decision while no abandoned one runs. It is below the 16 requests a go-modbus datagram server serves at once, so decisions cannot hold all of them; an 11th decision at the same time is refused there, whichever clients the others are for.
  - One budget for reads, writes and all clients: one peer can use all of it. `MaxClientsPerHost` limits one source on transports with connections (LIMITATIONS.md).
  - Who notices: an application whose decisions take long and that sets `MaxClients` above 10, runs several go-modbus servers on one `Server`, or serves datagrams and has more than 10 decisions running at once, from any number of clients; and one with 10 decisions that never return, which gets exception 6 where it accepted more.
- **Migration.**

  ```go
  // Before: safe, because OnEvent was called one event at a time.
  var refused, stored int
  opts := &sunspec.ServerOptions{OnEvent: func(e sunspec.ServerEvent) {
      if e.Kind == sunspec.ServerWriteApplied { stored++ } else { refused++ }
      forward(e) // may block
  }}

  // Now: protect what both lanes use, for the update only. A lock held
  // while OnEvent blocks joins the lanes again: a stored write that waits
  // in forward would hold up every refusal. ConnectionID and RequestSeq
  // order the events of a connection.
  var mu sync.Mutex
  opts := &sunspec.ServerOptions{
      OnEvent: func(e sunspec.ServerEvent) {
          mu.Lock()
          if e.Kind == sunspec.ServerWriteApplied { stored++ } else { refused++ }
          mu.Unlock()
          forward(e) // may block; called by both lanes, so safe for concurrent use
      },
      // A go-modbus server with MaxClients 64 whose decisions can take long:
      MaxPendingDecisions: 64,
  }
  // Refusals lost, apart from everything lost:
  st := srv.EventStats() // st.SecurityDropped, st.Dropped
  ```

- **Consumers.** sunspecctl, sunspec-explorer and sunspec-interop were searched in their local checkouts on 2026-12-23. None sets `OnEvent` or `MaxPendingDecisions` or uses `Device.WriteOptions`. sunspecctl's `serve` sets an `OnWrite` that returns at once and lets one write in at a time. None needs a change.

### Added

- `EventStats.SecurityDropped`: the events the security lane dropped, which are in `Dropped` too. `EventStats.SecurityDelivering`: a call of the security lane is running.
- `DefaultMaxPendingDecisions` (10).

### Changed

- The policy pin is 1.11: `.otfabric/policy.yaml`, AGENTS.md, and the docs check of `docs.yml` at engineering v1.11.2.

### Documentation

- **`OnWrite` and `OnRead` on transports without connections.** Their contract (doc comments, API.md, SECURITY.md) said that the requests of other connections are served while a decision runs. That holds for `tcp`, `tcp+tls`, `rtuovertcp` and `asciiovertcp`. Since go-modbus v1.35.0 `Serve` also accepts `udp` and `rtuoverudp`, whose 16 goroutines serve every client, and since v1.34.0 serial lines, which have one. The contract now says what a decision holds on each, and that a `runtime.Goexit` in it closes nothing on datagram and serial servers: the request stays unanswered and the next is served.
- **OBSERVABILITY.md, Security-event capacity:** admission, saturation, delivery and shutdown of both lanes.
- **LIMITATIONS.md, Inherited from go-modbus:** the go-modbus findings MB-3, MB-4 and MB-7 are closed; what remains is listed. TESTING.md no longer says that row C11 is not met, and INTEROPERABILITY.md names the go-modbus version in go.mod.

### Tests

- New, each failing with the behaviour of v0.20.0: `TestServerRefusalPastOrdinaryFlood`, `TestWritePointRefusalPastAcknowledgedFlood`, `TestC11DefaultBoundAcrossServes`, `TestC01DatagramDecisionsLeaveRoom`.
- New: `TestServerOtherUnitsLeaveTheReserve`, `TestWriteEventSecurityRelevant`, `TestC11AbandonedDecisionLeavesOnlyItsGoroutine`.
- Rewritten, because they asserted the shared queue: `TestServerEventFlood` (refusals and stored writes in one queue, with the reserve against refusals) and `TestC01ServerObserverBlocks` (the order and the drops of both kinds behind one blocked call). Both now fail with the shared queue.
- Changed to wait for an event before the next request, because the lanes keep no order between them; what they assert is unchanged: `TestServerEvents`, `TestServerEventsOfTheServerAlone`, `TestServerFactKeys`, `TestWritePointEvents`.

---

## v0.20.0

**Date:** 2026-12-12
**Previous release:** v0.19.0

Built on go-modbus v1.35.0 (was v1.34.1). go-sunspec's code is unchanged and its tests pass with the race detector. The exported API is unchanged. `Serve` passes the caller's `ServerConfig` to go-modbus as it is, so the server framings go-modbus v1.35.0 adds, and its changes to the `rtu://` server, reach the servers `Serve` builds: this is a minor, see Breaking, and go-modbus RELEASE.md v1.35.0 with its [upgrading notes](https://github.com/otfabric/go-modbus/blob/main/docs/upgrading.md). The go-modbus client is unchanged in that release.

### Breaking

- **The `rtu://` server that `Serve` builds** (go-modbus v1.35.0, relative to v1.34.x):
  - **2 stop bits without parity.** Before: with `StopBits` 0 the port kept its default, 1 (8N1). Now: 8N2 without parity, 8x1 with it, as MODBUS over Serial Line V1.02 section 2.5.1 requires. Restore: `StopBits: 1`.
  - **`PDUTap` is called** for each request (a broadcast with a nil `Response`). Restore: a tap skips the exchanges whose `ClientAddr` is the device path.
  - **A `ConnectionID` per `Start`** instead of 0.
  - **Reserved and vendor Diagnostics (FC08) sub-functions end at the line's silence**, so a request longer than 8 bytes is read whole instead of being dropped.
  - **`ProtocolViolation.Closed` is false**, as a serial line closes nothing.
  - Who notices: an application that serves SunSpec over `rtu://` through `Serve`, in particular one on an 8N1 line without parity that relied on the port's default stop bits.

### Added

- **`Serve` accepts the server framings of go-modbus v1.35.0:** `ascii://` (one slave on a serial line), `udp://`, `rtuovertcp://`, `rtuoverudp://` and `asciiovertcp://`. Up to v0.19.0 `Serve` returned go-modbus's configuration error for each (unsupported scheme). go-modbus checks `ServerConfig.UnitIDs` per scheme: required on `ascii://`, refused on `tcp://`, `tcp+tls://` and `udp://`. On the serial framings set it to the device's unit ID, or set `ServerOptions.SilentToOtherUnits`, so that requests for other units are not answered. A `udp://` or `rtuoverudp://` server does not authenticate the source of a datagram (go-modbus SECURITY.md). The `Serve` doc, API.md and the README list the schemes; SECURITY.md says that a datagram's source address can be forged.

### Changed

- go-modbus v1.34.1 → v1.35.0 in go.mod. The README states the requirement.

### Tests

- `TestServerServeNetworkFramings`: a go-modbus client discovers the device over `udp://`, `rtuoverudp://`, `rtuovertcp://` and `asciiovertcp://` on loopback, the RTU and ASCII framings with `UnitIDs`. At go-modbus v1.34.1 it fails: `Serve` returned a `ConfigurationError` for `URL`.
- `TestServerServeUnitIDsChecked`: `Serve` returns go-modbus's `ConfigurationError` for `UnitIDs` on `ascii://` without them and on `udp://` with them.

---

## v0.19.0

**Date:** 2026-12-12
**Previous release:** v0.18.1

Built on go-modbus v1.34.1 (was v1.33.0; v1.34.1 changes only the modbus-cli binaries). go-sunspec's code is unchanged and its tests pass with the race detector. The exported API is unchanged. go-sunspec now requires go-modbus v1.34.1, so the behaviour changes of v1.34.0 reach the servers that `Serve` builds from the caller's `ServerConfig`, and the clients that go-sunspec's users build: this is a minor, see Breaking, and go-modbus RELEASE.md v1.34.0 with its [upgrading notes](https://github.com/otfabric/go-modbus/blob/main/docs/upgrading.md).

### Breaking

- **The accept loop of the servers `Serve` builds.**
  - Before: one goroutine wrote the warning of a refused connection or a failed `Accept` to the `ServerConfig.Logger` and then made its report to the `ServerConfig.Metrics`, and 64 events shared one queue.
  - Now: the reports and the warnings are delivered by two goroutines of go-modbus, in no fixed order between them, each with 64 places. The line that counted the dropped events is replaced by one line for dropped log entries and one for dropped reports.
  - Who notices: a caller of `Serve` whose `Logger` and `Metrics` join a refusal's warning to its report by their order, or whose alerting matches the old line. `Serve` itself sets neither.
- **Clients.** A `modbus.Client` that reads or writes through go-sunspec belongs to the application, and so does its configuration. With go-modbus v1.34.0 the goroutine that delivers `ClientConnectionMetrics` events no longer logs, and a request's `TLSHandshakeMetrics` and `ResponseAnomalyMetrics` reports have 64 places of their own; their losses are counted in `ClientInfo.SecurityEventsDropped`. Who notices: nobody whose `Logger` returns at once.

### Added

- **`Serve` serves an `rtu://` URL.** go-modbus v1.34.0 serves one slave on a serial line (`rtu:///dev/ttyUSB0`, with the line settings of the `ServerConfig`), and `Serve` passes the URL through. Up to v0.18.1 `Serve` returned go-modbus's configuration error for it (unsupported scheme). On a line shared with other devices, set `ServerOptions.SilentToOtherUnits`, so that requests for other unit IDs are not answered. The `Serve` doc, API.md and the README say so.

### Changed

- go-modbus v1.33.0 → v1.34.1 in go.mod. The README states the requirement.

### Tests

- `TestServerServeRTUURLOpensTheSerialPort`: `Serve` with an `rtu://` URL of a port that does not exist fails opening the port, not with a `ConfigurationError`. At go-modbus v1.33.0 it fails: `Serve` returned a `ConfigurationError` for `URL`.

---

## v0.18.1

**Date:** 2026-12-12
**Previous release:** v0.18.0

No library code changes.

### Changed

- Built on go-serial v0.7.0 (was v0.5.0), which go-modbus's serial transports use (go-serial RELEASE.md, v0.6.0 and v0.7.0). Both go-serial releases are additive, and a port opened with go-serial's defaults behaves as before. go-modbus is unchanged.

---

## v0.18.0

**Date:** 2026-12-05
**Previous release:** v0.17.0

Built on go-modbus v1.33.0 (was v1.32.0). go-sunspec's code is unchanged and its tests pass with the race detector. The exported API is unchanged. go-sunspec now requires go-modbus v1.33.0, so that release's behaviour changes reach two places: the servers that `Serve` builds from the caller's `ServerConfig`, and the clients that go-sunspec's users build. This makes the release a minor: see Breaking, and go-modbus RELEASE.md v1.33.0 with its [upgrading notes](https://github.com/otfabric/go-modbus/blob/main/docs/upgrading.md).

### Breaking

- **`Serve` refuses a `TLSHandshakeTimeout` above 10 minutes.**
  - Before: `Serve` passed any `ServerConfig.TLSHandshakeTimeout` to go-modbus.
  - Now: a value above `modbus.MaxTimeout` (10 min) makes `Serve` return go-modbus's configuration error before it listens.
  - Who notices: a caller that gives a TLS handshake more than 10 minutes. `Serve` itself does not set the field.
- **Clients.** A `modbus.Client` that reads or writes through go-sunspec belongs to the application, and so does its configuration. With go-modbus v1.33.0:
  - `Config.DialTimeout` above 10 min is refused by `modbus.New`.
  - At most MaxConns+1 calls of an application's `RetryPolicy.ShouldRetry` run at once. A further failing request is not retried and fails closed with `ErrDecisionTimedOut`.
  - Who notices: applications with a dial timeout above 10 minutes, or a slow `ShouldRetry` together with many concurrent failing requests.

### Changed

- go-modbus v1.32.0 → v1.33.0 in go.mod. The README states the requirement.

### Tests

- `TestServerServeRefusesTLSHandshakeTimeoutAboveTheCap`: `Serve` with a `TLSHandshakeTimeout` above `MaxTimeout` returns a `ConfigurationError` for that field. At go-modbus v1.32.0 it fails: `Serve` started.

---

## v0.17.0

**Date:** 2026-12-05
**Previous release:** v0.16.0

Built on go-modbus v1.32.0 (was v1.31.0). go-sunspec's code is unchanged; its tests pass with the race detector. The exported API is unchanged. Because go-sunspec now requires go-modbus v1.32.0, the behaviour changes of that release reach the servers that `Serve` builds, and the clients its users build, so this is a minor: see Breaking and go-modbus RELEASE.md v1.32.0 with its [upgrading notes](https://github.com/otfabric/go-modbus/blob/main/docs/upgrading.md).

### Breaking

- **The decision hooks of the go-modbus server are bounded and fail closed.** Before: `ServerConfig.AllowClient`, `Authorizer` and `ConnectionAuthorizer`, passed to `Serve` (or to `modbus.NewServer` with a `Server` as handler), ran on the connection's goroutine without a bound of go-modbus's. Now: go-modbus waits for each call at most its timeout (`AllowClientTimeout`, `AuthorizerTimeout`, `ConnectionAuthorizerTimeout`; default 5 s, at most 1 min) and refuses the connection, or answers the request with Server Device Failure, when the hook has not answered by then, or panics or exits; the request never reaches the `Server`. Who notices: an application whose hook takes longer than 5 s; raise its timeout. `OnRead` and `OnWrite` are go-sunspec's and are unchanged.
- **`ServerConfig` values go-modbus now refuses.** Before: `Serve` accepted a `StopTimeout` above 10 min and a `ConfigureTLS` that sets `Rand`. Now: `Serve` returns go-modbus's configuration error for either. Who notices: a caller that passes such a `ServerConfig`; `Serve` itself sets neither.
- **Clients.** A `modbus.Client` that reads or writes through go-sunspec is the application's, so its configuration is the application's: with go-modbus v1.32.0 an attempt whose outcome is unknown is never retried (`WritePoint` then returns an error matching `modbus.ErrOutcomeUnknown` instead of a retried success), an `ExponentialBackoff` with `MaxAttempts` 0 retries 3 times instead of without limit, and `Config.Timeout` above 10 min is refused. Who notices: applications that set `RetryOnTimeout` or `MaxAttempts` 0, or a very long `Timeout`.

### Changed

- go-modbus v1.31.0 → v1.32.0 in go.mod; README states the requirement. The `Server` doc's "Decision points" says that go-modbus bounds its hooks.

---

## v0.16.0

**Date:** 2026-12-04
**Previous release:** v0.15.0

`ServerOptions.OnEvent` and `WriteOptions.OnEvent` are delivered asynchronously, from a bounded queue the library owns, so an observer that blocks, panics or calls `runtime.Goexit` no longer holds up or changes a request, its answer or `WritePoint`. The exported API changes are additions, but what `OnEvent` guarantees changes: see Breaking.

### Breaking

- **`OnEvent` is asynchronous and best-effort, on the server and the client.** Before, `ServerOptions.OnEvent` ran on the goroutine that served the request, before go-modbus wrote the answer, and `WriteOptions.OnEvent` on the goroutine that called `WritePoint`, before it returned. A slow `OnEvent` held up the connection's next requests. A `runtime.Goexit` in it ended the connection after the write was stored, so its client got no answer and the requests pipelined behind it were dropped; on the client it ended the caller, and `WritePoint` never returned. Now:
  - **Queue and delivery.** The request, or `WritePoint`, queues the event and goes on. One goroutine of the library's own calls `OnEvent`, one event at a time, in the order the events were queued. That goroutine exists only while events are queued.
  - **Queue length.** The queue holds `EventQueueLength` events (`DefaultEventQueueLength`, 256, when zero or negative). There is no synchronous mode.
  - **Drops.** An event that finds the queue full is dropped and counted. The next event `OnEvent` receives is then a gap event (`ServerEventsDropped`, `WriteEventsDropped`) with the number dropped of each kind, in their place. A `switch` on the kind needs a case for it.
  - **Reserve.** A quarter of a `Server`'s queue is kept for `ServerWriteApplied`, so a client that floods the `Server` with refused requests cannot crowd out the report of a stored write. A flood of stored writes can overflow it; `EventStats().DroppedWrites` counts that.
  - **Failures.** A panic in `OnEvent` is recovered and counted, as before. A `runtime.Goexit` is counted, and a new goroutine delivers the rest. An `OnEvent` that blocks holds the delivery goroutine only, which is not replaced.
  - **Shutdown.** `Serve` returns within its bound whatever `OnEvent` does. A blocked `OnEvent` is then the one goroutine left, reported by `EventStats().Delivering`.
  - **Who sees the event first.** An observer that read `Server.Model` from `OnEvent` to see the stored write still sees it, but other requests may already have run by then. A test that checked its events right after the request now waits for them.
- **Migration.** Events stay events; what an application must not lose it records where the outcome is decided:

  ```go
  // Before: a synchronous audit sink, relied on to see every stored write.
  opts := &sunspec.ServerOptions{OnEvent: func(e sunspec.ServerEvent) { audit.Record(e) }}

  // Now: OnWrite sees every write synchronously, before it is stored, and
  // can refuse it when the record cannot be written. OnEvent is monitoring.
  opts := &sunspec.ServerOptions{
      OnWrite: func(ctx context.Context, w *sunspec.ServerWrite) error {
          return audit.RecordWrite(ctx, w) // an error refuses the write
      },
      OnEvent: func(e sunspec.ServerEvent) {
          if e.Kind == sunspec.ServerEventsDropped {
              metrics.Add("sunspec_events_dropped", e.Dropped.WriteApplied+e.Dropped.WriteRefused+e.Dropped.ReadRefused)
              return
          }
          monitor.Observe(e)
      },
      EventQueueLength: 4096, // sized to the bursts the observer must absorb
  }
  // Losses can be read at any time, without OnEvent:
  st := srv.EventStats() // Delivered, Dropped, DroppedWrites, Failed, Queued, Delivering
  ```

  On the client, `WritePoint`'s result is the record of the write; `WriteOptions.OnEvent` and `WriteOptions.EventStats()` are for monitoring. A test that collected events in a slice from `OnEvent` and checked them after the call now synchronises: a channel, or a lock and a wait.

### Added

- `EventStats`, `Server.EventStats` and `WriteOptions.EventStats`. Each reports the events delivered, dropped (`Dropped`, `DroppedWrites`), the `OnEvent` calls that failed (a panic or `runtime.Goexit`), what is queued, and whether a call is running. They are read without `OnEvent`.
- `ServerOptions.EventQueueLength`, `WriteOptions.EventQueueLength`, `DefaultEventQueueLength` (256), and `devicefile.ServerOptions.EventQueueLength`, passed on.
- `ServerEventsDropped` with `ServerEvent.Dropped` (`ServerDrops`), and `WriteEventsDropped` with `WriteEvent.Dropped` (`WriteDrops`): the gap event.

### Documentation

- **API.md, Events.** The delivery contract: goroutine, order, queue length, overflow, the reserve, blocking, reentrancy, failures, ownership.
- **OBSERVABILITY.md, Delivery.** What the queue guarantees, that peers can flood it, and that `OnEvent` is not the system of record (`OnWrite` is). The same in SECURITY.md and LIMITATIONS.md. ARCHITECTURE.md: the one goroutine the `Server` starts.
- **TESTING.md.** C8 closed (SUNS-2 of the policy 1.8 review); C1, C2, C3, C4, C5, C6, C10, C11 and C12 extended to `OnEvent`; L12 now applies. Every new C8, C1 and C11 test fails on v0.15.0.

---

## v0.15.0

**Date:** 2026-12-04
**Previous release:** v0.14.0

Bounds the application code the `Server` waits for or retries: `OnWrite` and `OnRead` calls are counted across `Serve` calls and can be capped, and `Update` stops retrying. All exported changes are additions. Nothing changes on the wire unless `MaxPendingDecisions` is set.

### Added

- `ServerOptions.MaxPendingDecisions` and `Server.PendingDecisions`: the `OnWrite` and `OnRead` calls that have not returned are counted on the `Server`, across every `Serve` call and go-modbus server it runs behind, until they return (a panic and `runtime.Goexit` included). With the bound set and reached, a request that needs a decision is refused without calling it: exception 6 (`modbus.ErrServerDeviceBusy`) and the new refusal `RefusedBusy`. Zero, the default, sets no bound. Before, a decision that ignored its context and outlived its `Serve` was not counted anywhere, and each new `Serve` admitted new connections and decisions beside it. `devicefile.ServerOptions.MaxPendingDecisions` passes it on.
- `ErrContended` and `MaxUpdateAttempts` (16).

### Changed

- **`Update` gives up after `MaxUpdateAttempts`.** When the model changed while its function ran, `Update` calls the function again, now at most `MaxUpdateAttempts` times in all; then it returns an error matching `ErrContended` and nothing changes. Before, it retried without bound: a function that changes its own model through the `Server` each time made `Update` call it for ever, and clients writing a model continuously could keep an update from committing. `SetPoint` and `SetValues`, which are `Update`, return it too.

### Dependencies

- **go-modbus v1.28.0** (was v1.25.0). Every go-modbus version below v1.28.0 is affected by three published go-modbus advisories, all in a go-modbus server: [GHSA-6g9q-q7c5-h7j7](https://github.com/otfabric/go-modbus/security/advisories/GHSA-6g9q-q7c5-h7j7) (high: a `tcp+tls` server's client slots can be held by connections that never finish the TLS handshake), [GHSA-9552-vg26-g32x](https://github.com/otfabric/go-modbus/security/advisories/GHSA-9552-vg26-g32x) (medium: refusal log lines on the accept loop let a peer stop new admissions) and [GHSA-842x-6v6x-m38p](https://github.com/otfabric/go-modbus/security/advisories/GHSA-842x-6v6x-m38p) (medium: a `tcp+tls` server keeps goroutines of evicted handshakes, without bound). A `Server` serves behind a go-modbus server, so an application that runs one should upgrade. go-modbus v1.26.0 to v1.28.0 change admission and shutdown behaviour in minors (their RELEASE.md "Breaking" sections and docs/upgrading.md): with every slot taken, a source above its share is refused or replaced, `AllowClient` runs on the connection's goroutine, and `Client.Close` returns after `Config.Timeout`. go-sunspec sets none of the affected options itself; an application that configures its go-modbus server reads those notes. Nothing changes in go-sunspec's own API.

### Documentation

- The `OnWrite` contract in API.md: what happens at capacity and across `Serve` calls. `Serve`, `Update`, ERRORS.md (`ErrContended`), LIMITATIONS.md.
- TESTING.md: the callback isolation matrix (C1 to C12). C8 (`OnEvent` delivery) is open.

---

## v0.14.0

**Date:** 2026-11-30
**Previous release:** v0.13.0

Closes the two limitations v0.13.0 listed because go-modbus could not provide them (otfabric/engineering `audit/reviews/policy-1.7/go-sunspec.md`, "Deferred"): a `ServerEvent` is keyed by go-modbus's `ConnectionID` and `RequestSeq` of its request, and a decision of `OnWrite` or `OnRead` ends as go-modbus's own decision points end, on the server's stop or `CloseConnection`, not on a client that leaves. Built on go-modbus v1.25.0, which hands a request handler both. Nothing changes on the wire.

All exported changes are additions (gorelease: compatible changes only). One behaviour of `OnWrite` and `OnRead` changes; it is listed under Breaking.

### Breaking

- **A client that leaves no longer ends a decision.** An `OnWrite` that allows after its client disconnected (while it ran) now has its write stored, and reported `ServerWriteApplied`; an `OnRead` that allows then is served. Up to v0.13.0 both were refused with exception 4 and `RefusedDecisionEnded`, because the `Server` could not tell a client that left from a stop. This is how go-modbus's own `ServerConfig.Authorizer` decides, and how a request go-modbus read before the client left is served. A decision that allows after the server stopped or the connection was closed is still refused, now also when its client had left first (v0.13.0 refused that too). Called directly with a context that is not go-modbus's, nothing changes. Consumer assessment: sunspecctl's `serve` uses `OnWrite` to keep the write and returns nil at once, so it now stores, and prints, a write whose client left in that instant; sunspec-explorer and sunspec-interop do not use `OnWrite` or `OnRead`. An `OnWrite` that must not store a write nobody waits for refuses when `context.Cause(ctx)` matches `modbus.ErrConnectionEnded`.

### Added

- `ServerEvent.ConnectionID` and `ServerEvent.RequestSeq`: go-modbus's identifiers of the request, the same as in its `ServerPDUExchange`, `AuthorizationDecisionEvent.Request` and `ProtocolViolation`, so that a SunSpec-layer fact joins go-modbus's reports of the request by key instead of by address and order.
- `ServerRead.ConnectionID`, `ServerRead.RequestSeq`, `ServerWrite.ConnectionID`, `ServerWrite.RequestSeq`: the same keys in what a decision is asked about, for a decision that records itself (or calls `CloseConnection` on the connection).

### Changed

- Built on go-modbus v1.25.0 (was v1.24.0) (go-modbus RELEASE.md, v1.25.0): the request structs carry `ConnectionID` and `RequestSeq`, the handler context carries a cause (`ErrServerStopped`, `ErrConnectionClosed`, `ErrConnectionEnded`), and `modbus.DecisionEnded` reports a stop or a close. The `Server` asks `modbus.DecisionEnded` when a decision returns. Nothing else of go-modbus changes for a `Server` or a `Device`.
- The Release workflow uses `go-package-release.yml` of otfabric/.github v3.9.0 (was v3.8.0), which refuses release notes marked as a draft.
- `RefusedDecisionEnded` documents the events that now produce it: the server's stop, `CloseConnection`, or, called directly, a context cancelled while the decision ran.

### Tests

- `TestServerDecisionEndsWithItsContext`: a client that leaves (the write is stored), the server stops (`OnWrite`, `OnRead`), `CloseConnection` of the decision's connection, a client that leaves and then the server stops (refused), a decision that stops the server itself; called directly, a context cancelled while `OnWrite` runs (refused), one cancelled with go-modbus's cause for an ended connection (stored), one already done (stored).
- `TestServerFactKeys`: over a real exchange, the `ConnectionID` and `RequestSeq` of a stored write, a read refused by `OnRead` and a write refused by the `Server`'s checks, in the `ServerEvent`, `ServerRead` and `ServerWrite`, equal those of go-modbus's `ServerPDUExchange` of the same request.
- `TestServerHotPathAllocationBudget` holds with the keys: 1, 0 and 31 allocations with nothing set, as at v0.13.0 (go1.27.4).

### Documentation

- API.md (the `OnWrite` contract, reads, events), docs/api, docs/FEATURE-STATUS.md at v0.14.0, ERRORS.md, OBSERVABILITY.md, SECURITY.md; LIMITATIONS.md no longer lists the two limitations, and says that a decision whose client left is decided.

---

## v0.13.0

**Date:** 2026-11-30
**Previous release:** v0.12.3

Decision points and security-relevant facts at the SunSpec layer, as otfabric/engineering policy 1.7 asks (SEC-R02, OBS-R02): a `Server` decides reads and writes by model and point, a `Device` decides what it writes, and both report what happened as typed values. Built on go-modbus v1.24.0. The policy pin moves to 1.7.

All exported changes are additions (gorelease: compatible changes only); the client's hooks sit behind a pointer, `Device.WriteOptions`, so that `Device` stays comparable. One behaviour of `ServerOptions.OnWrite` changes; it is listed under Breaking.

### Breaking

- **An `OnWrite` that allows after the request's context was cancelled while it ran has refused.** The write does not take effect and the client is answered with exception 4 (`modbus.ErrServerDeviceFailure`), which go-modbus does not send after a stop or a close. go-modbus cancels the context when the client disconnects, when the server stops (`Shutdown`, `Stop`, the end of `Serve`'s context, an `OnWrite` that calls `Stop` itself) and when the application closes the connection (`CloseConnection`). Up to v0.12.3 such a write took effect after the operator had stopped the server. A write whose context was already done when `OnWrite` was called (the client sent it and left) is decided as before. Consumer assessment: sunspecctl's `serve` uses `OnWrite` only to keep the write and returns nil at once, so it is affected only when a client leaves in that instant, and then the write is no longer stored and no longer printed; sunspec-explorer and sunspec-interop do not use `OnWrite`. No option restores the old behaviour: it stored a write after the event that ends its decision. An `OnWrite` that wants its write stored returns before it stops the server.

### Added

- `ServerOptions.OnRead`: the model-level decision point for reads, asked after the `Server`'s own checks with a `ServerRead` (client address and role, unit ID, function code, range, and the models the range covers as `ServerModelRef`), before any register is returned; for an application that serves the common model 1, or any other, to some clients only. It refuses with the Modbus exception it returns.
- `ServerOptions.OnEvent` with `ServerEvent`, `ServerEventKind` and `ServerRefusal`: every client write the `Server` stored and every read or write it refused, with the reason (another unit, its own address checks, a read-only point among them, a decision's error, a decision that did not return, a late decision, a model that changed), the client, the request, the models and the decoded points. "Applied" means stored, not answered.
- `ServerWrite.ClientRole`: the role of the client certificate go-modbus verified on `tcp+tls`, so that `OnWrite` can decide by a verified role instead of an address.
- `Device.WriteOptions`, a `*WriteOptions`, with `Authorize`, `PointWrite` and `ErrWriteRefused`: the decision point for what a client writes, by model and point, asked by `WritePoint` with the encoded write immediately before it is sent. A refusal, a panic or an allow after the context ended sends nothing.
- `WriteOptions.OnEvent` with `WriteEvent` and `WriteEventKind`: what happened to each `WritePoint`: not sent and why, acknowledged by the device, or failed after it was handed to the client.
- `DiscoveryResult.Anomalies` with `DiscoveryAnomaly` and `DiscoveryAnomalyKind`: the discovery warnings as typed values, models without a schema and a chain cut off at `MaxModels`.
- `devicefile.ServerOptions.OnRead` and `OnEvent`, passed on to the device `File.Server` builds.

### Changed

- Built on go-modbus v1.24.0 (was v1.23.0) (go-modbus RELEASE.md, v1.24.0). A `Server` behind a go-modbus server gets its fixes: an `OnWrite` that calls `runtime.Goexit` now has its connection closed and its `MaxClients` slot freed (it held them until `Stop`), and the close is reported with `CloseCallbackExited`. Its behaviour changes apply through `Serve`: requests already read but not yet dispatched when the server stops or the connection is closed are not dispatched, and a `ServerConfig.Authorizer` that allows after a stop refuses. Its additions (`ConfigureTLS`, `Server.CloseConnection`, `MetricsExtensions`) reach `Serve` through `modbus.ServerConfig` and `modbus.Config`. A `Device` reads with FC 03 and 04 and writes with FC 16 only; none of the client changes affect it.
- `ServerOptions.OnWrite` documents its contract as a decision point: the goroutine, what the client holds meanwhile, the context and what ends a pending decision, its kind (supplemental), what it grants (one write), and that a `runtime.Goexit` refuses. The `Server` documentation says which layer decides what: go-modbus the connection and the Modbus request, the `Server` the model and the points.
- The policy pin is 1.7 (`.otfabric/policy.yaml`, otfabric-policy v1.7.0 in `docs.yml`).

### Tests

- `TestE2EServerRefuseAllSweep`: with `OnWrite` and `OnRead` refusing everything, every writable point of every registry model as served is written with FC 16 (and FC 06 where it is one register) and every model read, over loopback: each refused with the decision's exception, each decision asked once per request, each refusal reported, the device map unchanged.
- `TestE2EServerFunctionCodeSweep`: function codes 0 to 255 as raw frames; only FC 03 reaches `OnRead` and only FC 06 and 16 `OnWrite`, no normal answer, nothing changes.
- `TestE2EWritePointRefuseAllSweep`: with `WriteOptions.Authorize` refusing, no `WritePoint` of any top-level `RW` point of any registry model reaches the device.
- `TestServerDecisionDoesNotReturn` and `TestWritePointAuthorizeDoesNotReturn`: a decision that panics or calls `runtime.Goexit` refuses, the slot is freed (`MaxClients: 1`) and the next client or call is served.
- `TestServerDecisionEndsWithItsContext` and `TestWritePointAuthorizeLate`: a decision that allows after the client left, after the server stopped, after it stopped the server itself, after the call's context ended or after the client was closed refuses; one asked with a context already done stands.
- `TestServerEvents`, `TestServerEventsOfTheServerAlone`, `TestServerEventCannotChangeTheOutcome`, `TestWritePointEvents`, `TestDiscoveryAnomalies`: each fact from a real exchange with its kind and reason; a panicking or exiting observation changes no outcome.
- `TestServerDecisionInputs`, `TestServerDecisionModelsOfARead`, `TestWritePointAuthorizeInput`: what a decision is given, and that changing it changes nothing.
- `TestServerHotPathAllocationBudget`: with nothing configured a read allocates 1 (its answer), a refused read 0 and a write 31, as v0.12.3 (go1.27.4).
- `TestServerOptionsCallbacks` and `devicefile.TestServerOptions`: no callback of `sunspec.ServerOptions` is dropped by `devicefile`.

### Documentation

- SECURITY.md: the two layers that decide, the identities and how they are established, the facts; the client's write decision and what the client trusts. LIMITATIONS.md: what ends a decision and how that differs from go-modbus's `Authorizer`, the missing go-modbus keys in events, what is not reported, no read decision on the client, decoder warnings as text. OBSERVABILITY.md: the facts and the stage each names. API.md, ERRORS.md, TESTING.md, README.md, docs/FEATURE-STATUS.md and docs/api updated.

---

## v0.12.3

**Date:** 2026-11-23
**Previous release:** v0.12.2

No library code changes.

### Changed

- Built on go-modbus v1.23.0 (was v1.17.0) (go-modbus RELEASE.md, v1.18.0..v1.23.0). A `Device` reads with FC 03 and 04 and writes with FC 16 only, so none of the client changes of go-modbus v1.20.0 (FC 08, 12, 20, 43, `ProbeFunction`) applies to it. A `Server` behind a go-modbus server (`Serve`, `modbus.NewServer`) gets the server changes of go-modbus v1.20.0 and v1.21.0: a request PDU whose length disagrees with its function code is answered with exception 3 and the connection then closed (it was closed without an answer); a request whose function code has the exception bit set (`0x80`..`0xFF`) is not answered and the connection is kept (it was answered with exception 1); on `tcp+tls`, a Modbus Role extension with bytes after its UTF8String is invalid and the client is served with no role. The new go-modbus server settings (`AllowClient`, `MaxClientsPerHost`, `FirstRequestTimeout`, `FrameTimeout`, `Authorizer`) and metrics interfaces are opt-in and reach `Serve` through its `modbus.ServerConfig`; without them nothing else changes. go-modbus v1.23.0 changes nothing for go-sunspec: its RTU fix concerns FC 43/14 and FC 08 responses, which a `Device` does not request, and its new server settings (`ConnectionAuthorizer`, `AuthorizationDecisionMetrics`) are opt-in (go-modbus RELEASE.md, v1.23.0).

---

## v0.12.2

**Date:** 2026-11-16
**Previous release:** v0.12.1

No library code changes.

### Changed

- Built on go-modbus v1.17.0 (was v1.16.2) (go-modbus RELEASE.md, v1.17.0).

---

## v0.12.1

**Date:** 2026-11-16
**Previous release:** v0.12.0

No library code changes.

### Changed

- Built on go-modbus v1.16.2 (was v1.16.1) and go-serial v0.5.0 (was v0.4.1) (go-modbus RELEASE.md, v1.16.2; go-serial RELEASE.md, v0.5.0).

---

## v0.12.0

**Date:** 2026-11-15
**Previous release:** v0.11.1

Stricter device-file parsing, partial results from `ReadModels`, tighter checks in `WritePoint`, the encoder and the `Server`, and exact capture of models whose values do not read back the same.

No exported identifier is added, removed or changed. Five behaviours change; they are listed under Breaking with what a caller does to keep the old one.

### Breaking

- **`devicefile.Parse` refuses a member given twice, a member name in another case and a nested group named twice.** `{"id": 1, "id": 2}`, `"ID"` for `"id"` and two `"module"` keys in one `"groups"` object were accepted before (encoding/json kept the last member and matched names regardless of case); they are now a `*SyntaxError` matching `ErrSyntax`, with line and column. Files written by this package are unaffected. A hand-written file must use the exact member names, each once, and list all instances of a nested group under one key.
- **`Device.ReadModels` returns the registers already read for a long model the batch stopped in the middle of.** When a timeout, a transport error or the context ends the batch after some requests of an instance longer than one request, `ModelResult.Model` holds the registers read so far and `Err` wraps both `ErrPartialRead` and `batch.ErrNotAttempted`, as `ReadModel` returns them. Before, `Model` was nil. A caller that took a nil `Model` to mean "not attempted" checks `errors.Is(r.Err, batch.ErrNotAttempted)` instead; `errors.Is` with the cause still holds.
- **`Device.WritePoint` refuses the count point of a group nested at any depth** with `ErrPointNotWritable`, as the encoder treats it. Before, only the count points of the top-level group's own groups were refused. A count point defines the model's layout; to change one anyway, write its register with the `*modbus.Client` directly.
- **A finite float value that scaling would carry beyond the float range is refused** with an `*EncodeError` matching `ErrValueOutOfRange` (`EncodeModel`, `Server.SetPoint`, `WritePoint`, device files). Before, it was stored as ±Inf. To store an infinity, give `math.Inf` as the value: an infinite value is still taken as given.
- **A point-value list or object of more than 65535 entries is refused** by `devicefile.Parse` (`ErrSyntax`) and by `Group.Values`. No point has more than 65535 registers, so such a list cannot describe a valid point. Before, it was decoded in full and left to the encoder. The JSON Schema has `maxItems: 65535` on the list forms of a point value.

### Fixed

- `EncodeModel` and `WritePoint` return a `*EncodeError` instead of panicking for a caller's schema whose count point, given as raw registers, has fewer registers than its type needs.
- The `Server` refuses a client write that covers a register belonging to no point, also when a caller's schema has overlapping points. Before, the sizes of the points were summed, so overlapping points could make a write that reached a register of no point look complete.
- `ReadModels` refuses a model whose header is the last two registers of the address space before any I/O, as `ReadModel` does.
- `devicefile`: `Parse` decodes point values without a JSON decoder per `"points"` object and refuses lists of more than 65535 entries before decoding them, so the documented memory bound holds for list values and for empty `"points"` objects ([LIMITATIONS.md](LIMITATIONS.md#memory)).
- `devicefile`: `Capture` and `FromDecoded` describe a model by its registers when a string point is not valid UTF-8, which JSON cannot hold, so the served file reads the same as the device. A model is described by its values only when every implemented point decodes back exactly.
- `devicefile`: a model read without data registers is written as `"registers": []`, which `File.Server` refuses with `ErrModelLayout`, instead of being left out and served at its schema's length.

### Changed

- `WritePoint` writes an enum symbol name and a list of bitfield symbol names whatever value the point's scale factor reads: they are never scaled. Before v0.12.0 they were refused with `ErrPointNotWritable` while the scale factor was not usable.
- The registry generator (`internal/gen`) rejects negative point sizes and sizes or group lengths above 65535 registers, and writes control and Unicode format characters in generated string literals as escapes. The generated registry is unchanged.

### Docs

- The `ErrPartialRead` descriptions match the behaviour: it is returned when any request of a read that needs several fails, the first included, and for a long model a `ReadModels` batch stopped in the middle of (API.md, ERRORS.md).
- API.md, ERRORS.md, LIMITATIONS.md and TESTING.md describe the new `Parse` checks, the point-value list limit, the device-file memory figures per shape, and that a file captured without `raw` decodes the same as the device but is not identical register for register.

### Tests

- The decode allocation budget is also checked with register patterns chosen per point type (`TestDecodeModelAllocationBudgetByType`).
- The device-file allocation budget covers group instances with and without an empty `"points"`, models with an empty `"points"`, and lists of 65535 numbers, strings and objects; `TestPointValueListLimit` checks the list limit at any depth.
- `FuzzPointsUnmarshal` (package `devicefile`) checks `Points.UnmarshalJSON` against `encoding/json` with `UseNumber`.

### CI

- `check-models.sh` prints upstream model ids and labels as quoted JSON strings, and the models-check workflow fences the report and the diff with more backticks than any run in them.
- `check-models.sh` resolves the upstream branch to one commit and fetches the file list and every model from that commit, as `sync-models.sh` does.

---

## v0.11.1

**Date:** 2026-11-15
**Previous release:** v0.11.0

No library code changes.

### Changed

- Built on go-modbus v1.16.1 (was v1.16.0), which moves to go-serial v0.4.1 for its serial transports (go-modbus RELEASE.md, v1.16.1; go-serial RELEASE.md, v0.4.1).

---

## v0.11.0

**Date:** 2026-11-14
**Previous release:** v0.10.5

No exported identifier is added, removed or changed. Four behaviours change; they are listed under Breaking with what a caller does to keep the old one. Built on go-modbus v1.16.0 (was v1.15.3).

### Breaking

- **`ServerOptions.OnWrite` runs without the `Server`'s lock held.** It may now block and call every method of the `Server`; requests of other connections are served meanwhile. Before, it ran with the `Server` locked, one call at a time, and must not call its methods. What a caller has to allow for:
  - A write takes effect when `OnWrite` returns nil and the model has not changed since the write was checked. When another client write or an update (`SetPoint`, `SetValues`, `Update`, `SetRegisters`) changed that model while `OnWrite` ran, the write is refused with `modbus.ErrServerDeviceFailure` (exception 4) and nothing changes; the client may send it again. `OnWrite` has then seen a write that did not take effect. An `OnWrite` that only validates needs no change. One that acts on what it sees should not treat its own nil as "stored".
  - Writes on different connections call `OnWrite` at the same time. An `OnWrite` that relied on the calls taking turns takes a lock of its own.
  - A `Server` without `OnWrite` behaves as before.
- **The function given to `Server.Update` (and so `SetPoint` and `SetValues`) runs without the `Server`'s lock held and can be called more than once.** It works on a copy of the values; when the model changed while it ran, `Update` calls it again with a copy of the new values and stores only the last result, so no update and no client write is lost. It may call the `Server`'s methods to read. Before, it ran once, with the `Server` locked. A function that only changes the `*Values` it is given, which is what the documentation asked for, needs no change. One that counts its calls or does something that must happen once moves that out of the function.
- **`Device.WritePoint` refuses an engineering value for a point whose scale factor the device does not report as a usable value.** When the schema names a scale factor point and the read before the write finds it not implemented, or outside -10..10, `WritePoint` fails with `ErrPointNotWritable`, saying why, and sends nothing. Before, the value was stored unscaled and `WritePoint` returned nil: 75 for a `WMaxLimPct` of 75 %, where a scale factor of -1 means 750. To write the registers as before, give them as `[]uint16`: `WritePoint(ctx, inst, "WMaxLimPct", []uint16{75})`. Points with a literal scale factor, points whose scale factor is usable, and a nil value (which sets the point to its not-implemented value and is not scaled) are written as before. pysunspec2 does not write a computed value either when the scale factor has no value ([SPECIFICATIONS.md](SPECIFICATIONS.md#scale-factors)).
- **`devicefile.File.ServerModels` checks the group structure of a model against its schema.** A nested group the schema does not have at that place, and more than 65535 group instances in one model (no model holds them: it has at most 65535 data registers), are now errors of `ServerModels`: a `*ModelError` whose cause is the `*sunspec.EncodeError`. Before, `ServerModels` returned such models and the encoder refused them in `File.Server` or `NewServer`, after every instance had been converted. For `File.Server` the same files are refused as before: `errors.Is(err, sunspec.ErrEncode)` and `errors.As` with `*sunspec.EncodeError` still hold, `errors.Is(err, devicefile.ErrInvalid)` and `*devicefile.ModelError` now hold too, and the message starts with `models[<i>] (model <id>):`. A caller that passed the result of `ServerModels` to its own `NewServer` call gets the error one call earlier. `Group.Values` is unchanged.

### Added

- `make models-verify`: checks `models/` against `models/SHA256SUMS`; a file that was changed, is missing or is not listed fails. CI runs it in the `generate` job.
- `.github/workflows/nightly.yml`: every night each fuzz target runs for 5 minutes (a failing input is uploaded), and the tests run as 386 binaries, where an `int` has 32 bits.
- [SPECIFICATIONS.md](SPECIFICATIONS.md): which source each rule of the decoder, the encoder and `WritePoint` follows (the model definitions' schema, pysunspec2, the interop suite), and the test that pins it. It says where no source was identified: the edition and the clauses of the SunSpec specification are not recorded yet.
- [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) and `models/LICENSE`: the SunSpec model definitions are under the Apache License 2.0, and the licence text is now next to them.
- The release workflow builds and tests sunspecctl against the release candidate before it tags (`consumers`). sunspec-explorer is not listed: its build needs the headers of a desktop toolkit, which that job does not have.

### Changed

- `models/` records where it comes from: the upstream commit (`90b4a331dcca1d6eac69c1bead952fddcc5852e0` of sunspec/models, 2026-08-20), the date of retrieval and the SHA-256 of every file ([models/README.md](models/README.md), `models/SHA256SUMS`). No model file changed: the commit was found by comparing the git blob hash of each of the 113 JSON files with the history of sunspec/models, and all of them match that commit. `sync-models.sh` now takes every file from one commit, checks each against the hash upstream lists for it before replacing anything, and writes the checksums and the commit.
- `Server.Serve` documents what it returns when a request is still being served five seconds after its context ended: an error matching `context.DeadlineExceeded`. The behaviour is not new.
- The callback contract of `OnWrite` and `Update` is documented in full: which goroutine, blocking, which `Server` methods may be called, what happens when one does not return normally (API.md, "The OnWrite contract" and "Updates").
- `SunSpecDefaultBaseAddresses` documents that it is go-modbus's slice, not a copy: changing an element changes the default of every detection in the process.
- Built on go-modbus v1.16.0 (was v1.15.3). For a `Server` served by `Serve`: application code the Modbus server calls that does not return normally, the logger and the metrics hooks included, is logged with its stack and handled as an error of that request, and `Stop` or `Shutdown` called from a handler returns. For a `Device`: a callback of the client (metrics, retry policy, dialer) that does not return normally is recovered and the client method returns an error, where the value reached the caller before (go-modbus RELEASE.md, v1.16.0, Breaking).
- docs/FEATURE-STATUS.md names v0.11.0 and go-modbus v1.16.0 and lists vendor models as served from `ServerModel.Registers`; the `ReadFunctionCodes` documentation and the README no longer say that every `Device` method only reads, or that `WritePoint` works through a read-only client.

### Fixed

- What `OnWrite` changes in the `ServerWrite` it is given is not stored. `ServerWrite.Model` shared its registers with what the `Server` was about to store, so a change made there, also to a read-only point, became the device's content. `Registers`, `Points` and `Model` are now copies that belong to `OnWrite`.
- `File.ServerModels` and `File.Server` take memory in proportion to what a model can hold, not to what a file lists. A file of the maximum size holding only group instances was converted in full, and copied again, before the encoder refused the model: about 75 bytes per byte of file for `Parse` and `File.Server` together (1.25 GB for 16 MiB), now about 29 (0.49 GB), nearly all of it `Parse` ([LIMITATIONS.md](LIMITATIONS.md#memory)). The text that names a group instance in an error is built only for an error.
- A schema built by the caller whose group length, point offset or point size is so large that their sum does not fit an `int` is reported like any other schema that does not fit the registers: a warning from `DecodeModel`, a `*EncodeError` from `EncodeModel`. The schemas of the registry were never affected.
- A 32-bit count point above the number of registers a model can hold decodes the instances the registers hold on every platform. Where an `int` has 32 bits, a count of 2147483648 or more decoded no instance. The warning for such a count now gives it as 65537.

### Tests

- `server_callback_test.go`: the lifecycle rows that apply, with channels and no sleeps. A callback that calls the `Server` (`TestL09…`), a callback that blocks while other clients read and write (`TestL11…`), an `OnWrite` that ends `Serve` (`TestL10OnWriteEndsServe`), `Serve` cut short (`TestL15ServeShutdownCutShort`), an `OnWrite` that does not return normally, the ownership of `ServerWrite`, and `Update` running again after a change. TESTING.md has the matrix L1 to L16 with the reason for every row that does not apply.
- `TestWritePointScaleFactor`: scale factors -11, -10, -1, 0, 10, 11, ±32767 and not implemented; a refused value sends no write, counted at the device.
- Allocation budgets: `TestDecodeModelAllocationBudget` (every registry model; the heaviest at 65535 data registers), `TestDecodeCountAllocationBudget`, `TestFileAllocationBudget` (a file of `MaxFileSize`). Boundaries: `TestServerModelsInstanceLimit`, `TestServerModelsGroupsFollowTheSchema`, `TestSchemaPointBounds`, `TestSchemaGroupLengthBounds`, `TestCountValueBounds`, `TestDecodeCountBeyondAnInt32`.
- The leak check compares goroutines one by one, by ID and stack, with those that existed before the test, instead of counting them. `TestChaosWritePoint` no longer sleeps before its last write: the chaos proxy closes its connections and waits until the server has closed its end of each (`settle`).

---

## v0.10.5

**Date:** 2026-11-14
**Previous release:** v0.10.4

No API change.

### Changed

- Built on go-modbus v1.15.3 (was v1.15.2): after a failed `Accept` the server waits before it tries again, a metrics hook that does not return normally is contained, an RTU request longer than a frame is refused before it is sent, and a request whose context ends while the deadline is set is not sent (go-modbus RELEASE.md, v1.15.3). The previous release named go-modbus v1.15.2 for these changes; v1.15.2 was tagged without them (it holds go-serial v0.4.0 only), so they arrive with this release.

---

## v0.10.4

**Date:** 2026-11-14
**Previous release:** v0.10.3

No API change.

### Changed

- Built on go-modbus v1.15.2 (was v1.15.1): after a failed `Accept` the server waits before it tries again, a metrics hook that does not return normally is contained, an RTU request longer than a frame is refused before it is sent, and a request whose context ends while the deadline is set is not sent (go-modbus RELEASE.md, v1.15.2).

---

## v0.10.3

**Date:** 2026-11-14
**Previous release:** v0.10.2

No API change.

### Changed

- Built on go-modbus v1.15.1 (was v1.15.0). The go-modbus library code is the same in both releases.
- CI: otfabric/engineering policy 1.6 and the shared workflows v3.8.0. Releases now run the API compatibility gate before tagging.

---

## v0.10.2

**Date:** 2026-11-13
**Previous release:** v0.10.1

### Changed

- Built on go-modbus v1.15.0 (was v1.14.5): serial-framed carriers (`rtuovertcp`, `asciiovertcp`, `rtuoverudp`) close and redial their socket after a failed or mismatched exchange, `rtu` and `ascii` clients resynchronise the line, and the `tcp+tls` server, at `MaxClients`, replaces the oldest connection still in its TLS handshake instead of refusing the new one, with a default handshake timeout of 10 s (was 30 s). No API change in go-sunspec.

---

## v0.10.1

**Date:** 2026-11-13
**Previous release:** v0.10.0

### Changed

- Built on go-modbus v1.14.5 (was v1.11.1) and go-serial v0.3.0. go-modbus adds `Config.Dialer`, runs a re-dial under the request's context and wraps dial and TLS handshake errors with `modbus: dial <network> <addr>:` (`errors.Is` and `errors.As` still reach the cause); go-serial rejects out-of-range serial parameters instead of truncating them. No API change in go-sunspec.

---

## v0.10.0

**Date:** 2026-11-06
**Previous release:** v0.9.0

### Added

- `Device.WritePoint`: writes one top-level point of a model instance and returns it as the device reports it afterwards. It reads the model first (header check, the device's current scale factor), encodes the value as `EncodeModel` does (engineering value, symbol names, string, or `[]uint16`) and writes only the point's registers with FC 16. It is the one method of the client side that writes; everything else still sends FC 03 and 04 only, and a client built with `AllowedFunctionCodes: ReadFunctionCodes()` refuses it.
- `ErrPointNotWritable`: `WritePoint` refuses, before sending anything, a point whose schema access is not `RW`, a count point, a model without a schema or with more registers on the device than the schema describes, and a `Device` on input registers.

### Tests

- `write_test.go` (end-to-end against `Server` over TCP: every value form, every refusal, a device exception, a read-only client, input registers, a failing read back), `TestChaosWritePoint` (faults on the wire: no stray register changes, no value nobody asked for, recovery) and the fuzz target `FuzzWritePoint`.
- Interop: `TestGoWritesPeerDevice` writes pysunspec2's device and reads the values back with pysunspec2's client. The interop package runs, by hand, against the published go-sunspec image (`SUNSPEC_INTEROP_OTFABRIC_IMAGE`, the Self-interop workflow).

---

## v0.9.0

**Date:** 2026-11-05
**Previous release:** v0.8.5

### Changed

- Go 1.26 or later is required (was 1.23); CI runs Go 1.26 and 1.27. `go fix` modernised the code; no API changes.
- Built on go-modbus v1.11.1: the server closes a connection whose response cannot be written in time; RTU and ASCII links drain a late answer instead of returning it for the next request; RTU variable-length reads honour the deadline; UDP drops bytes left over from a previous datagram.
- A scale factor outside -10..10 (the `sunssf` range of the SunSpec information model) is no longer applied: the point is returned unscaled with nil `ScaledValue` and `SFRawValue`, and the model gets a warning. Before, such a scale factor from a device turned values into +Inf or 0, or NaN for a raw 0 while still marked implemented.
- `EncodeModel`, `NewServer`, the `Server` update methods and device files refuse a numeric `sunssf` value outside -10..10 with `ErrValueOutOfRange`. A scale factor given as raw registers is stored as given and not applied, so the point is stored unscaled (before, it was stored as round(value / 10^sf), e.g. 0).
- `devicefile.Load` refuses a path that is not a regular file (directory, device such as `/dev/zero`, named pipe, socket) with `devicefile.ErrNotRegular`, and a file longer than `devicefile.MaxFileSize` (16 MiB) with `devicefile.ErrTooLarge`. A symbolic link to a regular file is still followed. Before, any path was read whole.
- `devicefile.File.WriteFile` writes a 0600 temporary file next to the destination, syncs it and renames it into place, so a failed write keeps the existing file. It refuses a destination that is a symbolic link (also a dangling one) or another non-regular file with `devicefile.ErrNotRegular`. Before, it followed links, truncated before writing and created files with mode 0644.

### Added

- `devicefile.MaxFileSize`, `devicefile.ErrTooLarge`, `devicefile.ErrNotRegular`.

### Fixed

- A literal scale factor in a schema outside -10..10, or outside int16, was truncated ("70000" became 4464); it is now not applied.
- An enum symbol whose schema value exceeds 32 bits no longer matches the truncated raw value.

### Tests

- Hostile-device tests (markers, model chains, lengths, scale factors over the wire, slow and dropping devices, with leak checks), hostile server requests, and the fuzz targets `FuzzDiscover` and `FuzzServerRequest`. A static scan finds no unchecked integer conversion or unsafe file access.

---

## v0.8.5

**Date:** 2026-11-03
**Previous release:** v0.8.4

### Changed

- Same code as v0.8.4: the release workflow was dispatched twice for the same commit.

---

## v0.8.4

**Date:** 2026-11-03
**Previous release:** v0.8.3

### Changed

- Dependency update, no other change. Moves to go-modbus v1.10.6, whose codec count checks compare the full length of a slice.

---

## v0.8.3

**Date:** 2026-11-01
**Previous release:** v0.8.2

### Changed

- Dependency update, no other change. Moves to go-modbus v1.10.5, which has the fix for a response that arrives during `Client.Close`.

---

## v0.8.2

**Date:** 2026-10-31
**Previous release:** v0.8.1

### Changed

- Tests, CI and documents only. New interop suite against pysunspec2 1.3.7 (otfabric/sunspec-interop v0.1.0): go-sunspec reads a pysunspec2 device, and pysunspec2 reads and writes `Server`. The two agree on every point of the fixtures and on the encoded registers. `make interop` now runs this suite.
- The exception to TEST-009 is removed.

---

## v0.8.1

**Date:** 2026-10-31
**Previous release:** v0.8.0

### Changed

- Policy 1.2: build output in `bin/` and `release/`, a per-package coverage floor, and more tests and CI. No change in behaviour.
- Built on go-modbus v1.10.3, go-serial v0.2.1.

---

## v0.8.0

**Date:** 2026-10-30
**Previous release:** v0.7.1

### Dependencies

- `go-modbus` v1.9.0 → v1.10.0.

---

## v0.7.1

**Date:** 2026-10-30
**Previous release:** v0.7.0

## Summary

Dependency update: go-modbus v1.9.0. A read from a device that never answers
now ends at the client's `Config.Timeout` even when the context has a later
deadline. No API changes.

## Changes

### Dependencies

- **go-modbus v1.8.0 → v1.9.0.** A request ends at `Config.Timeout` or its
  context's deadline, whichever comes first; a context deadline used to
  replace the timeout.
  - `ReadModels`, `ReadAll`, `ReadModel`, `ReadPoint`, `Detect` and
    `Discover` no longer let one device that never answers hold a request
    for the caller's whole deadline.
  - A caller that relied on a long context deadline to let a slow device
    answer after `Timeout` must raise `Timeout` instead.

### Tests

- `TestReadModelsTimeoutStopsBatch` runs under a context with a deadline;
  the client timeout ends the request that gets no answer.

---

## v0.7.0

**Date:** 2026-10-30
**Previous release:** v0.6.1

## Summary

`Device.ReadModels` reads several models with fewer requests: adjacent models
share a read request, and each model gets its own result. `Device.ModelsByID`
finds every instance of a model. Requires go-modbus v1.8.0. `ReadAll` and the
other read methods are unchanged.

## Changes

### Added

- **`Device.ReadModels(ctx, insts) ([]ModelResult, error)`**:
  - **Requests:** plans the instances with the go-modbus `batch` package.
    Adjacent models share a request of up to 125 registers, and no register
    outside them is read.
  - **Header check:** every request carries the headers of its models,
    checked as `ReadModel` checks them (`ErrModelChanged`).
  - **Splitting:** a model of up to 125 registers including its header
    (`Length` ≤ 123) is never split, so its values and scale factors come
    from one response. A longer model gets requests of its own and keeps
    `ErrPartialRead`.
  - **Results:** one `ModelResult` (`Instance`, `Model`, `Err`) per instance,
    in input order, each as `ReadModel` returns it. The error is nil only when
    every instance succeeded; otherwise it wraps the first failure.
  - **Exceptions:** when a Modbus exception fails a request shared by several
    models, as from a device that refuses reads across model boundaries, each
    of them is read again on its own.
  - **Stopping:** a timeout, transport error or ended context stops the batch.
    Instances not read have a nil `Model` and an `Err` wrapping
    `batch.ErrNotAttempted` and the cause.
  - **Opt in** for the whole chain: `d.ReadModels(ctx, d.Discovery.Models)`.
- **`Device.ModelsByID(id) []ModelInstance`**: every instance of a model ID,
  in chain order (for example one model 160 per MPPT tracker set), as copies
  that do not change `Device.Discovery`.

### Performance

On an inverter chain (models 1, 103, 120–123):

| Delay per request | `ReadAll` | `ReadModels` |
|---|---|---|
| 0 | 6 requests, 238 µs | 3 requests, 132 µs |
| 5 ms | 35 ms | 17.7 ms |
| 20 ms | 128 ms | 64 ms |

### Dependencies

- **go-modbus v1.7.2 → v1.8.0**, which adds the `batch` package.

### Tests and tooling

- `make bench`: end-to-end benchmarks of `ReadAll`, `ReadModels`, `ReadModel`
  and `ReadPoint` at 0, 5 and 20 ms per request, reporting requests and PDU
  bytes, and CPU benchmarks of `DecodeModel`.

---

## v0.6.1

**Date:** 2026-10-29
**Previous release:** v0.6.0

## Summary

Dependency update: go-modbus v1.7.2 with go-serial v0.1.8. No API changes.

## Changes

### Dependencies

- **go-modbus v1.5.0 → v1.7.2.** Picks up the go-modbus robustness and
  protocol fixes of v1.5.1–v1.7.2; see go-modbus's release notes.
- **go-serial v0.1.6 → v0.1.8**, which fixes two POSIX serial I/O bugs:
  - `Write` no longer loses data when the tty output buffer is full. It
    used to return a short count with a nil error (or `n == -1` with
    `EAGAIN`); it now blocks until every byte is written.
  - `Read` works when the port's file descriptor is 1024 or higher. It
    used to return a spurious `io.EOF` at once.

### Documentation

- API.md names the go-modbus `RetryPolicy` field in the observability
  example; security contact is security@otfabric.io.

---

## v0.6.0

**Date:** 2026-10-14
**Previous release:** v0.5.1

## Summary

The device file, the JSON description of a SunSpec device that `sunspecctl serve` runs and `sunspecctl capture` writes, is now part of the library: the new package `devicefile` parses, validates, serves, captures and writes it, and publishes a JSON Schema of the format. The module moves to go-modbus v1.5.0, whose clients can be restricted to a list of function codes; `ReadFunctionCodes` gives the list for a client that can read a SunSpec device and cannot write to it. Reading, decoding, encoding and serving are unchanged.

## Changes

### Added

- **Package `devicefile`** (`github.com/otfabric/go-sunspec/devicefile`) — the device file format, moved from sunspecctl; sunspecctl v0.2.0 and sunspec-explorer v0.0.3 use it. `Parse` and `Load` read a file, keeping the order of its points; unknown members, a point given twice and data after the document are errors, with line and column for malformed JSON. `File.Server` builds the `Server` the file describes (`ServerOptions` replaces the unit ID and base address and takes an `OnWrite` hook), `File.ServerModels` gives the models for your own `NewServer` call, `Group.Values` the values of one group instance. `Capture` reads every model of a `Device` and `FromDecoded` describes one decoded model: by point values when the model decoded cleanly and reads back the same, by registers otherwise or on request. `Template` is a model with every point `null`. `File.Marshal`, `Write` and `WriteFile` write the indented form. The files written, the files accepted and the error messages are those of sunspecctl v0.1.x.
- **JSON Schema of the device file** — `devicefile/devicefile.schema.json` (draft 2020-12, `$id` `https://otfabric.io/schemas/sunspec/devicefile-1.schema.json`), embedded and returned by `devicefile.Schema()`. It describes the form of a file; the tests validate captured files, the template of every registry model and the documented examples against it.
- **`ReadFunctionCodes()`** — returns the two Modbus function codes the client side of this package sends, Read Holding Registers (0x03) and Read Input Registers (0x04), as a new slice for `modbus.Config.AllowedFunctionCodes`. A client created with it refuses every other function code before anything is sent; `Detect`, `Discover`, `Open` and all `Device` methods work through it unchanged, which `TestReadOnlyClient` verifies for holding and input registers.
- **Errors** — `devicefile.ErrSyntax` with the typed `*devicefile.SyntaxError` (line, column) and `devicefile.ErrInvalid` with `*devicefile.ModelError` (model position and ID). Their messages are the ones sunspecctl printed.

### Changed

- **go-modbus** — requires `github.com/otfabric/go-modbus` v1.5.0 (v0.5.1 required v1.4.2). It adds `modbus.Config.AllowedFunctionCodes`: a client refuses function codes outside the list with an error wrapping `modbus.ErrFunctionCodeNotAllowed` before a connection is dialled or a byte is sent. Without the option a client behaves as before.
- **Test dependency** — the tests of `devicefile` use `github.com/santhosh-tekuri/jsonschema/v6` to validate files against the schema. No package of the library imports it: programs that use go-sunspec do not build it, and the library itself still depends on go-modbus alone.
- **Documentation** — README, API.md, ERRORS.md and SECURITY.md describe device files and the read-only client.

### Unchanged

- No changes to reading, decoding, encoding, serving, the model definitions or existing signatures. `Discover` and `Device` take any `*modbus.Client`, restricted or not.

---

## v0.5.1

**Date:** 2026-10-13
**Previous release:** v0.5.0

## Summary

A served device can stay silent: `ServerOptions.SilentToOtherUnits` makes a `Server` ignore requests for another unit ID instead of answering with an exception, and a broadcast (unit ID 0) is no longer answered at all. The module moves to go-modbus v1.4.2, which makes one discovery error uniform (see Changed). Reading is otherwise unchanged.

## Changes

### Added

- **`ServerOptions.SilentToOtherUnits`** — when set, a `Server` does not answer requests addressed to another unit ID: the client runs into its timeout and the connection stays open, as with a device on a serial line. The default is unchanged: such a request is answered with exception 0x0B (gateway target device failed to respond), which tells a client at once that the unit is not there.

### Changed

- **Broadcast requests are not answered** — a request for unit ID 0, the Modbus broadcast address, gets no response from a `Server` and is not carried out. v0.5.0 answered it with exception 0x0B like any other foreign unit ID.
- **go-modbus** — requires `github.com/otfabric/go-modbus` v1.4.2 (v0.5.0 required v1.4.0, though its documents still said v1.3.0). `ServerOptions.SilentToOtherUnits` and the broadcast handling use `modbus.ErrNoResponse`, added in v1.4.0.
- **`ErrModelChainInvalid` for every model that does not fit** — a device whose model runs beyond address 65535, or ends on register 65534 so that no header can follow it, now fails `Discover` with `ErrModelChainInvalid`. With go-modbus v1.4.0 these two cases surfaced as `modbus.ErrProtocolError` and as a parameter error of the failing read; only a model ending exactly on register 65535 gave `ErrModelChainInvalid`. Discovery failed in all three cases and still does (fixed in go-modbus v1.4.1).
- **Documentation** — README, API.md and ERRORS.md describe the answers to foreign unit IDs and broadcasts.

### Unchanged

- No changes to reading, decoding, encoding, the model definitions or existing signatures. A `Server` created without the new option behaves as in v0.5.0, except for broadcasts.

---

## v0.5.0

**Date:** 2026-10-13
**Previous release:** v0.4.2

## Summary

go-sunspec can now **serve** SunSpec devices, not only read them: build a device from models and point values and serve it over Modbus, as a simulator or as the SunSpec interface of your own equipment. The `sunspecctl` command-line tool moves to its own repository, [otfabric/sunspecctl](https://github.com/otfabric/sunspecctl); go-sunspec is now the library only. The existing API is unchanged in its signatures; reading a model now also verifies that the device still has it (see Changed). The test suite gained end-to-end, chaos and parallel stress layers, which found the defects listed under Fixed.

## Changes

### Added

- **`EncodeModel(meta, values)`** — the inverse of `DecodeModel`: builds a model's registers from the registry schema and values given by point name, without I/O. Covers every point type the decoder handles, enum and bitfield values by symbol name, raw registers for any point, and nested and repeating groups with their count points. Points that are not set are encoded as the type's "not implemented" value.
- **`Values`** — the values of a group instance (`Points`, `Groups`), with `Set`, `Add` and `Clone`. Points with a scale factor take the engineering value: it is divided by 10^sf and rounded to the nearest integer, halves away from zero. A value that does not fit its type after scaling is an error, never wrapped or clamped.
- **`DecodedModel.Values()`** — turns a decoded model back into `Values`, so that a device that was read can be rebuilt.
- **`Server`** (`NewServer`, `ServerOptions`, `ServerModel`) — a SunSpec device in memory: marker, model headers, data and end marker at a base address, for one unit ID, in holding or input registers. It is a go-modbus `RequestHandler` to pass to your own `modbus.NewServer`; `Server.Serve(ctx, conf)` runs one for the duration of a context. Reads may span models; unmapped addresses answer exception 2. Vendor and unknown models are served from raw registers.
- **Live updates** — `Server.SetPoint`, `SetValues`, `Update` and `SetRegisters` change values while the device is being read, atomically per model; `Server.Model` returns a decoded snapshot.
- **Client writes** — a `Server` accepts writes (FC 6, FC 16) to points whose schema access is `RW` and refuses everything else with exception 2. `ServerOptions.OnWrite` receives each write decoded (`ServerWrite`) before it takes effect and can refuse it.
- **Errors** — `ErrEncode` with the typed `*EncodeError` (model, group path, point, type), `ErrValueOutOfRange`, `ErrModelLayout`, `ErrModelChanged`.
- **End-to-end tests** (`e2e_test.go`) — the library's `Server` behind a real go-modbus TCP server, read through `Detect`, `Discover`, `ReadAll`, `ReadModel`, `ReadModelByID` and `ReadPoint`: every registry model with generated values, every `DiscoverOptions` field, scale-factor and nested-group cases, vendor models, request splitting, live updates, client writes and every documented error. The file starts with a feature-to-test matrix.
- **Round-trip tests** — `EncodeModel` → `DecodeModel` for every model of the registry with generated values for every point type, including repeating groups.
- **Chaos tests** (`chaos_test.go`, `chaos_proxy_test.go`) — a fault-injecting TCP proxy between client and served device (dropped, reset, truncated, stalled, split, duplicated, delayed and corrupted frames) and misbehaving devices (exceptions, a vanishing marker, a changing or endless chain, lying lengths, garbage registers). Asserted: no panic, no hang, no goroutine leak, and never a wrong value returned as valid.
- **Parallel stress tests** (`stress_test.go`) — concurrent discovery and reads through one client, a pooled client and many clients while values are updated and clients write, and across server stop/start cycles; a read must never be torn or go back in time.
- **`make soak`** — runs the chaos and stress tests for `SOAKTIME` each (default 2m); `SUNSPEC_CHAOS_SEED` replays a logged seed.

### Changed

- **`Device.ReadModel`, `ReadModelByID`, `ReadPoint`, `ReadAll` verify the model header** — a model's ID and length registers are now read together with its data and compared with the discovery result. A device whose model chain changed after `Discover` (firmware update, reconfiguration, another device behind the same address) is reported with the new `ErrModelChanged` instead of having its registers decoded with a stale layout. On the wire a model read now starts two registers earlier: a model of 124 or 125 data registers takes two requests instead of one, the chunks of longer models shift by two registers, and the position in an `ErrPartialRead` message is relative to the header address. A `Device` built by hand with `NewDevice` must describe models whose headers are on the device.
- **Discovery warns about an unterminated chain** — a chain cut at `DiscoverOptions.MaxModels` (256 by default) without reaching the end marker adds "model chain not terminated" to `Device.Discovery.Warnings`. It was cut silently before.
- **Package documentation** — `doc.go`, README, API.md, ERRORS.md and SECURITY.md describe serving.
- **Release workflow** — publishes the library release only; the binary job is removed.
- **README, CONTRIBUTING, SECURITY** — the CLI documentation and install instructions moved to the sunspecctl repository.

### Fixed

- **Stale layout decoded as valid data** — after a device changed its model chain, reads through an existing `Device` returned the registers at the old addresses decoded with the old schemas, without error. Found by the chaos tests (`TestChaosChainChanges`, `TestChaosLyingLengths`); fixed by the header verification above.
- **Endless model chain looked complete** — a device whose chain never reaches an end marker was discovered as a device with exactly `MaxModels` models and no indication that the walk had been cut. Found by `TestChaosEndlessChain`; fixed by the warning above.

### Removed

- **`cmd/sunspecctl`** — the command is no longer part of this module. `go install github.com/otfabric/go-sunspec/cmd/sunspecctl@latest` stops at v0.4.2; use `go install github.com/otfabric/sunspecctl@latest`. The releases of the new repository are numbered from v0.1.0.
- **`sunspecctl` release binaries** — releases of this repository no longer carry `sunspecctl-<version>-*` archives. Download them from the [sunspecctl releases](https://github.com/otfabric/sunspecctl/releases). The archives attached to v0.4.2 and earlier stay where they are.
- **`github.com/spf13/cobra` dependency** — it was only used by the command. The module now depends on go-modbus alone.
- **Makefile** — the `build-cli`, `build-all`, `release-all` and `install` targets are gone; `make build` regenerates the registry and builds the packages.

### Unchanged

- No existing function or type changed its signature, and the model definitions are those of v0.4.2. Import path remains `github.com/otfabric/go-sunspec`. `testutil` remains public and source compatible: sunspecctl's tests use it.

---

## v0.4.2

**Date:** 2026-10-11
**Previous release:** v0.4.1

## Summary

Patch release: adopts go-modbus v1.3.0. No API or model changes.

## Changes

### Changed

- **go-modbus** — requires `github.com/otfabric/go-modbus` v1.3.0 (was v1.2.1). What callers of `Client` and users of `sunspecctl` notice on TCP: after a request times out the connection is replaced, so a late response is never taken for the answer to the next request; an open client reconnects by itself after a dropped connection (the request that hits the dead connection still fails); and cancelling the context of a call interrupts the request in flight.

### Unchanged

- No API, wire-format or model changes. Import path remains `github.com/otfabric/go-sunspec`.

---

## v0.4.1

**Date:** 2026-10-09
**Previous release:** v0.4.0

## Summary

Patch release: sync the SunSpec model definitions with upstream. One model changed: the units of a point in model 122. This is the first update found by the weekly models check added in v0.4.0 ([#1](https://github.com/otfabric/go-sunspec/issues/1)). No API changes.

## Changes

### Changed

- **Model 122 (Measurements_Status)** — the units of **`WAval`** (available watts) are now **`W`**; upstream changed them from `var`. `DecodedPoint.Units` for this point changes from `"var"` to `"W"`, and so does the unit `sunspecctl` prints next to it. The point's type, size, scale factor (`WAval_SF`) and value are unchanged.
- **`models/model_122.json`** — refreshed from [sunspec/models](https://github.com/sunspec/models) `master` with `./sync-models.sh`; still 112 compiled models.
- **`registry/models_gen.go`** — regenerated with `make generate`.

### Unchanged

- No other model differs from upstream (`./check-models.sh` reports the local copy in sync), and there are no API, wire or behaviour changes. Import path remains `github.com/otfabric/go-sunspec`.

---

## v0.4.0

**Date:** 2026-10-09
**Previous release:** v0.3.1

## Summary

Models are now decoded as the full tree of groups their definition describes, which fixes the DER curve and trip models that were decoded incompletely; this changes the shape of the decoded model and of the registry (see **Breaking changes**). `sunspecctl` can now reach SunSpec devices on serial lines with non-default settings, the repository watches the official SunSpec model definitions for changes every week, and the project gets the same quality gates as the rest of the otfabric library family: full doc comments, a much larger test suite, and stricter lint, formatting and coverage checks. Built on go-modbus v1.2.1.

## Breaking changes

There are API changes in this release. The module is pre-1.0 and the changes are needed to represent SunSpec models correctly.

- **Decoded models are a group tree.** `DecodedModel.FixedBlock` and `DecodedModel.RepeatingBlocks` are replaced by `DecodedModel.Group`, a `*DecodedGroup` with the model's own `Points` and, in `Groups`, the instances of the groups nested inside it, to any depth. `DecodedBlock` is renamed `DecodedGroup`; it gains `Name` and `Groups`, and `GroupIndex` becomes `Index` (0 for the top-level group, 1..N for nested instances).
  - `dm.FixedBlock.Points` → `dm.Group.Points`
  - `dm.RepeatingBlocks` → `dm.Group.Groups` (or `dm.Group.GroupsNamed("module")`)
  - New helpers: `DecodedModel.Point`, `DecodedGroup.Point`, `FindPoint`, `GroupsNamed`, `Walk`.
- **The registry is a group tree.** `ModelMeta.FixedBlock` and `ModelMeta.RepeatingBlock` are replaced by `ModelMeta.Group`. `GroupMeta` gains `Desc`, `Type`, `Count`, `CountPoint` and `Groups`; its `Repeating` field is now the method `Repeating()`. `ModelMeta.RepeatingLength()` is removed; `FixedLength()` remains. New helpers `GroupMeta.Group` and `GroupMeta.Point`.
- **`DecodedPoint.RegisterOffset`** is now the offset from the model's ID register (the index in `RawRegisters`); it used to be relative to the point's block.
- **`sunspecctl` table output** labels nested groups by name and instance, indented under their parent (`[module 1]`, `[Crv 2]` → `[Pt 1]`), instead of `[Repeating[0]]`. JSON output follows the new `DecodedModel` shape.
- **Warning texts** for registers that do not fit a group changed, and warnings from nested groups carry the group path.

## Changes

### Added

- **`sunspecctl` serial settings** — new global flags `--baud`, `--data-bits`, `--parity` (`none`, `even`, `odd`) and `--stop-bits` for `rtu://` and `ascii://` URLs. Previously only `--url` was passed on, so a serial device could be reached only at the go-modbus defaults (19200 baud, no parity, 2 stop bits). Example: `sunspecctl models --url rtu:///dev/ttyUSB0 --baud 9600 --stop-bits 1 --unit-id 3`. Invalid values are rejected before the port is opened. The flags are ignored for network URLs.
- **Modbus ASCII** — `ascii://<device>` and `asciiovertcp://host:port` URLs work with the library and the CLI, through go-modbus v1.2.
- **Weekly SunSpec models check** — a GitHub Actions workflow ([`models-check.yml`](.github/workflows/models-check.yml)) compares `models/` with [sunspec/models](https://github.com/sunspec/models) every Monday. When upstream has new, changed or removed models it opens an issue (or updates the open one) showing what changed — the points that differ and the JSON diff — and closes it once `models/` is back in sync.
- **`check-models.sh`** / **`make models-check`** — the read-only check behind that workflow. `--diff` prints the point-level and JSON differences; `--diff-file FILE` writes them to a file.
- **CONTRIBUTING.md**, **SECURITY.md**, **codecov.yml** (project target 90%).
- **`.golangci.yml`** — the lint configuration `make lint-ci` refers to (errcheck, govet, staticcheck, ineffassign, misspell, godot, nilerr, exhaustive, gofmt, goimports).
- **`make fmt-check`** — part of `make check`. Formatting is done with the `gofmt` of the Go version in `go.mod` (the one CI uses), and the check fails if that `gofmt` or the locally installed one would change a file.

### Changed

- **README** — rewritten: what the library does and for whom, supported models, decoded values, serial and other transports, CLI installation, FAQ.
- **Doc comments** — every exported identifier in `sunspec`, `registry` and `testutil` is documented.
- **Tests** — statement coverage raised from 58% to **98%** of the library and tooling packages, and from 4% to 99% for `sunspecctl`; the generator, the model parser, the fixture server and every `sunspecctl` command are now tested. A test regenerates the registry from `models/` and fails if `registry/models_gen.go` is out of date.
- **Coverage gate** — `make check` now measures every package (it was the library packages only) and requires 90% (was 75%). CI tests `cmd/sunspecctl` too.
- **Not-implemented detection for strings and addresses** — a `string` point that is all NUL, an `ipaddr` of `0.0.0.0`, an all-zero `ipv6addr` and an `eui48` of `FF:FF:FF:FF:FF:FF` are now reported with `Implemented: false`, as the SunSpec specification defines. They used to be reported as implemented, so `sunspecctl` listed empty rows for them. **Behaviour change** for code that relied on `Implemented` being true for these.

### Fixed

- **Models with nested or sibling groups were decoded incompletely.** The registry kept one fixed and one repeating block per model. The DER curve and trip models (705–710, 712) and 64410/64411 lost the groups nested inside their repeating group (the curve points), and model 704 kept only the first of its four sibling groups, treated as repeating. Every group of every model is now in the registry and decoded.
- **Group counts are taken from the model.** The number of instances of a nested group now comes from its count point (`NCrv`, `NPt`, `NStr`, …) or its fixed count, as the model defines; a group without a count occurs exactly once. Only groups defined with count 0 repeat for the remaining length of the model, as before.
- **Scale factors in nested groups.** A named scale factor is looked up in the point's own group instance first and then in the enclosing groups, so curve points scaled by a factor defined at the top of the model are scaled. A scale factor that a nested group reports as not implemented does not hide a usable one further out.
- **Scaled values had floating-point artefacts.** A value such as 95 with scale factor -2 came out as `0.9500000000000001`; it is now exactly `0.95`.
- **EUI-48 (MAC address) points were decoded from the wrong registers.** An `eui48` point is four registers with the address in the low 48 bits; the decoder read the first three registers, which shifted the address by two bytes and dropped its last two. Affects models 11 and 16.
- **JSON encoding failed for float models with unimplemented points.** A float point the device reports as not implemented is NaN, which `encoding/json` rejects, so `sunspecctl read --json` (and `read-model`, `read-point`, `poll*`) failed on models such as 111–113 and 211–214, and so did `json.Marshal` on a `DecodedModel`. `DecodedPoint` now encodes non-finite values as `null`; field names are unchanged.
- **Reads that reached the end of the address space wrapped around.** A model read split into several Modbus requests could wrap from register 65535 to 0 and return those registers as if they were contiguous. Such a range is now rejected before any I/O.
- **Panics on nil or malformed input** replaced by errors or safe behaviour: a nil `*modbus.Client` (`Detect`, `Discover`, `Open`, `ReadModel`, `ReadPoint`, `ReadAll`), `NewDevice` with a nil discovery result, `DecodeModel` with a nil schema, `registry.Register(nil)`, and caller-supplied schemas whose points have a negative offset or fewer registers than their type needs.
- **Enum symbols with negative values** no longer match an unimplemented `enum32` value.

## Dependencies

- Go 1.23+
- [otfabric/go-modbus](https://github.com/otfabric/go-modbus) `v1.1.3` → **v1.2.1** (Modbus ASCII transport, corrected function probing, server and engine fixes; see its release notes)
- [spf13/cobra](https://github.com/spf13/cobra) v1.10.2 (CLI only)

---

## v0.3.1

**Date:** 2026-07-30
**Previous release:** v0.3.0

## Summary

Patch release: bump go-modbus to v1.1.3 (pulls go-serial v0.1.6). No API or
behaviour changes.

## Changes

### Dependencies

- **go-modbus** — `v1.1.1` → **v1.1.3**
- **go-serial** (indirect) — `v0.1.5` → **v0.1.6**

### Unchanged

- No API, wire, or behavioural changes. Import path remains `github.com/otfabric/go-sunspec`.

---

## v0.3.0

**Date:** 2026-07-29

## Summary

Align documentation and error contracts with the rest of the otfabric library family. Sync SunSpec JSON models from upstream and regenerate the compiled registry. Minor release: new exported error types and removal of an unused sentinel.

## Changes

### Added

- **doc.go** — package overview covering scope, ownership, concurrency, and entry points.
- **API.md** / **ERRORS.md** — public API and error taxonomy.
- **DecodeError** — typed decode failure with model/point location fields.
- **ErrPointNotFound** — sentinel for missing point names in `ReadPoint`.
- Runnable examples for `DecodeModel` and registry lookups.
- **Makefile `vuln`** — `govulncheck ./...`, included in `make check`.
- **Makefile coverage targets** — `coverage`, `coverage-html`, `coverage-check` (minimum 75% on library packages `.` and `./registry`), and `coverage-clean`.
- **models/README.md** — documents upstream source of the JSON model definitions ([sunspec/models](https://github.com/sunspec/models) `json/` on `master`).
- Additional unit/integration coverage for `Detect`, `ReadPoint`, `toGMSunspecOptions`, IPv6 decode, scale application, and registry length helpers.

### Changed

- **README** — quickstart handles `modbus.New` / `Open` errors; documents ownership, concurrency, inherited Modbus observability; corrects `registry.All()` return type; documents model provenance and Apache-2.0 upstream license.
- **ErrUnknownModel** — comment clarifies it means “not in discovery”, not “no local schema”.
- **ErrPartialRead** — wraps the underlying Modbus cause with `%w`.
- **Makefile** — exports `GOWORK=off` so checks and builds ignore a parent `go.work` and run as a standalone module; `make check` enforces the coverage gate.
- **SunSpec models** — refreshed `models/*.json` from [sunspec/models](https://github.com/sunspec/models) `master` via `./sync-models.sh` (59 files updated; still 112 compiled models). Mostly description-text cleanup; **model 64415** gains `SubscribedResource` and `SubscriptionEna`.
- **registry/models_gen.go** — regenerated with `make generate` to match the synced JSON.

### Removed

- **ErrUnsupportedPointType** — unused. Unsupported point types continue to produce `DecodedModel` warnings with raw registers retained.

## Dependencies

- Go 1.23+
- [otfabric/go-modbus](https://github.com/otfabric/go-modbus) v1.1.1
- [spf13/cobra](https://github.com/spf13/cobra) v1.10.2 (CLI only)

---

## v0.2.3

**Date:** 2026-07-08

## Summary

Prepare the repository for public open-source release under the MIT License. Add license files and SPDX headers, and standardize README badges for publication.

## Changes

### Added

- **LICENSE** — root MIT license file (`Copyright (c) 2026 OT Fabric`).
- **SPDX headers** — `// SPDX-License-Identifier: MIT` on all first-party Go source files.
- **README** — license section and table of contents.

### Changed

- **README badges** — standardized badge block for public release: added pkg.go.dev reference, removed Go Report Card, switched Codecov to a tokenless public URL, and normalized the release badge label.
- **go-modbus** — upgraded `github.com/otfabric/go-modbus` from v1.0.4 to v1.1.1.

## Dependencies

- Go 1.23+
- [otfabric/go-modbus](https://github.com/otfabric/go-modbus) v1.1.1
- [spf13/cobra](https://github.com/spf13/cobra) v1.10.2 (CLI only)

---

## v0.2.2

**Date:** 2026-03-23

## Summary

Remove stale `github.com/otfabric/sunspec` dependency left over from the repository rename. All internal imports and documentation now use the current module path `github.com/otfabric/go-sunspec`.

## Changes

### Changed

- **Module imports** — replaced all `github.com/otfabric/sunspec` imports with `github.com/otfabric/go-sunspec` across 10 source files.
- **go.mod / go.sum** — removed the `github.com/otfabric/sunspec v0.2.0` dependency (circular self-reference under the old name).
- **README** — updated title, badges, install command, code examples, project structure, and dependency list to reflect the `go-sunspec` / `go-modbus` module paths.

## Dependencies

- Go 1.23+
- [otfabric/go-modbus](https://github.com/otfabric/go-modbus) v1.0.4
- [spf13/cobra](https://github.com/spf13/cobra) v1.10.2 (CLI only)

---

## v0.2.1

**Date:** 2026-03-23

## Summary

Enhance `sunspecctl` build metadata and improve project layout. The CLI binary now embeds full version, tag, commit, and build-date information via `-ldflags`, and local builds output to `./bin/`.

## Changes

### Changed

- **Version command** — `sunspecctl version` now prints version, git tag, commit hash, and build date (previously only printed the version string). Supports `--json` for structured output.
- **Build-time ldflags** — Makefile passes `-X main.version`, `-X main.tag`, `-X main.commit`, and `-X main.buildDate` to match the CI release workflow.
- **Build output directory** — `make build` and `make build-cli` now output the binary to `./bin/sunspecctl` instead of the project root. `make install` and `make clean` updated accordingly.

### Added

- **Release workflow** — new `release-sunspecctl-binary` job in `release.yml` publishes cross-platform `sunspecctl` binaries via the shared `go-binary-release` workflow with full ldflags.

## Dependencies

- Go 1.23+
- [otfabric/go-modbus](https://github.com/otfabric/go-modbus) v1.0.4
- [spf13/cobra](https://github.com/spf13/cobra) v1.10.2 (CLI only)

---

## v0.2.0

**Date:** 2026-03-17

## Summary

Migrate from `github.com/otfabric/modbus` to `github.com/otfabric/go-modbus`. The library now uses the shared transport and register API from go-modbus and delegates SunSpec marker detection and model-header enumeration to `go-modbus/sunspec`, while keeping this package as the high-level decoded SunSpec API.

## Changes

### Breaking

- **Modbus dependency** — `github.com/otfabric/modbus` v0.2.2 replaced by `github.com/otfabric/go-modbus` v1.0.1. Import paths and type names change:
  - Import: `github.com/otfabric/go-modbus` (and `github.com/otfabric/go-modbus/sunspec` where low-level discovery types are needed)
  - `*modbus.ModbusClient` → `*modbus.Client`
  - `modbus.ClientConfiguration` → `modbus.Config`
  - `modbus.NewClient(...)` → `modbus.New(...)`
  - `modbus.ServerConfiguration` → `modbus.ServerConfig` (test utilities)
- **Public API** — SunSpec result types are now owned by this package instead of re-exported from modbus:
  - `Detect()` now returns `*sunspec.DetectionResult` (was `*modbus.SunSpecDetectionResult`)
  - `ModelInstance.Header` is now `sunspec.ModelHeader` (was `modbus.SunSpecModelHeader`)
  - `DiscoveryResult.Raw` is now `*gmsunspec.DiscoveryResult` (was `*modbus.SunSpecDiscoveryResult`). New types `DetectionResult`, `ProbeAttempt`, and `ModelHeader` are defined in this package.

### Added

- **CLI** — `newClient()` now sets `Timeout`, `DialTimeout` (5s), and `Logger` (NopLogger) explicitly for clearer transport behaviour.

### Unchanged

- Discovery flow, registry enrichment, decode API, and CLI commands (`detect`, `models`, `read`, `read-model`, `read-point`, `poll`, etc.) are unchanged. Behaviour and output shape remain compatible.

## Dependencies

- Go 1.21+
- [otfabric/go-modbus](https://github.com/otfabric/go-modbus) v1.0.1
- [spf13/cobra](https://github.com/spf13/cobra) v1.10.2 (CLI only)

---

## v0.1.3

**Date:** 2026-03-12

## Summary

Export SunSpec protocol constants so downstream consumers (e.g. strategies parsing raw `ScanResult.Data`) can reference the canonical marker, end-model sentinel, and default base address values directly instead of maintaining mirrored copies.

## Changes

### Changed

- **Dependency upgrade** — `github.com/otfabric/modbus` v0.2.1 → v0.2.2
- **SunSpec constants** — The following values are now re-exported from the modbus library:
  - `SunSpecMarkerReg0` (`0x5375`) / `SunSpecMarkerReg1` (`0x6E53`) — "SunS" marker registers
  - `SunSpecEndModelID` (`0xFFFF`) / `SunSpecEndModelLength` (`0`) — end-of-chain sentinel
  - `SunSpecDefaultBaseAddresses` (`[]uint16{0, 40000, 50000, 1, 39999, 40001, 49999, 50001}`) — default probe addresses
- **Test utilities** — `testutil.NewSunSpecFixture` now uses the modbus constants instead of hardcoded magic numbers

### Unchanged

- All SunSpec discovery methods, types, and behaviour unchanged. This is a purely additive API change.

## Dependencies

- Go 1.21+
- [otfabric/modbus](https://github.com/otfabric/modbus) v0.2.2
- [spf13/cobra](https://github.com/spf13/cobra) v1.10.2 (CLI only)

---

## v0.1.2

**Date:** 2026-03-12

## Summary

Adds polling commands, version command, build-time version injection, linter fixes, and switches to the published modbus dependency.

## New Commands

- **`poll`** — repeatedly read and decode all models at a configurable interval
- **`poll-model`** — repeatedly read a specific model by ID
- **`poll-point`** — repeatedly read a single named point
- **`version`** — print the build version

All poll commands support `--interval` (default `30s`, accepts `s`/`m`/`h`) and `--count` (default `0` = infinite, Ctrl-C to stop).

## Changes

- **Published dependency** — replaced local `replace` directive with `github.com/otfabric/modbus v0.2.1`
- **Version injection** — `sunspecctl version` prints the version set via `-ldflags` at build time (defaults to `git describe`)
- **Linter fixes** — resolved all 13 `errcheck` findings in CLI and test utilities; `make lint` now runs `golangci-lint` (matching CI)
- **CI cleanup** — removed unnecessary modbus checkout step from CI and release workflows

## Testing

- 6 new tests for poll loop logic (single, multiple, error stop, context cancellation, infinite loop, per-iteration timeout)
- All existing tests continue to pass (21 decode + 7 integration + 5 registry)

## Dependencies

- Go 1.21+
- [otfabric/modbus](https://github.com/otfabric/modbus) v0.2.1
- [spf13/cobra](https://github.com/spf13/cobra) v1.10.2 (CLI only)

---

## v0.1.0

**Date:** 2026-03-12

## Summary

Initial release of the `otfabric/sunspec` Go library and `sunspecctl` CLI tool for reading SunSpec devices over Modbus.

## Highlights

- **Auto-discovery** — detect SunSpec presence and enumerate all models on a device
- **Full decoding** — all standard SunSpec point types: int, uint, float, string, enum, bitfield, IP addresses, accumulators, scale factors
- **Scale factor resolution** — automatic SF resolution for both point-reference and literal scale factors
- **Repeating blocks** — full support for meters, MPPTs, and other models with repeating groups
- **Registry** — compiled metadata for 112 SunSpec models, generated from upstream JSON definitions
- **Batch reading** — transparent splitting of reads >125 registers
- **`sunspecctl` CLI** — `detect`, `models`, `read`, `read-model`, `read-point` commands with `--json` and `--raw` output

## What's Included

### Library (`github.com/otfabric/go-sunspec`)
- `Detect()` / `Discover()` / `Open()` — device discovery
- `Device.ReadAll()` / `ReadModel()` / `ReadModelByID()` / `ReadPoint()` — read API
- `DecodeModel()` — standalone model decoder
- `registry` package — model metadata lookups (`ByID`, `Known`, `All`, `Count`)

### CLI (`cmd/sunspecctl`)
- Cross-platform binaries: linux/amd64, linux/arm64, linux/armv7, darwin/amd64, darwin/arm64
- Shell completion: bash, zsh, fish, powershell

### Testing
- 21 unit tests covering all point type decoders and scale factor resolution
- 7 integration tests with in-process Modbus server fixtures
- 5 registry tests

## Dependencies

- Go 1.21+
- [otfabric/modbus](https://github.com/otfabric/modbus) v0.2.0+
- [spf13/cobra](https://github.com/spf13/cobra) v1.10.2 (CLI only)

---
