# Testing go-sunspec

How to run each tier. No hardware is needed. What each layer is for, and how to add to it, is in [CONTRIBUTING.md](CONTRIBUTING.md#test-layers).

## Tiers

| Tier | Command | Prerequisites | In CI |
|---|---|---|---|
| Unit, round trip | `make test` | none | yes, Go 1.26 and 1.27, with `-race` |
| End-to-end | `make e2e` (`TestE2E*`, `TestIntegration*`) | none | yes, as part of the package tests |
| Chaos, stress | part of `make test` | none | yes, for a second or two each |
| Soak | `make soak` | none | no |
| Fuzz | `make fuzz` (`FUZZTIME`, default 30s) | none | yes, 10s per target; 5 minutes per target in the nightly workflow |
| 32-bit | `GOARCH=386 go test ./...` | a host that runs 386 binaries (linux/amd64) | nightly workflow |
| Benchmarks | `make bench` (`BENCHTIME`) | none | no |
| Cross-compile | `make cross` | none | no |
| Interop | `make interop` (build tag `interop`) | Docker | yes, Interop workflow and daily |
| Model checksums | `make models-verify` | none | yes, with `make generate-check` |
| Model drift | `make models-check` | network | weekly workflow, reports only |

`make interop` runs [`interop/`](interop/) against pysunspec2 and cB-Sigma in Docker ([INTEROPERABILITY.md](INTEROPERABILITY.md)). With `SUNSPEC_REQUIRE_INTEROP=1`, which `make interop` and the workflow set, missing Docker is a failure and not a skip. `SUNSPEC_INTEROP_PYSUNSPEC2_IMAGE` and `SUNSPEC_INTEROP_CBSIGMA_IMAGE` replace the pinned images. `SUNSPEC_INTEROP_OTFABRIC_IMAGE` adds the adapter `otfabric`, a released go-sunspec (the manual Self-interop workflow; never a default and never independent evidence), and `SUNSPEC_INTEROP_ADAPTERS` restricts a run to a comma-separated subset (`pysunspec2`, `cbsigma`, `otfabric`).

`make coverage-pkg-check` fails when one package is below `COVER_PKG_MIN` (90); CI runs it in the `coverage-packages` job.

The end-to-end tier reads the library's own `Server`, behind a real go-modbus TCP server on loopback, through the public client path. `e2e_test.go` starts with the feature-to-test matrix.

## Lifecycle contract matrix

The rows L1 to L16 of the organisation's lifecycle standard, for the long-lived types of this module. There are three: `Server` (state and a go-modbus `RequestHandler`: it starts no goroutine and has no `Close`), `Server.Serve` (owns a go-modbus server for the life of its context) and `Device` (borrows the caller's `*modbus.Client` and starts nothing). Connections, readers, request slots, reconnection and TLS belong to go-modbus, which has its own matrix. A row is MUST with the tests that cover it, or n/a with the reason.

