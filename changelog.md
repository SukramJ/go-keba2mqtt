# Version 1.3.0 (2027-01-01)

## What's Changed

### Changed
- **The web page starts first**, before the broker and the wallbox. Without the
  broker it shows the wallbox's values and says that the broker is missing; the
  container's health check stays green then. A taken web port no longer ends the
  bridge: it logs the error and tries again.
- **`connected` is 2 and `online` is `true` only while the wallbox answers.** An
  open connection counted, so a wallbox that hangs looked available.
- **A stop that could not be written is made up for** once the wallbox answers
  again, also one that arrives before the wallbox was first read. A later start
  cancels it.
- **Another wallbox at the same address ends the bridge with an error**, and the
  next start serves it as its own device. It was published and commanded under
  the serial number of the old one.
- At a start the retained topics of switched-off options are cleared: the RFID
  card last used (`RFID_ENABLE`) and the evcc group (`EVCC_ENABLE`).
- The installer lays the new version out beside the running one and puts the old
  one back when the new one does not start. It keeps the newest backup only.
- While the wallbox or the broker is away the log holds one line for it, not one
  per try and value.
- Library updates: go-bridgeui v0.13.0, go-hamqtt v0.47.0,
  go-mqtt v1.10.1, go-ha-catalog v0.6.3, go-modbus v0.4.2.

### Fixed
- **The add-on waits for Home Assistant's MQTT service** when `mqtt_server` is
  empty and the service is not there yet, as after a power cut. It used to go on
  with `core-mosquitto` and no login until somebody restarted it.
- **The energy scale follows the wallbox's firmware.** One lost answer at the
  start, or a firmware update while the bridge ran, could leave `total_energy`
  and `session_energy` off by a factor of 10 until a restart.
- After a reconnect every value is read at once, and a command is no longer
  skipped because of what the wallbox reported before it restarted.
- Home Assistant's birth message sends the discovery document again. It was left
  out as unchanged, so a document somebody had cleared stayed away.
- Values are polled and commands taken while the bridge waits for Home Assistant
  (`HASS_BIRTH_GRACETIME`), and when the broker refuses a subscription.
- A connection lost before the wallbox was first read is made again.
- `connected` 0 is sent at a stop also right after a fault of the broker.
- A diagnostic report in work when the bridge stops is kept.
- A write from the web page that takes too long says that it is still under way.
- More than 256 different unknown codes no longer cause a report at every poll.

### Documentation
- The Docker command restarts the container after a power cut
  (`--restart unless-stopped`). With the one before, `--rm`, the container was
  gone after a crash or the MQTT restart command. **Create your container anew if
  you used it.** It also keeps its reports in a volume: the image now has a
  `/data` the bridge may write to.

# Version 1.2.0 (2026-12-30)

## What's Changed

### Added
- `FAILSAFE_KEEPALIVE_MAX_AGE` (add-on option `failsafe_keepalive_max_age`),
  default `600` seconds: the failsafe keepalive of a current above 0 ends when no
  command has arrived for that long, so the wallbox's failsafe engages when evcc
  or Home Assistant stops. Every accepted command renews it, an unchanged one
  too; `0` = no limit. A stop is repeated without a limit.

### Changed
- **`FAILSAFE_KEEPALIVE` needs a controller that repeats its command.** It used
  to repeat every current for as long as the bridge ran; now it does so for a
  stop only.
  With evcc, wrap `maxcurrentmillis` in the `watchdog` of `docs/evcc.md`;
  without it a steady charge drops to the wallbox's failsafe current after 10
  minutes. `FAILSAFE_KEEPALIVE_MAX_AGE: 0` keeps the old behaviour. Nothing
  changes while `FAILSAFE_KEEPALIVE` is 0. As before, the repeated current is
  kept in memory only: after a restart of the bridge nothing is repeated, a stop
  neither, until a command comes. Set the failsafe current to 0 if the wallbox
  must not charge then.
- A charging current of 0 set by Home Assistant or the web UI stays in force
  until charging is started again: evcc's `maxcurrent` is remembered meanwhile
  and evcc's `enable` starts it. A current above 0 set that way also counts as
  enabled for evcc's next `maxcurrent`.

