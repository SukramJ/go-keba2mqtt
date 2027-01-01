# Resilience profile

What a resilience audit of this bridge starts from. It is the input of the
owner's `resilience-audit` method, which several repositories share and which
is kept outside this one. The page describes structure, promises and
decisions. It never names an open finding.

go-keba2mqtt is one process between one KEBA wallbox (Modbus TCP) and one MQTT
broker. It runs as a Home Assistant add-on, a systemd service or a container.
The profiles of go-mqtt, go-hamqtt, go-bridgeui and go-modbus
(`notes/resilience/audit-profile.md` in each) cover what the libraries keep
and promise; this page does not repeat it. "Not stated" means that neither the
documentation nor the code answers the question. Read at v1.2.0 plus the step
to go-bridgeui v0.12.0.

## What a user would lose

Home Assistant shows the wallbox as unavailable and evcc can no longer control
the charging. Charging itself is the wallbox's own work: with its failsafe set,
it goes to the failsafe current when nobody writes any more. On disk only
diagnostic reports can be lost.

## State

| State | Where it is kept | Written when | Can it be recreated | Version mark | Code |
| --- | --- | --- | --- | --- | --- |
| Configuration | add-on: `/data/options.json`, written by the Supervisor; service: `/etc/go-keba2mqtt/config.yaml`, `0640`; container: `/config/keba2mqtt/config.yaml` or environment | by the user or the first run of the installer, never by the bridge | by the user | none | `internal/config/load.go`, `script/install.sh`, `script/run.sh` |
| Diagnostic reports | `diagreports` under `KEBA_DATA_DIR` (add-on: `/data`), else under `$XDG_STATE_HOME/keba2mqtt` (service: `/var/lib/go-keba2mqtt`), else memory | when a report is kept | no | `diagreport/v1` | `diag.Dir`, `openReports` in `cmd/keba2mqtt/main.go` |
| Failsafe values and last current | the wallbox | on a command; the keepalive repeats the current | by the next command | belongs to the wallbox | `internal/keba`, `keepalive` in `internal/coordinator` |
| Current to repeat, a stop that is owed, evcc's `enable` and `maxcurrent`, waiting writes | memory | on each command | no; empty after a start, until a command comes | none | `internal/coordinator/write.go` |
| Discovery document, status items, `connected`, `info`, `maintenance/stats`, `maintenance/report` | broker, retained | on a change and after every connect | yes, from the wallbox; `charging_enabled` and `energy_limit` have no read register and hold the last written value | `unique_id` `keba_<serial>_<key>` | `internal/hass`, `PublishOnline` |

## Supported upgrades

| From | To | Way back | Where it is promised |
| --- | --- | --- | --- |
| 1.0.0 and later | later 1.x: topics, evcc profile and options are stable | not stated | `changelog.md`, 1.0.0; `CLAUDE.md` |
| before 0.3.0 | `MQTT_SSL*` became `MQTT_TLS*`; the old key stops the start and is named | not stated | `changelog.md`; `renamedKeys` |
| before 0.5.0 | the birth topic is `homeassistant/status` whatever the prefix; `HASS_BIRTH_TOPIC` changes it | not stated | `changelog.md` |
| before 0.6.0 on 32-bit ARM | no add-on image | not stated | `changelog.md` |
| service before 1.0.1 or 1.1.0 | run the installer again: place for the reports, restart command | not stated | `changelog.md` |
| before 1.0.1 | keys in lower case take effect; a key in two spellings is refused | not stated | `changelog.md` |
| before 1.1.0 | the web page by host name needs `WEB_ALLOWED_HOSTS` or a password; the mapped add-on port needs a login | not stated | `changelog.md` |
| before 1.2.0 | the keepalive of a current above 0 ends after 600 s without a command; `FAILSAFE_KEEPALIVE_MAX_AGE: 0` keeps the old way | set the option to `0` | `changelog.md` |

The oldest version an upgrade starts from is not stated. Topics and ids are the
same in every release. What clears the old retained topics after a change of
`HASS_BASE_TOPIC` or the wallbox is not stated; the old name's topics after a
change of `MQTT_TOPIC` stay and the user clears them (`README.md`). The topics of
switched-off options are cleared at a start (`clearSwitchedOff`).

