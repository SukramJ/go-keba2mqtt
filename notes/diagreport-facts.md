# Diagnostic reports — the signals (fact note)

What this bridge can see when something fails, read from its own code and
go-modbus v0.4.0 (2026-12-19); every code in `internal/diag/catalog.go`
rests on one row here. "The guide" is KEBA's *Modbus TCP Programmers Guide*
V1.03.

## Operations and their signals

| Operation | Where | Signal | Code |
| --- | --- | --- | --- |
| config load | `loadConfig` (`cmd/keba2mqtt/main.go`) | `*config.ValidationError{Issues}` | `config-invalid` (evidence: one issue each) |
| broker TLS | `cfg.MQTTTLSConfig` (`main.go`) | `MQTT_TLS_CA: …` wrapping go-mqtt `ErrInvalidCAFile` | `mqtt-tls` (step `mqtt-tls`) |
| broker | `startMQTT` (`main.go`) | retries 1 s → 30 s until the context ends; the **first** failure ends the start report (`*mqtt.ReasonError`, dial error) | `mqtt-auth-refused`, `mqtt-unreachable`, `mqtt-tls` (shared) |
| first connect | `Run` → `retryWithBackoff` (`internal/coordinator/coordinator.go`) | go-modbus `modbus: dial <addr>: …` (`dialError`), refused, DNS, dial timeout | `modbus-unreachable` (step `modbus-connect`; the first failure ends the start report, the retries go on) |
| identity read | `waitForStatic` (`coordinator.go`) → `ReadItems` of the static group | go-modbus `ErrUnitMismatch` (`client.go`), `os.ErrDeadlineExceeded` from the socket deadline (`failLocked`), `*protocol.ExceptionError` (a gateway answers 0x0A/0x0B for a unit it does not reach) | by the error, **overridden to `modbus-unit-mismatch` when the unit-id probe found another unit** (step `static-read`) |
| polls | `pollGroup` (`internal/coordinator/poll.go`) | `keba.Reading.Errs` per register (`ReadItems`, `internal/keba/device.go`), now also `Reading.Failed` by address; unmapped enum codes and cancellation excluded | a connection report per group after **two** failed reads in a row (`pollFailAfter`): go-modbus does not retry, one lost answer poisons the socket and the watchdog reconnects within 5 s, so a single failed poll is ordinary noise; codes by the error: `modbus-timeout`, `modbus-unreachable` (`ErrNotConnected`, EOF, reset), `modbus-unit-mismatch`, `modbus-bad-response` (`ErrTIDMismatch`, `ErrCountMismatch`, `ErrEchoMismatch`), `modbus-exception-illegal-address` (exception 0x02), `modbus-exception` (others) |
| reconnect | `modbusWatchdog` (`coordinator.go`) | `Device.Connect`'s dial error, every 5 s while down | connection report (step `modbus-connect`, two in a row) → `modbus-unreachable` |
| unmapped value | `logReadErrors` (`poll.go`) | `keba.ErrUnknownCode` (`decode.go`), logged once per item and code | a device profile, trigger `unmapped` → `value-unmapped` |
| unknown product | after the identity read (`coordinator.go`) | product code (register 1016) not a P40 (`DecodeProduct` family ≠ 4) | a device profile, trigger `unknown-model` → `device-unsupported` (go-bridgeui) |
| command parse | `onSet` (`internal/coordinator/write.go`) | `coordinator.set_rejected`: `keba.ErrValue`, `evcc.ErrCommand`, `keba.ErrUnknownItem`, `keba.ErrNotWritable`, `ErrNotReady` (marked `diag.ErrNotReady`), a structured payload | `command-value-invalid`, `command-unroutable`, `wallbox-not-ready` (`*diag.Refusal`; the same topic and error once per 10 min) |
| command queue | `enqueue` (`write.go`) | `coordinator.write_queue_full_dropped_oldest`: 32 targets queued, the oldest dropped | `command-queue-full` |
| command run | `writeWorker` (`write.go`) → `runRetrying` (3 tries for transient errors, `isTransient`) | the last error: `*protocol.ExceptionError` (the wallbox refused the write), timeouts, `ErrNotConnected` | by the error (`modbus-*`); `ErrWriteSuperseded` (coalescing) is no failure |
| readback | `readback` (`internal/coordinator/diag.go`) | the item's read register (5004→1100, 5016→1600, 5018→1602, 5050→1550, 5052→1552), read through the paced device after 1 s; write-only items (5010, 5014, actions) name the last value written | section "Target after the command" |