### Fixed
- **A stop is always written**, also when the wallbox last reported no current,
  and evcc's `enable=false` no longer waits for a register to be read. Every
  other command is written when the last write went unanswered or the
  wallbox's report is behind it, instead of being skipped as unchanged.
- **The failsafe keepalive repeats the newest command.** It could write the
  current from before a stop again, when the stop was on its way or the
  wallbox had not taken it. A stop the wallbox did not take is now what the
  keepalive repeats, and it never takes the place of a waiting command.
- **Refused commands stay small**: a value longer than 64 bytes is refused, the
  log and the diagnostic report show the start of a long topic or payload, and
  a topic's refusals of one kind are reported once in 10 minutes, whatever the
  payload. At most 10 refusals are reported in that time, so the reports of
  commands the wallbox did not take are kept. The log still names each refusal.
- **Diagnostic reports hide the RFID card in both spellings** (`RFID_ENABLE`):
  the device profile no longer shows the register's decimal number beside the
  card's UID, and the public variant hashes either.
- **Charging station enabled and session energy limit are written each time**
  they are sent. The wallbox has no register that reports them, so a value
  changed elsewhere (its own app, a restart) could not be corrected with the
  value the bridge had written last.

# Version 1.1.0 (2026-12-30)

## What's Changed

### Added
- **Who may open the web UI**: `WEB_ALLOWED_HOSTS`, `WEB_TRUSTED_PROXIES` and
  `WEB_ALLOWED_PEERS` (also as `KEBA_…`, separated by commas) name the hosts
  the page is opened by, the proxies that sign their users in and the
  addresses that may connect.
- **Add-on options `web_user` and `web_password`**: the web UI asks for them,
  in the Home Assistant panel too.

### Changed
- **Opening the web UI by a name needs a setting.** Without `WEB_USER` and
  `WEB_PASSWORD` the page answers when it is opened by IP address, as
  `localhost` or by the name in `WEB_BIND`. If you open it by another name or
  through a reverse proxy, add that name to `WEB_ALLOWED_HOSTS` or set a user
  and a password.
- **Add-on: a mapped port needs a password.** Without `web_password` the web UI
  is served through the Home Assistant panel only. To open it by a port
  assigned under *Network*, set `web_user` and `web_password`.
- **systemd: the MQTT restart command needs `KEBA_SUPERVISED=1`.** The service
  of `script/install.sh` now has it, with `Restart=always`. **Run the installer
  again** to get the new unit; it leaves `config.yaml` alone. A unit of your
  own needs both lines, otherwise `<name>/maintenance/set/restart` is refused.
  Containers and Kubernetes are detected as before.
- The public variant of a diagnostic report also hashes the name of the
  instance, the computer's name and home directory, and what a refused
  configuration names. Names any installation may have, such as `mqtt` or
  `localhost`, stay readable.
- Library updates: go-bridgeui v0.11.0 (long log texts in a report are cut, at
  most 64 pages follow the live values at the same time, an open page
  reconnects by itself after a restart), go-hamqtt v0.46.0, go-mqtt v1.10.0.

# Version 1.0.1 (2026-12-24)

## What's Changed

### Changed
- The heads of the files name "The go-keba2mqtt Authors" (`AUTHORS`);
  `docs/provenance.md` has the rules and `script/headercheck` checks them.
- Comments, pages and one step of the diagnostics: statements about the
  wallbox and evcc checked against the KEBA guide and evcc, and corrected.
- The release archives, the images and the installer carry
  `THIRD-PARTY-NOTICES.md`; the images carry `LICENSE` as well.
- Library updates: go-bridgeui v0.7.1: a diagnostic report that could not be
  written to disk opens all the same, and the page gives the right advice for a
  command the bridge cannot route and for a finished recording;
  go-hamqtt v0.45.1, go-ha-catalog v0.6.2, go-mqtt v1.9.2, go-modbus v0.4.1.

### Fixed
- **Keys in lower case work in `config.yaml`**: the bridge took a key such as
  `evcc_enable: true` for set, but its value never arrived: a switch stayed
  off without a word, and `refresh_now: 20` stopped the start with "got 0".
  Upper and lower case now mean the same, also behind `KEBA_`. A key given
  twice in different case is refused at the start.
