# Limitations

What go-sunspec does not do, and what has not been verified. For the API contract see [API.md](API.md), for errors [ERRORS.md](ERRORS.md).

## Certification and verification

- **Nothing is certified.** go-sunspec has not been certified by the SunSpec Alliance or anyone else, and no conformance claim is made.
- **Two independent implementations are in the test suite, on a limited set of models.** pysunspec2 and cB-Sigma's sunspec and sunspec-sim cover models 1, 101, 103, 111, 120, 123, 160, 701, 702, 704 and 705 ([INTEROPERABILITY.md](INTEROPERABILITY.md)). The other tests read the library's own `Server` and the [`testutil`](testutil/) fixture. Encoder and decoder share the same schemas, so a misreading of any other model definition would not show up in a round trip. No real device has been tested.
- **No device-compatibility list exists.** CI uses no hardware. Which vendors and firmware versions work is not recorded here.
- **Fuzzing is short on a pull request.** CI runs each fuzz target for 10 seconds there; the nightly workflow runs each for 5 minutes. `make soak` is run by hand.
- CI runs on Linux only (`ubuntu-latest`): amd64, and in the nightly workflow the tests as 386 binaries, where an `int` has 32 bits. No other platform is tested.
- **Which edition and clause of the SunSpec specification each rule follows is not recorded**: [SPECIFICATIONS.md](SPECIFICATIONS.md) maps the rules to the model definitions and to pysunspec2, and says where no source was identified.

## Models

