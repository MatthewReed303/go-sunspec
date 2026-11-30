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

Delivery is synchronous, on the goroutine of the request (`OnEvent`) or of the caller (`WriteOptions.OnEvent`): the library owns no queue and drops nothing; the callback must return at once. A panic in a callback is recovered and changes no outcome. A configured callback is an explicit field, always used: nothing is found by type assertion. With no callback set, the request path allocates nothing more (`TestServerHotPathAllocationBudget`, measured with go1.27.4). Since v0.14.0 a `ServerEvent` carries go-modbus's `ConnectionID` and `RequestSeq` of its request (go-modbus v1.25.0 hands them to the handler), the keys of go-modbus's own reports of the same request (`ServerPDUExchange`, `AuthorizationDecisionEvent.Request`, `ProtocolViolation`): join them by key, not by address and order. Neither is a metric label. The keys add no allocation (`TestServerHotPathAllocationBudget`).