- **Installer without a terminal**: the answer to a question also held the
  question, so `config.yaml` got a wrong `MODBUS_IP` and
  `MQTT_SERVER`.
- **Quotes and backslashes in the installer's answers**: a `"` or `\` could
  make `config.yaml` unreadable, and the service did not start. Answers are
  now written as they were typed.
- **Diagnostic reports of the installed service survive a restart**: the
  service of `script/install.sh` had no directory it may write to, and its
  reports were lost with every restart. They are now in
  `/var/lib/go-keba2mqtt`. **For an existing installation run the installer
  again**; it rewrites the systemd unit and leaves `config.yaml` alone.

# Version 1.0.0 (2026-12-20)

First stable release: the MQTT topics, the evcc profile and the
configuration options are stable from here on.

## What's Changed

### Fixed
- **evcc 0.321 starts with the documented `evcc.yaml`**: the charger
  snippet in `docs/evcc.md` now sets `tos: true`, which evcc requires
  whenever `phases1p3p` is configured (evcc no longer stops charging
  around a phase switch; the P40 does that itself). The snippet also reads
  the phases in use through `getphases`, so evcc knows them after its own
  restart. The documentation test checks both.
- **No evcc error while the wallbox starts up**: the evcc status is `A`
  instead of `F` while the P40 boots. evcc reads `E` and `F` as an error
  on every cycle; a real wallbox error stays `E`.

# Version 0.7.0 (2026-12-20)

## What's Changed

### Added
- **"Open issue" prefills more** (go-bridgeui v0.7.0): besides the title
  and the report, the issue form gets the bridge's version, the
  installation (bug report) and the model (device support).
- **Reports over MQTT** (go-hamqtt v0.45.0, go-bridgeui v0.6.0):
  `<name>/maintenance/set/report` (any payload) cuts the wallbox's device
  profile without the web UI, and `<name>/maintenance/report` carries the
  retained head of the newest report (code, who acts, summary) for a Home
  Assistant notification. Both follow `MQTT_MAINTENANCE`.
- **Diagnostic reports** (go-bridgeui `diagreport`). Every start, every
  run of failed polls or reconnects (two in a row), every refused or
  failed command, and every enum value the catalog does not map leaves a
  report: steps with typed errors (the Modbus exception, the frame check,
  the broker's reason code), the Modbus requests of that operation from
  go-modbus 0.4.0's observer (function, unit, register, count, outcome,
  round trip — never a register value), the target register read back
  after a failed command, and the debug log of exactly that operation,
  whatever `DEBUG` says. A diagnosis reads it into a stable code with who
  acts and what to try (10 codes, e.g. `modbus-unit-mismatch`,
  `modbus-timeout`, `modbus-exception-illegal-address`, `value-unmapped`;
  README *Diagnostic reports*). The web UI's new **Diagnostics** section
  lists them, downloads both variants and opens the issue form prefilled.
  The passwords are in no variant — and are now masked on the console log
  too; the public variant hashes the wallbox's address, the serial number,
  the RFID card, the broker and the accounts. Kept: the newest 20 per kind
  in `$KEBA_DATA_DIR/diagreports` (add-on `/data/diagreports`), else the
  XDG state directory.
- **Unit-id probe**: when the first read of the wallbox gets no answer or
  one for another unit, the start report names the unit that answers
  (`MODBUS_UNIT_ID`, 255, 1, 0; one read of the serial number each, through
  the device's pacing gate with the bridge's own connection closed
  meanwhile — never a second Modbus client beside the bridge).
- **Device profile and learn recording**: every register the bridge knows
  with its value and coverage (mapped, unknown value, left out and why),
  cut automatically on the first unmapped value; and a recording of every
  value that changes at the polls while you act, with your notes. New
  issue form *Device support* (`device_support.yml`, also in German).
- Bug report form: a *Diagnostic report* field; with the pasted report the
  debug log and the wallbox values are not needed (AI_POLICY.md updated).