- The registry holds the 112 models of a snapshot of [sunspec/models](https://github.com/sunspec/models); the commit, the date and the checksums are in [models/README.md](models/README.md). A weekly workflow reports upstream changes, against the branch `master`; it changes nothing by itself.
- Models without a schema, vendor models among them, are discovered and returned as raw registers: `ReadModel` adds a warning, `ReadPoint` finds no point.
- Points are decoded and scaled, not interpreted. The library does not check that values are plausible or judge what an enum or bitfield means beyond its symbol name.

## Reading

- The client reads with function codes 03 and 04 only, except `WritePoint`, which writes one `RW` point with FC 16 (a point of a group, named by its point path, since v0.19.0). It does not write several points in one request, or with FC 06. Between its read of the scale factor and the write the device may change it. An engineering value is not written while the device reports the point's scale factor as not implemented or outside -10..10 (`ErrPointNotWritable`): only the point's registers, as `[]uint16`, can be written then.
- **A model read is not atomic across requests.** Modbus allows 125 registers per request, so a longer model takes several, and a device can change between them. `ReadModel` compares the ID and length registers with discovery, not the data.
- `DecodeModel` does no such comparison: it uses the schema it is given, whatever the ID and length registers say.
- `ReadPoint` returns the first point of that name, so for a repeating group the one of the first instance.
- A point whose scale factor is missing, not implemented or outside -10..10 stays unscaled (`ScaledValue` is nil; out of range also adds a warning).
- String points are returned byte for byte as the device sends them, after trimming trailing NULs and spaces: control and escape characters and invalid UTF-8 are not removed. Escape them before showing them on a terminal. `devicefile.Capture` and `FromDecoded` describe a model with a string point that is not valid UTF-8 by its registers, since JSON cannot hold such a string. A group that does not fit the registers, or registers left over, is a warning, not an error.
- There is no polling, subscription or caching: every read goes to the device. Timing is that of the Modbus client and the device; nothing here is real-time.
- Transport, retries, logging, metrics and connection lifecycle belong to the injected `*modbus.Client`.
- `Device.WriteOptions.Authorize` decides `WritePoint`, the only write; the reads have no decision point of their own, since they change nothing (go-modbus's `AllowedFunctionCodes` and dialer decide what and where the client reads). `WritePoint`'s read-back returns what the device reports; it does not compare it with what was written. `DecodedModel.Warnings` are text: the decoder's notes about a model (a group that does not fit, registers left over, a scale factor out of range) have no typed counterpart beyond the points themselves (`ScaledValue` nil, `SFRawValue`).

## Serving

- `Server` holds registers. It models no device behaviour: an accepted write is stored as it is, and acting on it is up to `ServerOptions.OnWrite`.
- Function codes 6 and 16 write; 22 and 23 are not supported. Coils and discrete inputs do not exist. Writes must cover whole `RW` points of a model served from values.
- A client that needs several requests for a model of more than 125 registers can see different updates in them.
- `ServerOptions.OnWrite` judges a write before it takes effect, without the `Server`'s lock held. When the model changes while it runs, the write is refused with exception 4: `OnWrite` has then seen a write that did not take effect, and is not told. An `OnWrite` that acts on what it sees (forwards it, records it) has to allow for that.
- The function given to `Update` can be called more than once for one update, so it cannot count calls or do something that must happen once. After `MaxUpdateAttempts` (16) calls that each saw the model change, `Update` gives up with `ErrContended` (since v0.15.0).
- `Serve` gives connections five seconds to end when its context is done. A request still being served then (an `OnWrite` that does not return) is not waited for: `Serve` returns an error matching `context.DeadlineExceeded`, and that request's goroutine ends when the callback returns. Each `Serve` builds a new go-modbus server whose `MaxClients` counts its own connections only; such a callback counts in `Server.PendingDecisions` until it returns, and `ServerOptions.MaxPendingDecisions` bounds those calls across `Serve` calls (since v0.15.0; no bound by default).
- `ServerOptions.OnWrite` and `OnRead` end as go-modbus's own `ServerConfig.Authorizer` ends: with the server's stop and with `CloseConnection` of the connection (`modbus.DecisionEnded`), not with a client that leaves. A write whose client left while `OnWrite` ran is stored when `OnWrite` allows it, although no answer reaches the client (since v0.14.0, on go-modbus v1.25.0; v0.13.0 could not tell a client that left from a stop, and refused it). An `OnWrite` that must not store a write nobody waits for checks `context.Cause(ctx)` against `modbus.ErrConnectionEnded` itself.
- `ServerEvent` (and `ServerRead`, `ServerWrite`) carry go-modbus's `ConnectionID` and `RequestSeq` since v0.14.0. A `Server` called directly, not behind a go-modbus server, gets the identifiers its caller puts in the request, zero when it puts none.
- `ServerOptions.OnEvent` and `WriteOptions.OnEvent` are best-effort (since v0.16.0): a full queue drops events and counts them (`EventStats`, and a `ServerEventsDropped` or `WriteEventsDropped` in the stream). A client that floods a `Server` with refused requests can make an `OnEvent` slower than that miss events; a quarter of the queue is kept for the reports of stored writes, which refusals cannot take, but a flood of stored writes can overflow it. An `OnEvent` that never returns keeps one goroutine, which is not replaced.
- Requests the `Server` serves are not reported to `ServerOptions.OnEvent`, only refusals and stored writes; go-modbus reports every request. Requests the `Server` never sees (coils, discrete inputs, function codes 22, 23 and others, which go-modbus or the `Server` refuse with exception 1, and what go-modbus's `Authorizer` refuses) are go-modbus's to report.
- Decisions grant one request. There is no decision point for a connection at the SunSpec layer: that is go-modbus's (`ServerConfig.AllowClient`, `ConnectionAuthorizer`, and `CloseConnection` on the `modbus.Server`).
- Modbus has no authentication of its own: see [SECURITY.md](SECURITY.md).

## Inherited from go-modbus

go-sunspec runs on go-modbus v1.28.0, whose own policy 1.8 review (otfabric/engineering `audit/reviews/policy-1.8/go-modbus.md`) still lists three open findings. They reach go-sunspec through the go-modbus client and server it is given, and keep its policy pin at 1.7 until go-modbus closes them:

- **MB-3, the client.** The client's callbacks and its logger run while a request holds the client's turn: `Config.Logger`, connection metrics, `RetryPolicy` and its observers, and a redialling `Dialer`. One that blocks holds every other request of that client until each request's context ends. This reaches `Detect`, `Discover`, `ReadModels`, `Device.WritePoint` and `devicefile.Capture` when the caller's client sets any of them. `WriteOptions.Authorize` and `OnEvent` run outside the turn.
- **MB-4, `Serve`.** `Serve` returns at its five-second bound with an `OnWrite` or `OnRead` still running. go-modbus then keeps a goroutine of its own beside the callback's until the callback returns: the one its `Shutdown` started to wait for the connection goroutines (go-modbus v1.28.0 `server.go:841`). The callback stays counted in `PendingDecisions`.
- **MB-7, tests.** go-modbus has no tests for its connection goroutine against the C rows. go-sunspec's tests of `OnWrite` and `OnRead` (TESTING.md, Callback isolation) cover the behaviour a `Server` relies on, through a real go-modbus server.

## Memory

Figures for 64-bit platforms, measured with `runtime.MemStats` around one call; the tests named pin a budget above them.

- **Decoding costs far more memory than the registers.** A decoded point carries its name, type, units and values, so `DecodeModel` allocates up to about 925 bytes for each register it decodes, and `DecodedModel.Values` up to about 410 more. Registers after the last group of a model are not decoded and cost nothing. The worst case for one model is a model with a repeating group at the longest length a device can announce, 65535 data registers (128 KiB on the wire), with every scale factor out of range, which adds a warning for each point:

  | Model | `DecodeModel` | `Values` |
  |---|---|---|
  | 64410, the highest | 60.5 MB | 5.3 MB |
  | 135 to 144, for example 144 | 49.6 MB | 6.2 MB |
  | 705 (nested curves) | 48.3 MB | 13.1 MB |
  | 160 | 25.5 MB | 3.6 MB |
  | 3, 303, 806 | 21 to 23 MB | 26 to 27 MB (303: 26.9 MB, the highest) |
  | Models without a repeating group (1, 101, 103, 120, 123, 701, …) | under 0.1 MB | under 0.1 MB |

  A device map has at most 65536 registers in all, so these are also the bounds for `ReadAll` of one device. What a device announces beyond the registers it has costs nothing: a count point of 65535, or a 32-bit one of 4294967294, decodes the instances the registers hold. `TestDecodeModelAllocationBudget` and `TestDecodeCountAllocationBudget` allow 2048 bytes per register for `DecodeModel` and 768 for `Values`.
- **A device file takes up to about 30 times its size to parse.** `devicefile.Parse` and `File.Server` together allocate up to about 30 times the file's size. Empty group instances are the costliest shape: a file of the maximum size (16 MiB) that holds nothing else allocates about 490 MB. Peak live memory is about 20 to 23 times the file's size, up to about 375 MB at 16 MiB, for point values that are lists of objects. `File.ServerModels` and `File.Server` add little to that: they convert the groups along the model's schema, refuse a nested group the schema does not have before converting its instances, and stop at 65535 group instances per model. A point-value list or object of more than 65535 entries is refused by `Parse` before its elements are decoded. `TestFileAllocationBudget` allows 40 bytes per byte of file for `Parse` and `File.Server` together, for group instances with and without an empty `"points"`, models with an empty `"points"`, and lists at the 65535-value limit of numbers, strings and objects. A file that gives every register of a whole device map is well under 1 MiB, and `MaxFileSize` is 16 MiB: on a host with little memory, check the size of a file from a source you do not trust before `Load`.

## Device files

- `devicefile.Load` reads regular files of up to 16 MiB (`MaxFileSize`). The check that the path is a regular file is made before it is opened and is not atomic with the open: a path swapped for a named pipe in between can block the open. Whatever is opened, no more than 16 MiB and one byte is read.
- `Capture` and `FromDecoded` without `raw` give a file that decodes the same as the device, not one identical register for register: the space padding of strings and the registers of points that are not implemented may differ. With `raw` the registers are identical. A model read with no data registers is written as `"registers": []`, which `File.Server` refuses with `ErrModelLayout`.
- `File.WriteFile` replaces the file by a rename. The new file has mode 0600 and a new inode: other links to the old file keep the old content, and owner, mode and extended attributes of the old file are not carried over. The directory is not synced after the rename, so after a power loss the rename can be lost (the old file is then intact). A temporary file `.<name>.tmp*` can be left behind only when the process dies between creating and renaming it.
