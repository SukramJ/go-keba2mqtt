# evcc

go-keba2mqtt exposes the **shared evcc profile** — one MQTT surface that
go-keba2mqtt, [go-mtec2mqtt](https://github.com/SukramJ/go-mtec2mqtt) and
[go-zendure2mqtt](https://github.com/SukramJ/go-zendure2mqtt) implement
identically, so an `evcc.yaml` reads the same for every device. evcc drives
the wallbox as a `custom` charger over MQTT, and the bridge remains the
wallbox's only Modbus client, so the P40's request intervals hold.

Enable it with `EVCC_ENABLE: true` (env `KEBA_EVCC_ENABLE`, add-on option
`evcc_enable`).

## Topics

```
<name>/status/<serial>/evcc/<key>    {"val": …, "ts": …, "lc": …}   retained
<name>/set/<serial>/evcc/<key>       plain value (or {"val": …})
```

`<name>` is `MQTT_TOPIC` (`keba`), `<serial>` the wallbox serial number (in
the log at start-up, `coordinator.static_initialised serial=…`, and on the
Home Assistant device page). evcc reads every status value with `jq: .val`.

| Status key | Unit | Meaning |
| --- | --- | --- |
| `status` | — | `A` no vehicle (also while the wallbox starts up) · `B` connected · `C` charging · `E` error |
| `enabled` | bool | a charging current is set (register 1100 > 0) |
| `maxcurrent` | A | the current limit the wallbox reports |
| `phases` | 1 / 3 | phases in use (evcc `getphases`) |
| `power` | W | active power, positive while charging |
| `energy` | kWh | total meter reading |
| `current_l1..l3` | A | phase currents |
| `voltage_l1..l3` | V | phase voltages |
| `identify` | — | RFID UID, only with `RFID_ENABLE` |

| Command key | Payload | Effect |
| --- | --- | --- |
| `enable` | `true` / `false` | `false` sets the charging current to 0 (suspends); `true` restores the last `maxcurrent` |
| `maxcurrent` | integer A | 6–32; remembered while disabled, written while enabled |
| `maxcurrentmillis` | float A | as `maxcurrent`, with decimals |
| `phases1p3p` | `1` / `3` | switches phases; sets the phase switching source to *Modbus TCP* first when needed |

evcc reads `E` as an error on every cycle, so an error on the wallbox
shows up in evcc. A wallbox that is starting up is reported as `A`, not
`F`: evcc would treat `F` as an error too, and a wallbox reboot is none.

The bridge writes only what changes: a command that matches what the wallbox
already reports costs nothing, except for a stop, which is always written.
Commands that arrive faster than the wallbox's 5-second write interval are
coalesced so that only the latest one is written. A charging current of 0 set
in Home Assistant or the web UI stays in force until evcc sends `enable` or a
current is set there again; a `maxcurrent` meanwhile is only remembered.

## evcc.yaml

Replace `18416854` with your wallbox serial and `keba` with your
`MQTT_TOPIC` if you changed it. Checked against evcc 0.321.

```yaml
mqtt:
  broker: localhost:1883
  topic: evcc

chargers:
  - name: keba_p40
    type: custom
    status:
      source: mqtt
      topic: keba/status/18416854/evcc/status
      jq: .val
    enabled:
      source: mqtt
      topic: keba/status/18416854/evcc/enabled
      jq: .val
    enable:
      source: mqtt
      topic: keba/set/18416854/evcc/enable
    maxcurrent:
      source: mqtt
      topic: keba/set/18416854/evcc/maxcurrent
    maxcurrentmillis:
      source: watchdog # repeats the current, see Failsafe below
      timeout: 60s
      set:
        source: mqtt
        topic: keba/set/18416854/evcc/maxcurrentmillis
    phases1p3p:
      source: mqtt
      topic: keba/set/18416854/evcc/phases1p3p
    getphases:
      source: mqtt
      topic: keba/status/18416854/evcc/phases
      jq: .val
    tos: true # required by evcc with phases1p3p, see below
    power:
      source: mqtt
      topic: keba/status/18416854/evcc/power
      jq: .val
    energy:
      source: mqtt
      topic: keba/status/18416854/evcc/energy
      jq: .val
    currents:
      - source: mqtt
        topic: keba/status/18416854/evcc/current_l1
        jq: .val
      - source: mqtt
        topic: keba/status/18416854/evcc/current_l2
        jq: .val
      - source: mqtt
        topic: keba/status/18416854/evcc/current_l3
        jq: .val
    voltages:
      - source: mqtt
        topic: keba/status/18416854/evcc/voltage_l1
        jq: .val
      - source: mqtt
        topic: keba/status/18416854/evcc/voltage_l2
        jq: .val
      - source: mqtt
        topic: keba/status/18416854/evcc/voltage_l3
        jq: .val
    # Only with RFID_ENABLE: true
    identify:
      source: mqtt
      topic: keba/status/18416854/evcc/identify
      jq: .val

loadpoints:
  - title: Garage
    charger: keba_p40
    mode: pv
```

evcc refuses to start with `phases1p3p` unless `tos: true` is set: it no
longer stops charging around a phase switch and leaves that to the charger.
The P40 does it itself: a phase switch during a charging session suspends
it, switches and lets it continue (KEBA guide V1.03 §4.6), so `tos: true` is
safe here. `getphases` lets evcc read the phases really in use, also after a
restart of evcc.

Leave out `phases1p3p`, `getphases` and `tos` if your P40 has no phase
switching (product feature "3/1-phase switching"; the bridge publishes the
decoded feature list as the `model` value).

## Freshness and failure

- The snippet sets no `timeout`: the bridge publishes a value only when it
  changes, so a steady value (no vehicle, 0 W for hours) would look outdated
  to evcc and fail the charger. Availability is `keba/connected` instead:
  `2` while the bridge reaches the wallbox, `1` when it does not, `0` when
  the bridge is down.

## Failsafe

The wallbox's **EMS failsafe** (registers 1600/1602, *Failsafe current* and
*Failsafe timeout* in Home Assistant) applies a fallback current when no
Modbus command arrives within the timeout. The bridge skips unchanged writes,
so set `FAILSAFE_KEEPALIVE` below the wallbox's failsafe timeout: the bridge
then re-writes the last commanded current periodically.

A stop (0 A) is repeated without a limit, until a new current is commanded. The
keepalive of a current above 0 ends when no command has arrived for
`FAILSAFE_KEEPALIVE_MAX_AGE` (default `600` seconds; add-on option
`failsafe_keepalive_max_age`). The failsafe then engages one failsafe timeout
later, so an evcc that stopped does not keep the wallbox at its last current.
Every accepted command renews the keepalive, an unchanged one too; after it
has ended, the next charging current starts it again.

The bridge keeps the current it repeats in memory only. **After a restart of
the bridge nothing is repeated, a stop neither, until a command comes**; the
failsafe then engages after its timeout. Set the failsafe current to 0 if the
wallbox must not charge without a controller.

evcc sends a current only when it changes, so **a steady charge needs the
`watchdog`** in the snippet above: it repeats the current every half `timeout`,
here every 30 seconds, for as long as evcc runs. An unchanged repeat costs the
wallbox nothing. Wrap `maxcurrentmillis`, the setter evcc uses when both are
there; without it, wrap `maxcurrent`. `enable` needs no watchdog: the repeated
current does not start a wallbox that evcc or Home Assistant stopped. Set
`FAILSAFE_KEEPALIVE_MAX_AGE` to at least twice the watchdog's `timeout`.

- Without the `watchdog`, a charge at a steady current drops to the failsafe
  current after the maximum age.
- A stop stays in force while evcc is down, and while a restarted evcc is
  silent until it next starts a charge.
- A stop that could not be written, because the wallbox was away, is written once
  when it answers again, unless charging was started in between.
- A current above 0 set by hand in Home Assistant or the web UI is one command. Repeat
  it with an automation, or set `FAILSAFE_KEEPALIVE_MAX_AGE: 0`: the keepalive
  then has no limit, and the failsafe engages only when the bridge stops.

## The shared profile

The same contract holds for all three bridges (go-mtec2mqtt,
go-zendure2mqtt): the `evcc` item group, evcc's units and signs (power
positive = import / production / discharge / consumption; `energy` the
imported / produced / discharged / charged meter reading, `returnenergy`
the exported or charged one where a meter has it), `EVCC_ENABLE` off by
default, idempotent commands, and a `docs/evcc.md` whose snippet is
checked against the topics the bridge really publishes
(`internal/evcc/docs_test.go`). Devices with several roles nest them one
level deeper (`evcc/grid/power`, `evcc/battery/soc`); a wallbox has one role
and publishes directly under `evcc/`.