### Changed
- `github.com/SukramJ/go-bridgeui` 0.4.1 -> 0.7.0.
- `sukramj.dev/go-hamqtt` 0.44.0 -> 0.45.0.
- `sukramj.dev/go-modbus` 0.3.1 -> 0.4.0.
- The coordinator's and the Modbus client's log records carry
  `subject=wallbox`.
- A reconnect of the wallbox takes the device's pacing gate.
- Issue guard pinned to `SukramJ/.github` v1.1.0, which accepts the
  diagnostic report instead of the two files.

# Version 0.6.0 (2026-12-13)

## What's Changed

### Changed
- `sukramj.dev/go-hamqtt` 0.42.0 -> 0.44.0 (Home Assistant 2026.12.2).
- `sukramj.dev/go-ha-catalog` 0.5.0 -> 0.6.1 (Home Assistant 2026.12.2).
- `sukramj.dev/go-mqtt` 1.9.0 -> 1.9.1.
- `sukramj.dev/go-modbus` 0.3.0 -> 0.3.1.
- `github.com/SukramJ/go-bridgeui` 0.4.0 -> 0.4.1.
- **The 32-bit (armv7) add-on, image and release targets are dropped.**
- Built with Go 1.27.5.

# Version 0.5.0 (2026-12-02)

## What's Changed

### Added
- **`HASS_BIRTH_TOPIC`** (add-on option `hass_birth_topic`): where Home
  Assistant announces its restart, for an installation whose MQTT
  integration uses a non-default birth topic. Empty (the default) keeps
  `homeassistant/status`. A topic with `+` or `#` is refused at start.