## Decided by the owner

Decided on 2027-01-01. Where a table on this page says "not stated" on one of these
points, the documentation does not state it yet and this decision counts.

- **Upgrade:** from every release. Versions may be skipped. A step by hand is allowed
  where the documentation names it, for example a renamed option.
- **Way back:** only with a copy made before the update. An older release must not
  silently damage newer data. Ways back that are already documented stay valid.
- **Power cut, full disk, missing peer:** what was confirmed stays, files stay
  readable, and the service goes on without a person or a restart. If the broker
  or the device is missing at start, the bridge waits for it.

## Dependencies

| Needs | If it is gone at start | If it goes while running | Code |
| --- | --- | --- | --- |
| Valid configuration, readable CA file | the process ends with exit 1 | read at start only | `loadConfig`, `cmd/keba2mqtt/main.go` |
| MQTT broker | tried again after 1 s, growing to 30 s, without end; the web page and the wallbox do not wait for it | go-mqtt reconnects; then `connected`, `info`, all cached status items and the discovery document go out again | `startMQTT`, `PublishOnline` |
| Wallbox | tried again after 1 s, growing to 30 s, then the serial number is read every 10 s until it comes; `connected` is 1; a stop that arrives meanwhile is kept | reconnect every 5 s; `connected` is 1 and `online` false, so the entities are unavailable; a write is tried 3 times, then reported, a stop is made up for; the serial number is read again before anything is written, and another one ends the process | `retryWithBackoff`, `waitForStatic`, `modbusWatchdog` |
| Home Assistant | after `HASS_BIRTH_GRACETIME` (15 s) the bridge goes on | its birth message sends the document again | `discoveryLoop` |
| evcc | nothing waits for it | the keepalive ends after its maximum age; a stop is repeated without limit | `keepalive` |
| Free web port | logged as an error, tried again after 1 s, growing to 30 s; the bridge goes on | does not apply | `internal/web` |
| Supervisor, systemd or Docker | the add-on manifest names no watchdog; systemd: `Restart=always` after 5 s; container: the user's restart policy, health check every 60 s | the same | `addon/config.yaml`, `script/install.sh`, `Dockerfile` |

On a stop the loops end first (the web server takes up to 5 s beside them), then
the commands and the reports in work (2 s), and `connected` 0 with the broker
connection (3 s). systemd and Docker wait 10 s.

## Promises

| Event | What the documentation promises | Where |
| --- | --- | --- |
| Restart of the bridge | the current to repeat is in memory only; nothing is repeated until a command comes | `docs/evcc.md` |
| evcc is gone | a stop stays in force; a current above 0 ends at the failsafe | `docs/evcc.md` |
| Bridge stops or dies | `connected` becomes 0 | `README.md` |
| Restart command | accepted only where something starts the bridge again; refused in the add-on | `README.md`, `addon/DOCS.md` |
| Reports over a restart | kept, 20 per kind, where a data directory exists | `README.md` |
| Add-on without an address | starts and shows the wallbox as disconnected | `addon/DOCS.md` |
| Backup and restore, full disk, time to recover | not stated | |

## Growth

| What grows with time or use | Limit | Code |
| --- | --- | --- |
| Waiting writes | 32, one per register, the oldest goes | `writeQueue` |
| Values without a name | 256 | `unmappedSeen` |
| Reports | 20 per kind; refused commands take half at most | go-bridgeui, `internal/coordinator/diag.go` |
| `/opt/go-keba2mqtt.bak.<time>` | the newest one | `script/install.sh` |
| Log | journal, Supervisor or Docker; the bridge writes no log file | |

## Checks that already run

The tests use a simulated wallbox and a broker in memory. None was found that
uses a real broker, loads what an older release left, or runs for hours.