| Row | Applies | Test, or why it does not apply |
|---|---|---|
| L1 Close twice | n/a | No type has `Close`. `Serve` ends once, with its context |
| L2 Concurrent Close | n/a | As L1 |
| L3 Close during a blocked read | n/a | Connections and their readers are go-modbus's. The nearest case, `Serve` ending while clients read, is in `TestStressServeCycles` (it returns; leak check) |
| L4 Close during a write | n/a | Nothing here writes a shared stream |
| L5 Close during handshake | n/a | No handshake here: TLS is go-modbus's |
| L6 Cancel a pending request | MUST | `TestReadModelsCancelled`, `TestReadModelsTimeoutStopsBatch`, `TestReadRegistersPartialRead`: the call returns the context's or the transport's error and what it had read |
| L7 Late response | n/a | Matching responses to requests is go-modbus's. That a late or repeated frame never becomes a wrong value is an invariant of the chaos tests (`TestChaosScriptedFaults`, `TestChaosWritePoint`) |
| L8 Response after reconnect | n/a | Nothing here reconnects |
| L9 Callback calls a public method | MUST | `TestL09OnWriteCallsServerMethods` (`OnWrite` calls `Models` and `Model`), `TestL09OnWriteChangesItsModel` (it updates the model being written: the write is refused with exception 4; another model: accepted), `TestL09UpdateCallsServerMethods`, `TestUpdateRunsAgainAfterAChange` |
| L10 Callback calls Close | MUST, as its nearest case | No `Close`: `TestL10OnWriteEndsServe`, an `OnWrite` that cancels the context of `Serve` (`Serve` returns nil, the write took effect, leak check) |
| L11 Slow callback | MUST | `TestL11SlowOnWrite` (while `OnWrite` blocks, other clients read every model and write another one), `TestL11SlowUpdate` |
| L12 Queue at capacity | MUST | The `OnEvent` queues (since v0.16.0): `TestEventLaneGap`, `TestEventLaneReserve`, `TestServerEventFlood`, `TestServerRefusalPastOrdinaryFlood`, `TestServerOtherUnitsLeaveTheReserve`, `TestC01ServerObserverBlocks`, `TestC01WritePointObserverBlocks`, `TestWritePointRefusalPastAcknowledgedFlood` ([Security-event capacity](#security-event-capacity)) |
| L13 Concurrent sessions | MUST | `TestStressManyClients`, `TestStressServerRestart`: concurrent readers, a writer and updaters on one device, which is the design; each model stays consistent |
| L14 Failure during construction or startup | MUST | `TestNewServerErrors` (`NewServer` acquires nothing), `TestServerServe` (address in use, invalid URL: the error, and a leak check) |
| L15 Shutdown(ctx) | MUST | `TestServerServe` (returns nil, the listener is gone), `TestStressServeCycles`, `TestL15ServeShutdownCutShort` (a request that does not end within the limit: `context.DeadlineExceeded`, `Serve` does not wait, leak check once the callback returns) |
| L16 Close racing reconnect | n/a | Nothing here reconnects |

Also part of the callback contract ([API.md](API.md#the-onwrite-contract)): `TestOnWriteThatDoesNotReturnNormally` (behind a go-modbus server: exception 4, nothing changes, the `Server` keeps serving), `TestOnWriteOwnsServerWrite` (what `OnWrite` changes in its `ServerWrite` is not stored) and `TestUpdateValuesKeptAsDocumented`. These tests wait on channels; their one timeout only bounds a wait that would otherwise hang.

## Decision points and facts

The decision points (`ServerOptions.OnWrite`, `OnRead`, `Device.WriteOptions.Authorize`) and the facts (`ServerOptions.OnEvent`, `Device.WriteOptions.OnEvent`, `DiscoveryResult.Anomalies`), as SEC-R02 and OBS-R02 of the engineering policy ask:

| What | Test |
|---|---|
| Refuse-all sweep, device side: every writable point of every registry model as served, with FC 16 and FC 06, and every model read, over loopback; each decision asked once per request, every refusal reported, the device map unchanged | `TestE2EServerRefuseAllSweep` |
| Every function code 0 to 255, raw frames over loopback: only FC 03 reaches `OnRead`, only FC 06 and 16 `OnWrite`; no normal answer, nothing changes | `TestE2EServerFunctionCodeSweep` |
| Refuse-all sweep, client side: every `WritePoint` of every top-level `RW` point of every registry model; nothing reaches the device, `WriteOptions.Authorize` sees each write as encoded | `TestE2EWritePointRefuseAllSweep` |
| A decision that panics or calls `runtime.Goexit` refuses; the connection's slot is freed (`MaxClients: 1`) and the next client is served | `TestServerDecisionDoesNotReturn`, `TestWritePointAuthorizeDoesNotReturn` |
| A decision that allows after its context was cancelled while it ran (client leaves, server stops, the decision stops the server itself) refuses; one asked with a context already done stands | `TestServerDecisionEndsWithItsContext`, `TestWritePointAuthorizeLate` |
| A decision's input is a copy; changing it changes nothing | `TestServerDecisionInputs`, `TestWritePointAuthorizeInput`, `TestOnWriteOwnsServerWrite` |
| Each fact from a real exchange, with its kind, refusal, client, models and points | `TestServerEvents`, `TestServerEventsOfTheServerAlone`, `TestWritePointEvents`, `TestDiscoveryAnomalies` |
| A panicking or exiting observation changes no outcome, answer or result | `TestC08ServerObserverFailsAfterCommit`, `TestC08WritePointObserverFails`, `TestWritePointEvents` |
| Delivery of the facts, per lane: one goroutine, in order, bounded, drops counted and told in band, a quarter of a `Server`'s ordinary queue reserved for stored writes, a blocked observer never replaced | `TestEventLaneOrder`, `TestEventLaneGap`, `TestEventLaneReserve`, `TestEventLaneObserverFails`, `TestEventLaneBlockedObserverIsNotReplaced`, `TestServerEventFlood`, `TestServerOtherUnitsLeaveTheReserve`, `TestServerEventStatsWithoutOnEvent` (in `testing/synctest` bubbles) |
| Nothing set: a read allocates its answer only (1), a refused read nothing, a write 31, as v0.12.3 (go1.27.4) | `TestServerHotPathAllocationBudget` |
| No callback of `ServerOptions` is dropped by `devicefile` | `TestServerOptionsCallbacks`, `TestServerOptions` (package `devicefile`) |

## Callback isolation

The rows C1 to C12 of otfabric/engineering `standards/concurrency.md` (callback regression evidence), for the application code go-sunspec calls: `ServerOptions.OnWrite`, `OnRead` and `OnEvent`, the function given to `Server.Update`, and `Device.WriteOptions.Authorize` and `OnEvent`. The tests are in `callback_isolation_test.go` (decisions, `Update`), `callback_events_test.go` (`OnEvent`) and `events_test.go` (its delivery lane).

| Row | Applies | Tests, or the reason it does not apply |
|---|---|---|
| C1 A callback blocks indefinitely | yes | `TestL11SlowOnWrite`, `TestC01SlowOnRead` (other clients read and write while the decision blocks), `TestC01DatagramDecisionsLeaveRoom` (`udp://`, whose 16 goroutines serve every client: with the default bound of decisions blocked, another client is still served), `TestL11SlowUpdate`; a serial line has one goroutine, so there a decision that blocks holds the line ([LIMITATIONS.md](LIMITATIONS.md#inherited-from-go-modbus)); `TestC01ServerObserverBlocks` (while `OnEvent` blocks, two clients' writes and reads, stored and refused, are answered; the queue fills and drops are counted), `TestC01WritePointObserverBlocks` (`WritePoint` returns at once while `WriteOptions.OnEvent` blocks) |
| C2 A callback re-enters the API that called it | yes | `TestL09OnWriteCallsServerMethods`, `TestL09OnWriteChangesItsModel`, `TestL09UpdateCallsServerMethods`; `TestC02ReentrantUpdateGivesUp` (an `Update` whose function changes its own model through the `Server` gives up after `MaxUpdateAttempts` with `ErrContended`); `TestC02ServerObserverReenters` (`OnEvent` reads and updates models and sends the `Server` a request, whose event is queued behind it), `TestC02WritePointObserverReenters` (`WriteOptions.OnEvent` reads the point and calls `WritePoint`) |
| C3 A callback calls another API of the library | yes | `TestL09OnWriteCallsServerMethods`, `TestC02ServerObserverReenters`, `TestC02WritePointObserverReenters`; no lock of the `Server` or of the `OnEvent` queue is held across a callback |
| C4 A callback calls `Close` | as its nearest case | No `Close`: `TestL10OnWriteEndsServe`; `TestC02ServerObserverReenters` (`OnEvent` ends `Serve`, which returns nil) |
| C5 Every execution reservation is occupied | yes | `TestC05PendingDecisionsAtCapacity`: with `MaxPendingDecisions` decisions running, a read that needs `OnRead` is refused at once with exception 6 without calling it, and served once the decision returned. `OnEvent`'s queue full: events are dropped at once and counted, nothing waits (`TestServerEventFlood`, `TestC01ServerObserverBlocks`) |
| C6 Timeouts repeat under sustained load | yes | `TestC11PendingDecisionsOutliveServe`: a decision abandoned by one `Serve` still counts in the next; `TestC11DefaultBoundAcrossServes`: without `MaxPendingDecisions` the decisions abandoned by several `Serve` calls stop at `DefaultMaxPendingDecisions`. `OnEvent` has no timeout: its lanes belong to the `Server` (or the `WriteOptions`) across every `Serve`, and a blocked observer keeps the one goroutine of its lane, never replaced, while a thousand events queue and drop (`TestEventLaneBlockedObserverIsNotReplaced`) |
| C7 A result arrives after its deadline | yes | `TestServerDecisionEndsWithItsContext`, `TestWritePointAuthorizeLate`; `TestC11PendingDecisionsOutliveServe` (the late allow of an abandoned decision is refused, `RefusedDecisionEnded`, nothing stored) |
| C8 An observer blocks or fails during a state change | yes | `TestC08ServerObserverFailsAfterCommit` (an `OnEvent` that panics or calls `runtime.Goexit` on every event, while two connections each pipeline two stored writes and a read: every request is answered, both writes stored, the read sees the second; failures counted), `TestC08WritePointObserverFails` (`WritePoint` returns the point written and the next works), `TestC01ServerObserverBlocks`, `TestC01WritePointObserverBlocks`. Since v0.16.0 `OnEvent` is delivered from a bounded queue on a goroutine of its own (SUNS-2); until v0.15.0 the C8 tests failed. No event is mandated by SunSpec or Modbus |
| C9 A store commits and then fails | n/a | No store |
| C10 A callback panics or calls `runtime.Goexit` | yes | `TestServerDecisionDoesNotReturn`, `TestWritePointAuthorizeDoesNotReturn`, `TestOnWriteThatDoesNotReturnNormally`; `TestC10FailedDecisionReleasesItsCount` (a decision that panics or calls `runtime.Goexit` releases its count). No lock is held across a callback. `OnEvent`: `TestC08ServerObserverFailsAfterCommit` (two connections at once), `TestEventLaneObserverFails` (a panic is counted and delivery goes on; after a `runtime.Goexit` a new goroutine delivers the rest, in order, never two at once) |
| C11 Shutdown while a callback is abandoned | yes | `TestL15ServeShutdownCutShort`; `TestC11PendingDecisionsOutliveServe` (`Serve` returns at its bound with the decision running; it stays counted in `PendingDecisions` and against `MaxPendingDecisions` in the next `Serve`; its late allow is refused; once it returns the count is zero and no goroutine is left); `TestC01ServerObserverBlocks` (with `OnEvent` blocked, `Serve` returns nil within its bound, the only goroutine left is the observer's, which `EventStats().Delivering` reports; released, it delivers the queue and the gap, and no goroutine is left). `TestC11AbandonedDecisionLeavesOnlyItsGoroutine` (after a `Serve` that gave up, the callback's goroutine is the only one left: go-modbus keeps none beside it since v1.29.0), `TestEventLaneBlockedObserverIsNotReplaced`. A `Device` has no `Close`: after `WritePoint` returns, the observer's is the only goroutine left (`TestC01WritePointObserverBlocks`) |
| C12 No callback is configured | yes | `TestServerHotPathAllocationBudget`; without `OnEvent` a `Server` holds no queue (`TestServerEventStatsWithoutOnEvent`) |

### Security-event capacity

Review rule OBS-R03 of otfabric/engineering policy 1.11 ([OBSERVABILITY.md](OBSERVABILITY.md#security-event-capacity)):

| Requirement | Server | Client |
|---|---|---|
| Admission and delivery past a blocked ordinary consumer and a flood of ordinary events; an ordinary loss moves only the ordinary count | `TestServerRefusalPastOrdinaryFlood` (stored writes, requests for other units) | `TestWritePointRefusalPastAcknowledgedFlood` |
| Saturation: a flood of security facts is bounded, holds one goroutine, is counted in `SecurityDropped`, and holds up neither requests nor ordinary events | `TestServerEventFlood` | the same lane; `TestEventLaneBlockedObserverIsNotReplaced` |
| Which event takes which lane | `TestServerRefusalPastOrdinaryFlood`, `TestServerOtherUnitsLeaveTheReserve` | `TestWriteEventSecurityRelevant` |
| Shutdown with an observer blocked | `TestC01ServerObserverBlocks` | `TestC01WritePointObserverBlocks` (a `Device` has no `Close`) |

Each of the tests of the first two rows fails with the shared queue of v0.20.0.

## Budgets and boundaries

| What | Test |
|---|---|
| Memory `DecodeModel` and `Values` take per register, every registry model, the heaviest ones at the longest length a device can announce, also with register patterns chosen per point type | `TestDecodeModelAllocationBudget`, `TestDecodeModelAllocationBudgetByType` |
| A count that announces more instances than any model holds costs what the registers hold | `TestDecodeCountAllocationBudget`, `TestDecodeCountBeyondAnInt32`, `TestCountValueBounds` |
| Memory `devicefile.Parse` and `File.Server` take for a file of `MaxFileSize` | `TestFileAllocationBudget` (package `devicefile`): empty group instances, group instances and models with an empty `"points"`, and point-value lists of 65535 numbers, strings and objects. Under the race detector the files are an eighth of that size, since parsing it takes ten times as long there; the budget is per byte |
| Point-value lists and objects of a device file (65535 entries read, 65536 refused, at any depth) | `TestPointValueListLimit` (package `devicefile`) |
| Group instances and nesting of a device file | `TestServerModelsInstanceLimit` (65534, 65535, 65536, 65537 instances), `TestServerModelsGroupsFollowTheSchema` |
| Schema lengths, offsets and sizes up to `math.MaxInt` and across `math.MaxInt32` | `TestSchemaPointBounds`, `TestSchemaGroupLengthBounds` |
| The scale factor a write needs: -11, -10, 10, 11, not implemented | `TestWritePointScaleFactor` |

The figures behind the budgets are in [LIMITATIONS.md](LIMITATIONS.md#memory). The budgets are for 64-bit platforms and hold with the race detector, which adds about a third.

Goroutine leaks are found by comparing the goroutines with those that existed before the test, one by one (`leakCheck` in `chaos_test.go`), not by counting them.

## Environment variables

| Variable | Effect |
|---|---|
| `SUNSPEC_CHAOS_SEED` | Replays one seed (a failing run logs it): `SUNSPEC_CHAOS_SEED=<seed> go test -race -run <Test> .` |
| `SUNSPEC_CHAOS_DURATION`, `SUNSPEC_STRESS_DURATION` | Soak mode of the chaos and stress tests (`make soak` sets them) |

## Coverage

`make coverage` writes `coverage.out` and `coverage.txt` over `./...`. `make coverage-check` fails below `COVERAGE_MIN` (90), the same minimum as `coverage-min` in `.github/workflows/ci.yml`. No package is excluded.

## Fuzz regressions

`make fuzz` discovers the targets: `FuzzDecodeModel`, `FuzzDiscover` (discovery and reads of arbitrary registers behind the marker, over loopback TCP), `FuzzServerRequest` (arbitrary holding register requests to a `Server`), `FuzzWritePoint` (`WritePoint` of arbitrary names and values over loopback TCP: documented errors only, a refused write changes nothing, an accepted one only the point's registers) and `FuzzParse` and `FuzzPointsUnmarshal` (`Points.UnmarshalJSON` against `encoding/json` with `UseNumber`) in package `devicefile`. A failing input is written to `testdata/fuzz/<target>/` of the package. Commit it with the fix: `go test` replays it from then on.

## When CI runs

| Event | Workflow | What runs |
|---|---|---|
| Pull request | `pr.yml` | `docs.yml` (docsync, otfabric-policy) always; `ci.yml`, `interop.yml` unless every changed file is documentation; then `OT Fabric Required Checks` |
| Push to a branch | none | nothing; dispatch `ci.yml`, `interop.yml` to test a branch without a pull request |
| Push to `main` | `docs.yml` | the light checks; the merged commit was tested as the pull request's merge commit |
| Schedule | `interop.yml`, `models-check.yml`, `nightly.yml` | the scheduled runs, on `main`: interop daily, model drift weekly, and every night each fuzz target for 5 minutes (a failing input is uploaded as an artifact) and the tests as 386 binaries |
| Release | `release.yml` | the release workflow tests the release commit again |

Documentation means an added or modified `*.md` file outside `.github/`, `testdata/` and `vendor/`, other than `AGENTS.md` and `CLAUDE.md`, and other than `API.md`, which code reads. A deleted or renamed document, or any other file, runs everything. `OT Fabric Required Checks` fails unless every job that applies succeeded; its summary lists them.