- **The MQTT circuit breaker is reset on every (re)connect** (go-mqtt
  1.9.0's recommendation): publishes in flight when the link dropped no
  longer leave the circuit open after the reconnect.

### Changed
- `sukramj.dev/go-hamqtt` 0.41.0 -> 0.42.0.
- `sukramj.dev/go-mqtt` 1.8.0 -> 1.9.0.
- `sukramj.dev/go-ha-catalog` 0.4.0 -> 0.5.0 (Home Assistant 2026.11.3).
- `sukramj.dev/go-modbus` 0.2.0 -> 0.3.0.
- **Home Assistant's birth message is watched on `homeassistant/status`
  whatever `HASS_BASE_TOPIC` is.** Home Assistant derives its default birth
  topic from its default prefix, not from the discovery prefix; under a
  non-default `HASS_BASE_TOPIC` the bridge used to listen on
  `<HASS_BASE_TOPIC>/status`, where Home Assistant does not announce itself,
  and so did not re-send the discovery document after a Home Assistant
  restart.
- **`<name>/maintenance/set/restart` is refused for 30 s after the bridge
  started** (go-hamqtt's restart latch), so a stream of restart commands
  restarts a supervised bridge (`KEBA_SUPERVISED`) at most once per 30 s. The
  add-on runs unsupervised (`KEBA_SUPERVISED=0`) and is not affected.
- The snapshot that looks for superseded per-entity configs before the
  discovery document is published subscribes `<HASS_BASE_TOPIC>/+/+/config`
  and `<HASS_BASE_TOPIC>/+/+/+/config` instead of `<HASS_BASE_TOPIC>/#`; a
  broker ACL that granted only `<HASS_BASE_TOPIC>/#` still covers both.
- A `set` of `{"val":""}` (or a blank string) is now dropped like an empty
  payload, and the string inside `{"val":"…"}` is trimmed like a plain
  payload (go-hamqtt 0.42.0).
- A wallbox write cancelled at shutdown is no longer retried with a
  `coordinator.write_retry` warning: go-modbus 0.3.0 reports it as cancelled
  instead of as an I/O timeout.
- A publish refused while the broker link is down no longer counts toward
  the MQTT circuit breaker (go-mqtt 1.9.0), so an outage alone no longer
  opens it.
- The discovery document's size check measures the PUBLISH with go-mqtt's
  own encoder on the connection's protocol version (`PublishSize`) instead
  of adding an estimated 64 bytes to the topic and payload.

# Version 0.4.0 (2026-10-27)

## What's Changed

### Changed
- **The web UI follows Home Assistant's look** (go-bridgeui 0.4.0). In the
  add-on panel it takes Home Assistant's live theme — colours, light/dark
  mode and card style, custom themes included — and hides its own toggle.
  Opened directly it uses Home Assistant's default light and dark palettes,
  following the system preference, instead of the former navy theme.
- **Add-on sidebar title** is now `KEBA` instead of `go-keba2mqtt`.

# Version 0.3.0 (2026-10-26)

## What's Changed

### Breaking
- **`MQTT_SSL` / `MQTT_SSL_INSECURE` are renamed to `MQTT_TLS` /
  `MQTT_TLS_INSECURE`.** Migration: rename the keys (env
  `KEBA_MQTT_SSL*` → `KEBA_MQTT_TLS*`). A configuration that still sets
  an old key — in the file or the environment, even set to `false` — is
  refused at start with `MQTT_SSL was renamed to MQTT_TLS`, because a
  silently ignored `MQTT_SSL: true` would fall back to plain TCP.

### Added
- **Private CA for the broker: `MQTT_TLS_CA`.** A PEM CA bundle the
  broker certificate is verified against instead of the system roots.
  An unusable file stops the daemon at start with the file named.
  `MQTT_TLS_CA` together with `MQTT_TLS_INSECURE` is a configuration
  error; either one without `MQTT_TLS` has no effect and is warned about.
  `MQTT_TLS_INSECURE` now logs a warning at start.
- **Add-on: TLS options.** `mqtt_tls`, `mqtt_tls_ca` and
  `mqtt_tls_insecure`; `/ssl` and `/share` are mapped read-only for the
  CA file. With `mqtt_server` empty, the auto-detected Home Assistant
  MQTT service switches TLS on when it reports it.
- go-mqtt 1.7.0.

### Changed

- go-bridgeui v0.3.0: the dashboard translates value names and problem
  events through the bridge's labels, and a wide card no longer pushes the
  page past the window.

# Version 0.2.0 (2026-10-26)

## What's Changed

### Changed
- **The web UI comes from go-bridgeui.** The dashboard is now the shared
  [go-bridgeui](https://github.com/SukramJ/go-bridgeui) module (v0.1.0),
  the same one go-mtec2mqtt and go-zendure2mqtt embed. It looks and works
  as before. Two things are new: the browser loads the new UI after an
  update (content-hash ETag), and the evcc section and its menu entry stay
  hidden while the profile is off.
- **API.** `/api/registers` is replaced by `/api/items` (the writable
  items with their controls); `/api/health`, `/api/status`, `/api/snapshot`
  and `/api/config` now have go-bridgeui's shape, and `/api/ui` is new.
  `POST /api/write` still takes `{"key","value"}`. An unknown key now
  answers 400 instead of 404.
- MQTT and Home Assistant are unchanged.

# Version 0.1.0 (2026-10-25)

## What's Changed

### Added

- **First release.** Bridges a KEBA KeContact P40 / P40 Pro to MQTT over
  Modbus TCP, following the KEBA Modbus TCP Programmers Guide V1.03.
- Every readable register as an mqtt-smarthome 2.0 status object under
  `keba/status/<serial>/{now,config,static}/…`; every writable register
  through `keba/set/<serial>/…` — charging current, phases, phase switching
  source, failsafe current and timeout, station enable, session energy
  limit, unlock plug, fast charging.
- Request pacing as the P40 requires — one request per 0.5 s, one write per
  5 s — across polling, Home Assistant, evcc and the web UI; writes the
  wallbox already reports are skipped, bursts collapse to the last command.
- Home Assistant MQTT discovery as one retained device document, English or
  German names, `unique_id`s keyed on the serial.
- The shared evcc profile (`EVCC_ENABLE`): charger status A–F, enable, max
  current, 1p/3p switching, RFID identification; see `docs/evcc.md`.
- `FAILSAFE_KEEPALIVE`: periodic re-write of the commanded current for the
  wallbox's EMS failsafe.
- Opt-in RFID card UID (`RFID_ENABLE`).
- Correction of the energy registers on firmware below 1.2.1 (Wh instead of
  0.1 Wh).
- Diagnostic web UI, `keba-util` CLI, distroless Docker image, Home
  Assistant add-on, systemd installer.
