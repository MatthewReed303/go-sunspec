# Security Policy

## Reporting a Vulnerability

The `sunspecctl` command-line tool has its own repository and policy: [otfabric/sunspecctl](https://github.com/otfabric/sunspecctl/blob/main/SECURITY.md).

If you discover a security vulnerability in `go-sunspec`, please report it responsibly.

**Do not open a public GitHub issue for security vulnerabilities.**

Instead, please email **security@otfabric.io**, or open a private advisory on GitHub (the [Security](https://github.com/otfabric/go-sunspec/security) tab → **Advisories** → **Report a vulnerability**), with:

- A description of the vulnerability
- Steps to reproduce the issue, ideally a minimal program or test
- The affected version(s)
- Any potential impact you've identified

We will acknowledge your report within 48 hours and aim to provide a fix or mitigation within 7 days for critical issues.

## Supported Versions

| Version | Supported |
|---------|-----------|
| Latest release | Yes |
| Older releases | Best effort |

## Security Considerations

### SunSpec Modbus Has No Built-In Security

SunSpec devices are read and served over Modbus, which carries no authentication and no encryption on TCP, UDP, RTU or ASCII: anyone who can reach a device can read and write it, and anyone on the path can read or alter the traffic.

- **Use this library only on devices and networks you own or are authorized to access**
- **Keep Modbus traffic on isolated, trusted networks**; never expose port 502 of an inverter, meter or battery to the Internet
- Across untrusted networks, use Modbus over TLS (`tcp+tls://`, supported by go-modbus) where the device supports it, or a VPN or secured gateway

### Data Read From Devices Is Untrusted Input

- Model IDs, lengths, strings and values come from the device. The library bounds discovery (`MaxModels`, `MaxAddressSpan`) and validates lengths before decoding, but your application should still treat decoded values as untrusted: validate ranges before using them for control decisions, and escape strings (manufacturer, model, serial number) before putting them in HTML, SQL or shell commands
- Decoded data can contain serial numbers, network addresses and production figures; treat them as sensitive operational data when storing or sharing them

### Reading Devices

As a client this package reads and decodes, and writes only when the caller calls `Device.WritePoint`: one `RW` point per call, with FC 16. `WritePoint` sends an engineering value only when the device reports the point's scale factor as a usable value (implemented, within -10..10); otherwise it refuses the value before anything is sent, since it cannot be converted to what the device stores. Everything else sends Modbus function codes 03 and 04 only. To make reading only a property of the connection, create the client with `modbus.Config.AllowedFunctionCodes: sunspec.ReadFunctionCodes()`: it then refuses every other function code, `WritePoint`'s included, before anything is sent. DER controls change the behaviour of physical equipment connected to the grid: write them only where you mean to. To restrict what a component writes by model and point (only `WMaxLimPct` of model 123, say, or nothing in a dry run), set `Device.WriteOptions.Authorize`: `WritePoint` asks it with the encoded write immediately before sending and sends nothing when it refuses, panics or allows after the call's context ended (`ErrWriteRefused`). It is supplemental to `AllowedFunctionCodes`, which decides by function code. `Device.WriteOptions.OnEvent` reports each write as not sent, acknowledged or failed.

The client's identity and its view of the device are go-modbus's: the unit ID it addresses, the TCP peer it dialled, and on `tcp+tls://` the server certificate go-modbus verifies (`modbus.Config`, including `ConfigureTLS`). This package takes the client as it is configured and adds nothing to it. What it does not trust from the device is listed under the previous heading; discovery's notes are typed in `DiscoveryResult.Anomalies`.

### Serving Devices

A `Server` answers every client that reaches it: Modbus has no authentication, so whoever can connect can read all of its registers and write its writable points.

- **Choose the listen address deliberately.** `tcp://127.0.0.1:1502` is reachable from the same host only; `tcp://0.0.0.0:...` from every network the host is on. Never expose a served device to the Internet
- **Writes come from untrusted clients.** The `Server` accepts any register value for a writable point; it checks which registers may be written, not what is written. When a written value drives anything real, validate it in `ServerOptions.OnWrite` (range, plausibility, which client) and refuse what you do not accept. What `OnWrite` changes in the `ServerWrite` it is given is not stored: the device holds what the client wrote, or nothing of the write. `ServerWrite.ClientAddr` is what the transport reports, not an authenticated identity
- **Two layers decide.** go-modbus decides connections (`ServerConfig.AllowClient`, `ConnectionAuthorizer`) and Modbus requests by function code, unit ID, register range and client role (`ServerConfig.Authorizer`), before the `Server` is called; `Serve` and `modbus.NewServer` take the whole `modbus.ServerConfig`. The `Server` decides what only it knows, the SunSpec meaning of the registers: `ServerOptions.OnWrite` for writes (the controls of models 123, 704 and 705, curves, `WMaxLimPct`, `Conn`, storage charge and discharge, scale factors that are `RW`) and `ServerOptions.OnRead` for reads (the common model 1 among them). Its own checks come first: a write of a read-only point, a count point, a header or part of a point is refused with exception 2 before either is asked. Both are supplemental and grant one request. A decision that returns an error refuses with that exception (`modbus.ErrIllegalDataValue` for a value out of range); one that panics, calls `runtime.Goexit`, or returns nil after the server stopped or the connection was closed (`modbus.DecisionEnded`, as go-modbus's own `Authorizer` ends) refuses too, and nothing of the request takes effect; a client that left does not end a decision (since v0.14.0). While a decision runs, the client keeps its connection, its `MaxClients` slot and the requests it sent after this one; on `udp://` and `rtuoverudp://` it holds one of the 16 goroutines that serve every client, and on a serial line the only one. Nothing stops a decision that ignores its context, but `MaxPendingDecisions` (10 by default since v0.21.0) bounds how many run. API.md has the full contract
- **Identity.** `ServerWrite.ClientAddr` and `ServerRead.ClientAddr` are what the transport reports, a network address (the device path on a serial line), not an authenticated identity. On `udp://` and `rtuoverudp://` (go-modbus v1.35.0) it is the source address of a datagram, which anyone can forge; see go-modbus SECURITY.md before serving those. `ClientRole` (since v0.13.0) is the role of the client certificate go-modbus verified on `tcp+tls://`; it is empty on `tcp://`
- **Facts.** `ServerOptions.OnEvent` reports every write stored and every read or write refused, with the reason, the client, the models and the points: what an audit or detection needs without parsing logs. "Applied" means stored in the served registers, not answered: the answer is go-modbus's to write. Since v0.16.0 delivery is asynchronous and best-effort, from bounded queues ([OBSERVABILITY.md](OBSERVABILITY.md#delivery)), and peers can flood them: every refused request is an event, so a client that sends refused requests faster than `OnEvent` returns fills the queue of the refusals, and refusals are dropped. Nothing else is held up, and every loss is counted (`Server.EventStats`, `SecurityDropped` for refusals) and told in the stream (`ServerEventsDropped`). Refusals and stored writes have a queue and a goroutine each (since v0.21.0), so neither crowds out nor delays the other; a flood of writes that are stored can overflow theirs, and `DroppedWrites` counts it. `OnEvent` is a monitoring feed, not the system of record: to keep a durable record of every write before it takes effect, write it in `OnWrite`, which sees every write synchronously, and refuse when writing fails
- **Use TLS with client certificates** (`tcp+tls://`, configured on `modbus.ServerConfig`) when clients connect across a network you do not control, and limit `MaxClients` and the idle `Timeout` there
- A simulator that mimics a real device mimics its identity too: do not put one on a production network where a controller could mistake it for the equipment

### Model Definitions

The model definitions compiled into the registry come from the official [sunspec/models](https://github.com/sunspec/models) repository and are reviewed as a diff when they are updated. They determine how registers are interpreted, so only take them from that source. The upstream commit and the SHA-256 of every file are recorded ([models/README.md](models/README.md)), and CI checks `models/` against them (`make models-verify`).

### Device Files

A device file is input like any other: `devicefile.Load` reads at most 16 MiB, and the memory `Parse` and `File.Server` take is bounded by a multiple of the file's size ([LIMITATIONS.md](LIMITATIONS.md#memory)). Load files from sources you trust on hosts with little memory.

### Dependencies

`make check` runs `govulncheck`. Vulnerabilities reported in the Go standard library are fixed by building with a patched Go release.