## Modbus traffic (go-modbus v0.4.0 `Config.Observer`)

`diag.Traffic` keeps the last 256 events of the client (a little over two
minutes at the P40's pacing). A report attaches those of its run as
messages: `read_holding` / `write_single`, `unit <u> register <a> ×<n>`,
the outcome (`ok`, `exception 0x02`, or the code), round trip, transaction
id and whether the frame was sent. go-modbus never puts register values in
an event, in either direction; the bridge leaves out the event's `Addr`
(the configured address, an identifier). Connection events (connected,
connect failed, disconnected) are also logged at debug with
`subject=wallbox`.

## Unit-id probe

go-modbus binds the unit id to the client (`Config.UnitID`), so trying
another one needs a client of its own. `keba.Device` is the only path to
the wallbox (CLAUDE.md), and the probe must not talk to it beside the bridge.
So the probe is `keba.Device.ProbeUnits` (`device.go`): it takes the device's gate
for its whole length, **closes the bridge's own connection**, then for
each candidate dials a client, reads register 1014 (serial number, two
words) once and closes it again, keeping the read interval between them,
and reconnects the bridge's connection at the end. `Device.Connect` now
takes the gate too, so the watchdog cannot reconnect in the middle of a
probe. Candidates: `MODBUS_UNIT_ID`, 255 (factory, guide §2), 1, 0.

When it runs:

- **at the start**, once, when the first identity read fails with an
  answer for another unit, a gateway exception 0x0A/0x0B, or no answer
  (`diag.UnitSuspect`) — the bridge has no working data path then anyway;
  its finding `modbus-unit-probe` (`answering`, `configured`,
  `unit_<n>.result`) goes into the start report;
- **at run time** only for `ErrUnitMismatch`, the one definitive sign — a
  timeout during operation is far more often the network, and closing a
  working connection for a probe would cost the polls.

The probe reads only; it never writes.

## What a report never carries

- `MQTT_PASSWORD`, `WEB_PASSWORD` (`diag.Secrets`, added to the redactor
  once the config is read; also masked on the console log now). The keys
  `password`, `mqtt_password`, `web_password`, `token`, `secret` are
  masked by key.
- Never a register value of a write (go-modbus guarantees it for the
  events; the command report names the command as the bridge parsed it —
  `charging_current=16` — and the payload, which are not secret).
- Hashed in the public variant: `MODBUS_IP`, the broker, `MQTT_LOGIN`,
  `WEB_USER`, `DEVICE_NAME`, `MQTT_TOPIC`, the `WEB_ALLOWED_*` and
  `WEB_TRUSTED_PROXIES` entries, the computer's host name and the home
  directory (`diag.Identifiers`; not a name any installation may have, such
  as `mqtt`), also when the configuration is refused
  (`config.ValidationError.Config`); the serial number (also
  in every topic), and the RFID card number (register 1500, when
  `RFID_ENABLE` is on) — the guide calls RFID cards sensitive information.
  Product code, model, firmware and hardware revision stay: they name a
  product, not an installation.

## Log subjects

The coordinator's logger and the Modbus client's carry `subject=wallbox`
(there is one wallbox), so connection, command and device reports find
their records in the capture.

## Device profile and learn recording

`Onboarding.DeviceProfile` lists every register of the catalog (with the
opt-in RFID item), from the last polls, without an extra read: a read
register as `curated` with its items, `unknown` when its value is an enum
code the catalog does not map (`value-unmapped`), `skipped` for the RFID
register while `RFID_ENABLE` is off or a register whose last read failed;
each write register with its range or options and the value last written.
It never reads a register the catalog does not know.

`Onboarding.Watch` follows the polls: a change per item whose value
differs, an event per unmapped code and per failed register. While a
recording runs the config group is polled as often as the now group
(`REFRESH_NOW`); the static group keeps its interval, the device's pacing
stays.

## Storage and install

`KEBA_DATA_DIR` (the add-on's `script/run.sh` sets `/data`) →
`<dir>/diagreports`, else `$XDG_STATE_HOME/keba2mqtt` or
`~/.local/state/keba2mqtt`. The config loader ignores the extra env key.

## Over MQTT

`<name>/maintenance/set/report` cuts the device profile and
`<name>/maintenance/report` carries the head of the newest report
(README.md, "MQTT topics").
