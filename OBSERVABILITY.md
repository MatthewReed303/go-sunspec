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
| `ServerEventsDropped`, `WriteEventsDropped` | the queue of `OnEvent` was full and this many events of each kind were dropped, in this place of the order | anything about the requests or writes themselves, which were served as if nothing had been dropped |

## Delivery

Since v0.16.0 `ServerOptions.OnEvent` and `WriteOptions.OnEvent` are delivered asynchronously and best-effort, through a queue the library owns (before, they ran on the goroutine of the request or of `WritePoint`, which waited for them):

- **Bounded.** `EventQueueLength` events (`DefaultEventQueueLength`, 256, by default) and one delivery goroutine, which exists only while events are queued. There is no synchronous delivery and no unbounded mode.
- **Ordered.** One call at a time, in the order the events were queued.
- **Drop and count.** An event that finds the queue full is dropped. `Server.EventStats()` and `WriteOptions.EventStats()` count what was delivered, dropped (`Dropped`, and `DroppedWrites` for the reports of writes), what failed (`Failed`: a panic or `runtime.Goexit` in `OnEvent`) and what is queued; they are read without `OnEvent` and go on when it blocks. In the stream itself, the next event after drops is a gap event (`ServerEventsDropped`, `WriteEventsDropped`) with the count of each kind dropped, in their place.
- **Peers can flood it.** Every refused request to a `Server` is an event, and any client that can connect can send refused requests as fast as the `Server` answers them. With an `OnEvent` slower than that, the queue fills and events are dropped; nothing else is held up. A quarter of a `Server`'s queue is reserved for `ServerWriteApplied`, so a flood of refusals cannot crowd out the report of a stored write. The reserve does not hold against a flood of writes that are stored (a client the `Server` and `OnWrite` let write): those overflow it, and `DroppedWrites` counts each one lost.
- **Not the system of record.** Use `OnEvent` and the counts for monitoring and detection. What a `Server` stores is what `Server.Model` reads, and `ServerOptions.OnWrite` sees every write, synchronously, before it is stored: an application that must record every write records it there (and refuses the write when recording fails). On the client, what `WritePoint` returns is the record of the write.
- **Failures are isolated.** A panic in `OnEvent` is recovered and counted; a `runtime.Goexit` is counted and a new goroutine delivers the rest; an `OnEvent` that blocks holds the delivery goroutine only, which is not replaced. None of it changes an outcome, an answer or what `WritePoint` returns, and `OnEvent` may call the `Server` or the `Device` that reports to it.
- **Owned payloads.** Each event belongs to `OnEvent`: the library keeps no reference to it, and its slices are built for it alone.

A configured callback is an explicit field, always used: nothing is found by type assertion. With no callback set, the `Server` holds no queue and the request path allocates nothing more (`TestServerHotPathAllocationBudget`, measured with go1.27.4). Since v0.14.0 a `ServerEvent` carries go-modbus's `ConnectionID` and `RequestSeq` of its request (go-modbus v1.25.0 hands them to the handler), the keys of go-modbus's own reports of the same request (`ServerPDUExchange`, `AuthorizationDecisionEvent.Request`, `ProtocolViolation`): join them by key, not by address and order. Neither is a metric label. The keys add no allocation (`TestServerHotPathAllocationBudget`).