| Check | Covers | Does not cover |
| --- | --- | --- |
| `test` job: `TestStartMQTTRetries`, `TestStartMQTTStopsOnCancel` | a broker that is missing at start | a broker that goes later |
| `test` job: `TestAConnectClosesTheBreaker` | publishes work at once after a reconnect | which topics go out again |
| `test` job: `TestThePageRunsWithoutABroker`, `TestATakenWebPortDoesNotEndTheBridge` | the whole daemon without a broker, or without its port | a real broker |
| `test` job: `internal/coordinator/resilience_test.go` | the wallbox away, silent, updated or replaced; an owed stop; a refused subscription; a birth | a real wallbox |
| `test` job: `TestAFailedUpdateLeavesTheOldVersionRunning`, `TestAnUpdateKeepsOneBackup` | the installer's swap and its way back, with `systemctl` replaced | systemd itself |
| `test` job: `TestTheKeepaliveEndsWithoutCommands`, `TestTheKeepaliveRepeatsAStopWithoutLimit` | the age limit, and a stop after a day | a restart of the bridge |
| `test` job: `TestACommandIsWrittenAfterALostAnswer` | a write that arrived while its answer was lost | the reconnect of `modbusWatchdog` |
| `test` job: `TestDocumentTopicsAndIdentity` | the form of ids and topics for every item | the key list against an older release |
| `test` job: `TestRenamedSSLKeysAreRefused`, `TestKeyInTwoSpellingsIsRefused`, `TestTemplateLoads` | old and double keys, the shipped template | a whole old configuration |
| `test` job: `TestUnitRestartsAfterACleanExit`, `TestUnitHasAPlaceForTheReports`, `TestAddonOptionsReachTheDaemon` | lines of the unit; every add-on option is named in `run.sh` | a run of the installer or the add-on |
| `test` job: `TestHealthcheck` | web page off, nothing listening | a bridge that hangs |
| `lint`, `build`, `audit` jobs, weekly `macos` | static checks, known vulnerabilities, licences | behaviour in an outage |

## Accepted by decision

| Limit | Where it is recorded |
| --- | --- |
| The keepalive has a maximum age by default | `changelog.md`, 1.2.0 |
| A stop is repeated without limit | `changelog.md`, 1.2.0; `docs/evcc.md` |
| The restart command is refused in the add-on | `addon/DOCS.md` |
| A stop that is owed is kept in memory only; other commands are dropped after three attempts | `README.md` |
| A renewed CA file needs a restart | `README.md` |
| A power cut between the two renames of the installer leaves the program only in its backup; running the installer again repairs it | here |
| `/api/health` stays 200 while the polling hangs: the page's group table shows it | here |
| The evcc values have no time limit: they are published on a change only, so one would expire while nothing is wrong | here |

## Slices

The topic letters are those of the method's catalogue: A upgrade, B backup and
restore, C interrupted and refused writes, D start and stop, E lost
dependencies, F long runs, G locks and callbacks, H load, I notice and repair,
J delivery, L MQTT bridges. go-mtec2mqtt and go-daikin2mqtt use the same
numbers.

| # | Slice (event, process) | Files | Catalogue topics | Last audit |
| --- | --- | --- | --- | --- |
| 1 | Upgrade, downgrade or restore, with the files, options and retained topics of the older version | `internal/config/`, `internal/hass/`, `internal/keba/catalog.go`, `script/`, `addon/`, `Dockerfile` | A, B, J, L | 2027-01-01, 71c7242 |
| 2 | The broker or Home Assistant goes and comes back, at start or while running | `cmd/keba2mqtt/main.go`, `internal/coordinator/` | E, I, L | 2027-01-01, 71c7242 |
| 3 | The wallbox goes and comes back, at start or while running, with commands in between | `internal/coordinator/`, `internal/keba/`, `internal/evcc/` | E, H, I | 2027-01-01, 71c7242 |
| 4 | The bridge starts, stops, crashes or cannot write | `cmd/keba2mqtt/main.go`, `internal/coordinator/coordinator.go`, `internal/diag/`, `script/`, `addon/` | C, D, I, J | 2027-01-01, 71c7242 |
| 5 | Months of running, with many commands and callbacks that wait | `internal/coordinator/`, `internal/state/`, `internal/web/` | F, G, H | 2027-01-01, 71c7242 |
