# SunSpec Modbus protocol introduction

For readers who do not know SunSpec yet. It explains the words and the shape
of the protocol that the other documents of `go-sunspec` assume. It does not
replace the SunSpec specifications. If Modbus itself is new to you, read
[go-modbus's introduction](https://github.com/otfabric/go-modbus/blob/main/PROTOCOL.md)
first.

## What it is

Modbus moves numbers and does not say what they mean: every vendor puts the
power of an inverter in another register. SunSpec solves this for solar
inverters, meters, batteries and other distributed energy resources (DER). It
defines blocks of registers with a fixed layout, so that the same program
reads devices of different vendors. The SunSpec Alliance publishes it.

SunSpec is not a protocol of its own: it is an agreement about the content of
Modbus registers. It is one of the protocols that IEEE 1547-2018 names for DER
in North America.

`go-sunspec` reads, writes and serves such devices;
[LIMITATIONS.md](LIMITATIONS.md) lists what it does not do.

## Roles and data model

As in Modbus, the **client** asks and the **device** answers.

A device publishes a chain of **models**. A model is a numbered block for one
purpose:

| Model | Content |
|---|---|
| 1 | common: manufacturer, model, serial number |
| 101 to 103 | inverter: single, split and three phase |
| 201 to 204 | meter |
| 120 to 124 | nameplate, settings, controls, storage |
| 701 and up | the newer DER models for IEEE 1547-2018 |

A model consists of **points**, each with a name, a type and a unit: `W` is
power in watts, `Hz` the frequency.

Many points are integers with a **scale factor** in another point, a power of
ten. `W` = 4215 with `W_SF` = -1 is 421.5 W. A point the device does not have
holds a reserved value, such as `0x8000` for a signed 16-bit integer, which
must not be taken for a measurement.

## On the wire

The registers are holding registers. The map begins with the letters `SunS`,
usually at address 40000, otherwise at 0 or 50000:

```text
40000   "SunS"        two registers, the marker
40002   1, 66         model 1 with a length of 66 registers
40004   ...           its points
40070   103, 50       model 103, 50 registers
40072   ...           its points
40122   0xFFFF, 0     end of the chain
```

| Layer | Role | Package |
|---|---|---|
| Modbus | TCP, serial line, TLS | [go-modbus](https://github.com/otfabric/go-modbus) |
| Models | discovery, points, scale factors, a server | `sunspec` (module root) |
| Definitions | the models of the SunSpec Alliance | `registry` |

## A typical exchange

1. The client reads two registers at 40000 and finds `SunS`.
2. It reads the next two: model 1, length 66. It notes the model and jumps
   over its 66 registers.
3. It repeats this until it finds the model number `0xFFFF`.
4. It reads the registers of model 103 in one or a few requests.
5. It applies the scale factors, leaves out what is not implemented, and has
   power, voltage and energy with their units.
6. To limit the power, it writes `WMaxLimPct` in model 123 and enables the
   limit with `WMaxLim_Ena`.

The chain is read only once; after that the client polls the models it needs.
If there is no `SunS`, SunSpec may be switched off in the device, or the
**unit ID** is wrong.

## Terms

| Term | Meaning |
|---|---|
| DER | distributed energy resource: an inverter, a battery, a meter |
| Model | a numbered block of registers with a fixed layout |
| Point | one value in a model |
| Scale factor, `sunssf` | the power of ten that belongs to an integer point |
| Not implemented | the reserved value of a point the device does not have |
| Repeating block | a part of a model that occurs several times, for example per string |
| End model | model number `0xFFFF`, the end of the chain |
| Unit ID | the Modbus address of the device |

## Security

SunSpec adds none to Modbus: whoever reaches the device can read it, and can
change its power limits if it accepts writes. Modbus over TLS exists and is
rare in such devices. Keep them on a separate network.
[SECURITY.md](SECURITY.md) describes what this library checks.

## What to read next

- [README.md](README.md): install and quick start
- [LIMITATIONS.md](LIMITATIONS.md): what is not implemented
- the [model definitions](https://github.com/sunspec/models), public; the
  specifications are at the [SunSpec Alliance](https://sunspec.org/)
