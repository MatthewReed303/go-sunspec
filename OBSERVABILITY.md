# Observability

This package defines no logger and no metrics: logging, metrics, retries and timeouts belong to the injected `*modbus.Client`, and on the serving side to the `*modbus.Server` ([API.md](API.md#observability-inherited)). What it reports are the facts only it knows, at the SunSpec layer, as typed values.

What it reports itself:

| What | Where |
|---|---|
| Something in a model that could not be decoded fully | `DecodedModel.Warnings` |
| A model without a schema, returned as raw registers | a warning from `ReadModel` |
| What detection tried | `ProbeAttempt` entries in `DetectionResult` |
| Why a decode or encode failed | `DecodeError`, `EncodeError` ([ERRORS.md](ERRORS.md)) |
| Discovery notes as typed values: models without a schema, a chain cut off at `MaxModels` | `DiscoveryResult.Anomalies` (since v0.13.0) |
| What happened to each `WritePoint`: not sent and why, acknowledged, failed | `Device.WriteOptions.OnEvent` (since v0.13.0) |
| Client writes a `Server` stored, and reads and writes it refused, with the reason | `ServerOptions.OnEvent` (since v0.13.0) |
| A client write before it takes effect, to decide it | `ServerOptions.OnWrite` |

## Facts and their stages

Each fact names the stage it reports, and no later one:

| Fact | Stage | Not |
|---|---|---|
| `ServerWriteApplied` | stored in the served registers | answered, or received by the client: the answer is go-modbus's to write |
| `ServerWriteRefused`, `ServerReadRefused` | decided, with the exception the `Server` returns | answered: go-modbus sends no answer after a stop, a close or a `runtime.Goexit` |
| `WriteAcknowledged` | the device answered FC 16 normally | what the device did: `WritePoint`'s read-back returns the point as it reads afterwards |
| `WriteFailed` | handed to the client, which returned an error | not applied: after a transport error or timeout it is not known whether the device applied it |
| `WriteNotSent` | nothing was sent | |
| `ServerEventsDropped`, `WriteEventsDropped` | a queue of `OnEvent` was full and this many events of each kind were dropped, in this place of the order of its lane | anything about the requests or writes themselves, which were served as if nothing had been dropped |

## Delivery

Since v0.16.0 `ServerOptions.OnEvent` and `WriteOptions.OnEvent` are delivered asynchronously and best-effort, through queues the library owns (before, they ran on the goroutine of the request or of `WritePoint`, which waited for them):

- **Two lanes.** Security-relevant events and ordinary ones each have a queue and a goroutine of their own ([Security-event capacity](#security-event-capacity), since v0.21.0).
- **Bounded.** `EventQueueLength` events per lane (`DefaultEventQueueLength`, 256, by default) and one delivery goroutine per lane, which exists only while events are queued. There is no synchronous delivery and no unbounded mode.
- **Ordered per lane.** One call at a time, in the order the lane's events were queued. The calls of the two lanes may overlap, and there is no order between them. A lock or channel that `OnEvent` holds while it blocks joins the lanes again: hold it only to change the state both use.
- **Drop and count.** An event that finds the queue full is dropped. `Server.EventStats()` and `WriteOptions.EventStats()` count what was delivered, dropped (`Dropped`, `SecurityDropped` for those of the security lane, and `DroppedWrites` for the reports of writes), what failed (`Failed`: a panic or `runtime.Goexit` in `OnEvent`) and what is queued; they are read without `OnEvent` and go on when it blocks. In the stream itself, the next event of the lane after drops is a gap event (`ServerEventsDropped`, `WriteEventsDropped`) with the count of each kind dropped, in their place; it does not say which lane lost a refusal, `SecurityDropped` does.
- **Peers can flood it.** Every refused request to a `Server` is an event, and any client that can connect can send refused requests as fast as the `Server` answers them. With an `OnEvent` slower than that, the security lane fills and refusals are dropped; nothing else is held up, and the reports of stored writes have the other lane. A flood of writes that are stored (a client the `Server` and `OnWrite` let write) fills that one, and `DroppedWrites` counts each one lost.
- **Not the system of record.** Use `OnEvent` and the counts for monitoring and detection. What a `Server` stores is what `Server.Model` reads, and `ServerOptions.OnWrite` sees every write, synchronously, before it is stored: an application that must record every write records it there (and refuses the write when recording fails). On the client, what `WritePoint` returns is the record of the write.
- **Failures are isolated.** A panic in `OnEvent` is recovered and counted; a `runtime.Goexit` is counted and a new goroutine delivers the rest; an `OnEvent` that blocks holds the goroutine of its lane only, which is not replaced. None of it changes an outcome, an answer or what `WritePoint` returns, and `OnEvent` may call the `Server` or the `Device` that reports to it.
- **Owned payloads.** Each event belongs to `OnEvent`: the library keeps no reference to it, and its slices are built for it alone.

A configured callback is an explicit field, always used: nothing is found by type assertion.

## Security-event capacity

Review rule OBS-R03 of otfabric/engineering policy 1.11: ordinary observations cannot take the capacity security-relevant ones need. The library owns two mechanisms that deliver observations, `ServerOptions.OnEvent` and `WriteOptions.OnEvent`; it has no logger and no metrics. SunSpec and Modbus mandate no event delivery to the application, and neither lane is lossless.

| | Security lane | Ordinary lane |
|---|---|---|
| `ServerOptions.OnEvent` | every refusal but `RefusedUnit`: ranges and points a client may not reach, `OnWrite` and `OnRead` that refused, failed or ended, a model that changed, `MaxPendingDecisions` reached | `ServerWriteApplied`; `RefusedUnit`, requests for another device |
| `WriteOptions.OnEvent` | `WriteFailed` (the device refused, or the outcome is not known); `WriteNotSent` with `ErrWriteRefused`, `ErrPointNotWritable`, `ErrModelChanged` or `modbus.ErrFunctionCodeNotAllowed` | `WriteAcknowledged`; every other `WriteNotSent` (an unknown point, a value that cannot be encoded, a failed read) |
| Admission | `EventQueueLength` places of its own | `EventQueueLength` places; on a `Server` a quarter of them only for `ServerWriteApplied` |
| Saturation | dropped, counted in `SecurityDropped` and `Dropped`; the request or `WritePoint` never waits | dropped, counted in `Dropped` (and `DroppedWrites`) only |
| Delivery | a goroutine of its own, in order; an `OnEvent` that blocks on an ordinary event does not hold it | a goroutine of its own, in order |
| Shutdown | not tied to `Serve`: what is queued is delivered after it returns, and a later `Serve` uses the same lanes and counts | the same |

Allowed decisions are ordinary, refusals are security: `ServerWriteApplied` is ordinary also when `OnWrite` allowed the write, an answer the application gave itself, synchronously. An application that treats every stored write as a security record writes it in `OnWrite`. A sustained flood of refusals fills the security lane only: memory stays at the queue's bound, no goroutine is added, and requests are answered. Up to v0.20.0 both kinds shared one queue and one goroutine; no option brings that back. Tests: [TESTING.md](TESTING.md#callback-isolation).

## Cost and keys

With no callback set, the `Server` holds no queue and the request path allocates nothing more (`TestServerHotPathAllocationBudget`, measured with go1.27.4). Since v0.14.0 a `ServerEvent` carries go-modbus's `ConnectionID` and `RequestSeq` of its request (go-modbus v1.25.0 hands them to the handler), the keys of go-modbus's own reports of the same request (`ServerPDUExchange`, `AuthorizationDecisionEvent.Request`, `ProtocolViolation`): join them by key, not by address and order. Neither is a metric label. The keys add no allocation (`TestServerHotPathAllocationBudget`).
