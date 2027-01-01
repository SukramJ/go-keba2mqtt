# go-keba2mqtt

[![Open your Home Assistant instance and add this add-on repository.](https://my.home-assistant.io/badges/supervisor_add_addon_repository.svg)](https://my.home-assistant.io/redirect/supervisor_add_addon_repository/?repository_url=https%3A%2F%2Fgithub.com%2FSukramJ%2Fgo-keba2mqtt)

A pure-Go bridge between a **KEBA KeContact P40 / P40 Pro** wallbox and an
**MQTT broker**, with **Home Assistant** auto-discovery and an **evcc**
profile. It speaks the wallbox's Modbus TCP interface
(KEBA *Modbus TCP Programmers Guide* V1.03, available from
[keba.com/emobility-downloads](https://www.keba.com/emobility-downloads)), publishes every value
as an [mqtt-smarthome 2.0](https://github.com/mqtt-smarthome/mqtt-smarthome/blob/master/SPEC.md)
status object and writes commands back — charging current, phases, energy
limit, failsafe, unlock, fast charging.

Sibling of [go-mtec2mqtt](https://github.com/SukramJ/go-mtec2mqtt) and
[go-zendure2mqtt](https://github.com/SukramJ/go-zendure2mqtt): same project
setup, same topic convention, same evcc profile, and the Modbus transport
shared through [go-modbus](https://github.com/SukramJ/go-modbus).

## Features

- **Every register of the P40 guide**: charging and cable state, error code,
  power, currents, voltages, power factor, session and total energy, current
  limits, fast charging, phase switching, failsafe settings, serial, product
  features, firmware and hardware revisions — plus the RFID card UID as an
  opt-in.
- **Writes, paced and idempotent**: the P40 takes one request per 0.5 s and
  one write per 5 s. Every caller (polling, Home Assistant, evcc, web UI) goes
  through one gate that enforces both; a command the wallbox already reports
  is not written again (a stop always is), and a burst of commands collapses
  to the last one.
- **Home Assistant discovery** as one retained device document: sensors,
  numbers (current limit, energy limit, failsafe), selects (phases, phase
  switching source), a switch (enable station) and buttons (unlock plug,
  fast charging), German or English names, `unique_id`s keyed on the serial
  so several wallboxes coexist.
- **evcc profile** (opt-in): charger status (A, B, C, E), enable, max current (A and
  mA precision), 1p/3p phase switching and RFID identification under
  `<name>/…/evcc/…` — see [docs/evcc.md](./docs/evcc.md).
- **Failsafe keepalive** (opt-in): re-writes the commanded current so the
  wallbox's EMS failsafe does not engage while a command stands. A stop is
  repeated without a limit; a current above 0 only until no command has arrived
  for `FAILSAFE_KEEPALIVE_MAX_AGE` (10 minutes), so the failsafe engages when
  the controller stops. The controller has to repeat its command, see
  [docs/evcc.md](./docs/evcc.md#failsafe).
- **Firmware quirk handled**: below 1.2.1 the energy registers report Wh
  instead of 0.1 Wh; the bridge reads the firmware and corrects it.
- **Diagnostic web UI** (optional, Home Assistant Ingress-friendly), a
  `keba-util` CLI, a distroless Docker image, a Home Assistant add-on and a
  systemd installer.
- **Pure Go**, `CGO_ENABLED=0`, static binaries.

## Before you start

Modbus TCP is **off by default** on the P40. Enable it in the KEBA
eMobility App (or via OCPP / REST API) and note port (default `502`) and
Unit ID (default `255`). Keep to **one** Modbus client, so
that the request intervals hold and no second one overwrites the current: do
not run an energy manager's own KEBA Modbus driver in parallel — point it at
this bridge's MQTT topics instead.

## Quickstart

### Linux (Ubuntu / Raspberry Pi OS)

Downloads the latest release, verifies its checksum, installs under
`/opt/go-keba2mqtt`, creates a `keba` service user, asks for the wallbox
address, the broker and whether to enable Home Assistant discovery, and
registers a hardened systemd unit:

```bash
curl -sSfL https://raw.githubusercontent.com/SukramJ/go-keba2mqtt/main/script/install.sh | sudo bash
```

```bash
sudo systemctl status go-keba2mqtt
journalctl -u go-keba2mqtt -f
sudo nano /etc/go-keba2mqtt/config.yaml
sudo systemctl restart go-keba2mqtt
```

The unit starts the daemon again after every exit (`Restart=always`) and says
so with `KEBA_SUPERVISED=1`, so that `<name>/maintenance/set/restart` works. A
unit of your own needs both lines (`Environment=KEBA_SUPERVISED=1`); without
the variable the restart command is refused.

To update, run the same command again. The new version is laid out beside the
running one and put in place at the end; when it does not start, the installer
puts the version before it back. That version stays in
`/opt/go-keba2mqtt.bak.<time>`; older ones are removed.

To go back to an older release, name it: `… | sudo bash -s -- 1.2.0`. Keep a
copy of `config.yaml` from before the update for that: an older release refuses
or ignores options it does not know.

### Docker

```bash
docker run -d --restart unless-stopped --name keba2mqtt \
  -v keba2mqtt-data:/data -e KEBA_DATA_DIR=/data \
  -e KEBA_MODBUS_IP=192.168.1.50 \
  -e KEBA_MQTT_SERVER=192.168.1.10 \
  -e KEBA_HASS_ENABLE=true \
  ghcr.io/sukramj/go-keba2mqtt:latest
```

Or mount a config: `-v /path/to/config:/config:ro` with
`/path/to/config/keba2mqtt/config.yaml` (start from
[`config-template.yaml`](./config-template.yaml)).

### Home Assistant add-on

1. **Settings → Apps → Install app → ⋮ → Repositories**, add
   `https://github.com/SukramJ/go-keba2mqtt`.
2. Install **go-keba2mqtt**, set `modbus_ip` (leave `mqtt_server` empty to
   use the Home Assistant broker) and start it.

Details: [`addon/DOCS.md`](./addon/DOCS.md).

### Binary

```bash
make build
./bin/keba2mqtt --config ./config.yaml
```

Without `--config` the daemon looks for `./config.yaml`,
`$XDG_CONFIG_HOME/keba2mqtt/config.yaml` (`%APPDATA%\keba2mqtt\…` on
Windows) and `~/.config/keba2mqtt/config.yaml`, and otherwise runs from
`KEBA_*` environment variables alone.

### CLI

```bash
./bin/keba-util list                          # the catalog: keys, registers, units
./bin/keba-util --host 192.168.1.50 read      # every value
./bin/keba-util read now                      # one group, or individual keys
./bin/keba-util write charging_current 16     # A; 0 suspends
./bin/keba-util write phases "1 phase"
./bin/keba-util raw 1000 1016                 # raw UINT32 registers
```

Stop the daemon first: it and the CLI do not share the request intervals.

## Configuration

[`config-template.yaml`](./config-template.yaml) documents every key; each
can be overridden by `KEBA_<KEY>`.

| Key | Default | |
| --- | --- | --- |
| `MODBUS_IP` | — | wallbox address (**required**) |
| `MODBUS_PORT` / `MODBUS_UNIT_ID` | `502` / `255` | as configured on the wallbox |
| `MODBUS_TIMEOUT` | `5` | seconds per request |
| `MODBUS_READ_INTERVAL` / `MODBUS_WRITE_INTERVAL` | `500` ms / `5` s | request pacing required by the P40 |
| `MQTT_SERVER` | — | broker (**required**) |
| `MQTT_PORT`, `MQTT_LOGIN`, `MQTT_PASSWORD` | `1883` (`8883` with `MQTT_TLS`) | broker connection |
| `MQTT_TLS`, `MQTT_TLS_CA`, `MQTT_TLS_INSECURE` | `false`, `""`, `false` | TLS opt-in; private CA (PEM); skip verification (dangerous, not with `MQTT_TLS_CA`) |
| `MQTT_TOPIC` | `keba` | instance name; one per wallbox |
| `MQTT_MAINTENANCE` / `MQTT_STATS_INTERVAL` | `true` / `60` | mqtt-smarthome maintenance topics |
| `HASS_ENABLE`, `HASS_BASE_TOPIC`, `HASS_BIRTH_GRACETIME` | `false`, `homeassistant`, `15` | discovery |
| `HASS_BIRTH_TOPIC` | `""` (= `homeassistant/status`) | Home Assistant's birth topic; set only if you changed it in HA's MQTT integration (no `+`/`#`) |
| `DEVICE_NAME` | `""` | device name and entity-id seed |
| `REFRESH_NOW` / `REFRESH_CONFIG` / `REFRESH_STATIC` | `10` / `60` / `3600` | poll intervals (s) |
| `RFID_ENABLE` | `false` | publish the RFID card UID |
| `EVCC_ENABLE` | `false` | the evcc profile |
| `FAILSAFE_KEEPALIVE` | `0` | re-write the commanded current every N s |
| `FAILSAFE_KEEPALIVE_MAX_AGE` | `600` | end the keepalive of a current above 0 N s after the last command, an unchanged one included; `0` = no limit. A stop has none |
| `WEB_ENABLE`, `WEB_BIND`, `WEB_USER`, `WEB_PASSWORD` | `false`, `127.0.0.1:8080` | diagnostic web UI |
| `WEB_ALLOWED_HOSTS` | `[]` | names the web UI is opened by, without a port; see *Who may open the web UI* |
| `WEB_TRUSTED_PROXIES` | `[]` | addresses or CIDR prefixes of proxies that sign their users in |
| `WEB_ALLOWED_PEERS` | `[]` (every address) | addresses or CIDR prefixes that may connect |
| `KEBA_SUPERVISED` (env only) | detected (container, Kubernetes) | `1`: the process is started again after an exit, so the MQTT restart command is accepted; `0`: it is refused |
| `DATA_DIR` (env `KEBA_DATA_DIR` only) | XDG state dir | where the diagnostic reports are kept |
| `LANGUAGE` | `en` | `en` or `de` |
| `DEBUG` | `false` | verbose logging |

`MQTT_TLS_CA` is verified at start: a missing or unusable file stops the
daemon with the file named. It is read at the start only, so restart the bridge
when the CA is renewed. `MQTT_TLS_CA` / `MQTT_TLS_INSECURE` without
`MQTT_TLS` have no effect and are warned about. `MQTT_SSL` /
`MQTT_SSL_INSECURE` (up to 0.2.0) were renamed to `MQTT_TLS` /
`MQTT_TLS_INSECURE`; a configuration that still sets an old key — in the
file or as `KEBA_MQTT_SSL*` — is refused at start, because silently
ignoring `MQTT_SSL: true` would fall back to plain TCP.

### Who may open the web UI

With `WEB_USER` and `WEB_PASSWORD` the page asks for them. Without them it
answers when it is opened by IP address, as `localhost` or by the name in
`WEB_BIND`; any other name gets a 403. Set a key when the page is opened by a
name (`http://nas.local:8080`) or through a reverse proxy and has no
credentials: the name goes into `WEB_ALLOWED_HOSTS`. `WEB_TRUSTED_PROXIES` is
for a proxy that signs its users in and passes the browser's `Host` header on.

```yaml
WEB_ALLOWED_HOSTS: [nas.local]
WEB_TRUSTED_PROXIES: ["192.168.1.10"]
WEB_ALLOWED_PEERS: ["192.168.1.0/24"]
```

`WEB_ALLOWED_PEERS` limits who may connect at all, with and without
credentials; a proxy has to be listed there too. The bridge's own computer
always may, because the container's health check asks the page. As environment
variables the lists are separated by commas:
`KEBA_WEB_ALLOWED_HOSTS=nas.local,wallbox.local`.

## Diagnostic reports

Every start, every run of failed polls or reconnects (two in a row), every
refused or failed command, and every value the catalog does not know
leaves a **diagnostic report**: the steps with their typed errors (the
Modbus exception, the frame check, the broker's reason code), the Modbus
requests of that operation (function, unit, register and count, outcome
and round trip — never a register value), and the debug log of exactly
that operation, whatever `DEBUG` is set to. A fixed table of codes reads
it into a diagnosis with who acts and what to try. The web UI (`WEB_ENABLE`)
lists the reports under **Diagnostics**; "Open issue" opens the bug form
prefilled and copies the report for pasting. No variant carries a
password — they are masked on the console log too; the public one also
hashes the wallbox's address, its serial number, the RFID card, the
broker, the accounts, the names you gave the device and the instance, and
the computer's name and home directory.

When the first read of the wallbox fails without an answer, or with an
answer for another unit, the start report carries a **unit-id probe**:
the bridge closes its connection, tries `MODBUS_UNIT_ID`, `255`, `1` and
`0` with one read of the serial-number register each — through the same
pacing, never beside its own connection — and names the unit that
answered. At run time it probes only when the wallbox answers for another
unit.

For a wallbox or firmware with missing or wrong values, **Create device
profile** lists every register the bridge knows with its current value
and coverage (mapped, a value it does not know, or left out and why); a
**learn recording** captures every value that changes at the polls while
you act, with your notes (the settings are read as often as the live
values meanwhile). Neither reads a register the catalog does not know,
nor writes. Both go into the *Device support* issue form.

The newest 20 reports per kind are kept in `$KEBA_DATA_DIR/diagreports`
(the add-on: `/data/diagreports`; the service of the Linux installer:
`/var/lib/go-keba2mqtt/keba2mqtt/diagreports`), else
`$XDG_STATE_HOME/keba2mqtt/diagreports` or
`~/.local/state/keba2mqtt/diagreports`; without a writable directory they
stay in memory. In a container, mount a volume and set `KEBA_DATA_DIR`.

| Code | Who acts | Meaning |
| --- | --- | --- |
| `modbus-unreachable` | network | no TCP connection to the wallbox, or it dropped |
| `modbus-timeout` | network | the wallbox did not answer in `MODBUS_TIMEOUT` |
| `modbus-unit-mismatch` | you | the wallbox answers under another unit id (the probe names it) |
| `modbus-exception-illegal-address` | bridge | the wallbox does not know a register of the catalog (firmware) |
| `modbus-exception` | wallbox | the wallbox refused a request with another exception |
| `modbus-bad-response` | wallbox | an answer that does not belong to the request |
| `value-unmapped` | bridge | a value the catalog does not map (a device profile) |
| `command-value-invalid` | you | a command's value is outside what the item takes |
| `command-queue-full` | you | too many commands at once |
| `wallbox-not-ready` | — | a command before the wallbox's identity was read |
| `config-invalid`, `command-unroutable`, `mqtt-*`, `device-unsupported`, `internal` | — | shared by all bridges (go-bridgeui) |

## MQTT topics

`<name>` is `MQTT_TOPIC`, `<serial>` the wallbox serial number.

| Topic | |
| --- | --- |
| `<name>/status/<serial>/now/<key>` | live values, every `REFRESH_NOW` |
| `<name>/status/<serial>/config/<key>` | settings, every `REFRESH_CONFIG` |
| `<name>/status/<serial>/static/<key>` | identity, every `REFRESH_STATIC` |
| `<name>/status/<serial>/evcc/<key>` | the evcc profile (`EVCC_ENABLE`) |
| `<name>/set/<serial>/<group>/<key>` | commands |
| `<name>/status/<serial>/online` | `true` while the wallbox answers; an open connection alone does not count |
| `<name>/connected` | `2` wallbox answers · `1` broker only · `0` bridge down (Last Will) |
| `<name>/info`, `<name>/maintenance/…` | instance info, log level, restart, stats |
| `<name>/maintenance/set/report` | any payload: cuts the wallbox's device profile report in the background, without the web UI |
| `<name>/maintenance/report` | retained head of the newest diagnostic report (`id`, `kind`, `outcome`, `code`, `responsibility`, `summary`, …) — for a Home Assistant notification |

Every status value is a retained `{"val": …, "ts": …, "lc": …}` object;
`val` is a JSON number, boolean or string. Enumerations carry their English
token (`"Charging"`, `"3 phases"`), and Home Assistant shows the label of
the configured language. A `set` takes a plain value or `{"val": …}`;
selects also accept the German label.

`keba-util list` prints every key. The writable ones:

| Key | Group | Values |
| --- | --- | --- |
| `charging_current` | now | A: `0` (suspend) or `6`–`32` |
| `phases` | now | `1 phase`, `3 phases` (needs phase switching source *Modbus TCP*) |
| `activate_fast_charging` | now | any payload (cannot be deactivated over Modbus) |
| `phase_switch_source` | config | `Disabled`, `OCPP / profiles`, `REST API`, `Modbus TCP` |
| `failsafe_current` | config | A: `0` or `6`–`32` |
| `failsafe_timeout` | config | s: `0` (off) or `5`–`600` |
| `charging_enabled` | config | `true` / `false` |
| `energy_limit` | config | kWh, `0` = no limit, 0.01 kWh steps |
| `unlock_plug` | config | any payload |

`charging_enabled` and `energy_limit` have no read register; their status
is the last value written successfully.

A command that cannot be written is tried three times and then dropped, with
one exception: a stop (a charging current of 0, or evcc's `enable=false`) is
made up for once as soon as the wallbox answers again, unless a later command
starts the charging. This is kept in memory only.

At a start the bridge clears the topics of options that are switched off:
`now/rfid` without `RFID_ENABLE`, the `evcc` group without `EVCC_ENABLE`. After
a change of `MQTT_TOPIC` the retained topics under the old name stay on the
broker; clear them there.

Topics and the Home Assistant device are keyed on the serial number. When
another wallbox answers at `MODBUS_IP`, the bridge ends with an error and, once
started again, serves it as a device of its own.

## Development

```bash
make setup     # pinned tooling + git hooks
make check     # vet + gofumpt + golangci-lint + tests (pre-push gate)
make build     # bin/keba2mqtt, bin/keba-util
make docker    # container image
```

```
cmd/keba2mqtt/        daemon entry point
cmd/keba-util/        CLI: list / read / raw / write
internal/keba/        the P40 catalog, decoding, paced device access (over go-modbus)
internal/evcc/        the shared evcc profile: derivations and command parsing
internal/hass/        topic schema + Home Assistant discovery document (go-hamqtt)
internal/coordinator/ boot, poll scheduler, write queue, evcc commands, keepalive, availability
internal/config/      YAML + KEBA_* env + validation
internal/state/       live value cache for the web UI
internal/diag/        diagnostic reports: error codes, probes, device profile
internal/web/         web UI: adapter to the shared go-bridgeui dashboard
```

Tests run the coordinator end to end against a simulated P40
(`go-modbus/modbustest`) and an in-memory broker.

Parts of go-keba2mqtt are developed with agentic AI assistance, primarily
[Claude Code](https://www.anthropic.com/claude-code). Every change is
reviewed by a human maintainer and has to pass the test suite. AI-assisted
contributions are welcome under the [AI contribution policy](./AI_POLICY.md).

## Compatibility

| Component | Status |
| --- | --- |
| Wallbox | KEBA KeContact P40, P40 Pro with Modbus TCP enabled (guide V1.03). Phase switching and the enable register need a later wallbox firmware than the first (see the guide's revision record). |
| MQTT | MQTT 5.0, plain or TLS |
| Home Assistant | 2024.11 or newer (device-based discovery) |
| Go | 1.27+ |

## License

MIT — see [LICENSE](./LICENSE); [docs/provenance.md](./docs/provenance.md)
states where facts and files come from. KEBA and KeContact are trademarks of KEBA;
this project is not affiliated with KEBA. The programmers guide it implements
is © KEBA and not redistributed here.
