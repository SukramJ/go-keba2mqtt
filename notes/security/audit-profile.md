# Security audit profile

What a security audit of this bridge starts from. It is the input of the
owner's `security-audit` method, which several repositories share and which is
kept outside this one. The page describes structure, assumptions and decisions.
It never names an open finding. Report a vulnerability privately to the owner,
not in an issue.

go-keba2mqtt polls a KEBA KeContact P40 wallbox over Modbus TCP, publishes its
values over MQTT and writes commands back.

## What is worth protecting

1. **Control of the wallbox**: charging current, enable, phase switching, energy
   limit, failsafe settings, unlock.
2. **Credentials** of the MQTT broker and the web page.
3. **Personal data**: the UID of an RFID card (off by default), serial number,
   charging times.
4. **Availability**: evcc and Home Assistant control the wallbox through the bridge.

## Attackers

| Attacker | Has | In scope |
| --- | --- | --- |
| Device on the LAN | reaches the web page where it is bound to the network | yes, the reference attacker |
| Client on the MQTT broker | may publish below the topic root | yes, for what goes beyond the documented commands |
| Device that answers as the wallbox | the Modbus answers | yes: crash, resource use, text |
| Web page in the operator's browser | cross-site requests, DNS rebinding, framing | yes |
| Reader of a published report | the public form | yes |
| Other add-on or container on the host | the hassio network | yes |
| Local user on the host | configuration and data directory | yes for permissions |
| Operator | configuration | no |

## Entry points

| Entry point | Default | Protection | Code |
| --- | --- | --- | --- |
| `<name>/set/...` | on | the broker's access control; catalog item, range and enum checks | `internal/coordinator/write.go`, `internal/keba/catalog.go` |
| evcc commands below `<name>/set/...` | off (`EVCC_ENABLE`) | the same | `internal/evcc/evcc.go`, `write.go` |
| `<name>/maintenance/set/...` | on (`MQTT_MAINTENANCE`) | the broker's access control | go-hamqtt `publisher`, `cmd/keba2mqtt/main.go` |
| Home Assistant's birth message | with `HASS_ENABLE` | none; triggers a republish | `onBirth` in `internal/coordinator/` |
| Modbus answers | on | frame checks of go-modbus, decoding by the catalog | `internal/keba/decode.go`, `device.go` |
| Web page and its API, reports included | standalone off and bound to loopback; add-on on, Ingress only until a password is set | go-bridgeui: Basic auth, Host, peer and same-origin checks | `internal/web/web.go`, `internal/coordinator/web.go` |
| Configuration file, `KEBA_*` environment, add-on options | on | validation | `internal/config/`, `script/run.sh` |
| Installer, run as root through a pipe | on demand | checksum of the release | `script/install.sh` |

## Outbound connections

| To | Trust | Code |
| --- | --- | --- |
| Wallbox, Modbus TCP | none by protocol | `internal/keba/device.go`, go-modbus |
| MQTT broker | plain by default; TLS verified unless `MQTT_TLS_INSECURE` | `internal/config/config.go` |

## Expected from libraries

| Module | Expectation |
| --- | --- |
| go-modbus | an answer never panics and never exceeds one frame; a mismatch closes the connection |
| go-bridgeui | no route answers without the password when one is set; a foreign page cannot trigger a write; no registered secret in a report |
| go-hamqtt, go-mqtt | retained commands are not executed; packet sizes are limited |

## Checks that already run

| Check | Covers | Does not cover |
| --- | --- | --- |
| gosec through golangci-lint, CodeQL (Go), govulncheck, go-licenses | data flow in Go, advisories | shell scripts |
| `internal/coordinator/coordinator_test.go` | the daemon against a simulated wallbox | hostile answers |
| Fuzz tests | none in this repository | command payloads, decoding |

## Accepted by decision

| Decision | Where it is recorded |
| --- | --- |
| Whoever may publish on the broker can use the commands and the maintenance topics | `config-template.yaml`, `MQTT_MAINTENANCE` |
| Without credentials the page is open to every permitted peer, writes included | go-bridgeui's audit profile |
| Failed logins are not throttled, plain HTTP | go-bridgeui's audit profile |

## Slices

Topic letters are those of the method's catalogue: A authentication, C
browsers, D network position, E parsers, F injection, G files, I secrets, J
concurrency, K supply chain, L MQTT bridges.

| # | Slice | Files | Topics | Last audit |
| --- | --- | --- | --- | --- |
| 1 | Commands, polling, wallbox | `internal/coordinator/`, `internal/keba/`, `internal/evcc/`, `internal/hass/`, `internal/state/`, `cmd/` | E, F, J, L | 2026-12-30, `c4e0d22` |
| 2 | Web page, reports, configuration | `internal/web/`, `internal/diag/`, `internal/config/`, `internal/coordinator/web.go`, `diag.go` | A, C, D, F, G, I | 2026-12-30, `c4e0d22` |
| 3 | Delivery | `.github/`, `script/`, `addon/`, `Dockerfile`, `Makefile` | K | 2026-12-30, `c4e0d22` |
