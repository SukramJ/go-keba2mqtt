// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package diag

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"

	"github.com/SukramJ/go-keba2mqtt/internal/config"
	"github.com/SukramJ/go-keba2mqtt/internal/keba"
	"github.com/SukramJ/go-keba2mqtt/internal/version"
)

// Repository is where issues about this bridge go.
const Repository = "SukramJ/go-keba2mqtt"

// Dir is the directory the reports are kept in: <data>/diagreports, where
// data is KEBA_DATA_DIR (the add-on sets /data), else the XDG state
// directory. Empty when none can be found: the reports then stay in memory.
func Dir(getenv func(string) string) string {
	if d := getenv(config.EnvPrefix + "DATA_DIR"); d != "" {
		return filepath.Join(d, "diagreports")
	}
	if d := getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, config.AppDirName, "diagreports")
	}
	if home := getenv("HOME"); home != "" {
		return filepath.Join(home, ".local", "state", config.AppDirName, "diagreports")
	}
	return ""
}

// Install names how the bridge runs: the Home Assistant add-on (the
// Supervisor sets SUPERVISOR_TOKEN), a container, or a plain binary.
func Install(getenv func(string) string, exists func(string) bool) string {
	switch {
	case getenv("SUPERVISOR_TOKEN") != "":
		return "addon"
	case exists("/.dockerenv") || exists("/run/.containerenv"):
		return "container"
	default:
		return "binary"
	}
}

// Bridge names this build for the reports.
func Bridge() diagreport.Bridge {
	return diagreport.Bridge{
		Name:       config.AppDirName,
		Version:    version.Version,
		Commit:     version.Commit,
		Install:    Install(os.Getenv, fileExists),
		Repository: Repository,
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// Environment is the configuration as a report shows it: its shape and
// the switches that change behaviour, never a password, an address or a
// name. cfg nil (no configuration yet) yields nothing but the uptime;
// firmware is the wallbox's once known.
func Environment(cfg func() *config.Config, firmware func() string) func() []diagreport.Attr {
	start := time.Now()
	return func() []diagreport.Attr {
		out := make([]diagreport.Attr, 0, 24)
		out = append(out, diagreport.Attr{Key: "uptime", Value: time.Since(start).Round(time.Second).String()})
		if fw := firmware(); fw != "" {
			out = append(out, diagreport.Attr{Key: "firmware", Value: fw})
		}
		c := cfg()
		if c == nil {
			return out
		}
		b := strconv.FormatBool
		n := strconv.Itoa
		return append(out,
			diagreport.Attr{Key: "modbus_port", Value: n(c.ModbusPort)},
			diagreport.Attr{Key: "modbus_unit_id", Value: n(int(c.ModbusUnitID))},
			diagreport.Attr{Key: "modbus_timeout", Value: c.ModbusTimeoutDuration().String()},
			diagreport.Attr{Key: "modbus_read_interval", Value: c.ModbusReadIntervalDuration().String()},
			diagreport.Attr{Key: "modbus_write_interval", Value: c.ModbusWriteIntervalDuration().String()},
			diagreport.Attr{Key: "refresh_now", Value: c.RefreshNowDuration().String()},
			diagreport.Attr{Key: "refresh_config", Value: c.RefreshConfigDuration().String()},
			diagreport.Attr{Key: "refresh_static", Value: c.RefreshStaticDuration().String()},
			diagreport.Attr{Key: "rfid_enable", Value: b(c.RFIDEnable)},
			diagreport.Attr{Key: "evcc_enable", Value: b(c.EVCCEnable)},
			diagreport.Attr{Key: "failsafe_keepalive", Value: c.FailsafeKeepaliveDuration().String()},
			diagreport.Attr{Key: "mqtt_tls", Value: b(c.MQTTTLS)},
			diagreport.Attr{Key: "mqtt_tls_insecure", Value: b(c.MQTTTLSInsecure)},
			diagreport.Attr{Key: "mqtt_login", Value: b(c.MQTTLogin != "")},
			diagreport.Attr{Key: "mqtt_maintenance", Value: b(c.MQTTMaintenance)},
			diagreport.Attr{Key: "hass_enable", Value: b(c.HASSEnable)},
			diagreport.Attr{Key: "web_enable", Value: b(c.WebEnable)},
			diagreport.Attr{Key: "web_auth", Value: b(c.WebUser != "" || c.WebPassword != "")},
			diagreport.Attr{Key: "language", Value: c.Language},
			diagreport.Attr{Key: "debug", Value: b(c.Debug)},
		)
	}
}

// Secrets are the secret values of the running configuration the
// redactor must know: the passwords.
func Secrets(cfg *config.Config) []string {
	return []string{cfg.MQTTPassword, cfg.WebPassword}
}

// SecretKeys are the attribute keys that carry a secret, beside the
// redactor's own list.
var SecretKeys = []string{"password", "mqtt_password", "web_password", "token", "secret"}

// Identifiers are the configuration's identifying values the public
// variant hashes in every report: the wallbox's address, the broker, the
// accounts and the device name.
func Identifiers(cfg *config.Config) []string {
	return nonEmpty([]string{cfg.ModbusIP, cfg.MQTTServer, cfg.MQTTLogin, cfg.WebUser, cfg.DeviceName})
}

// nonEmpty drops empty identifiers.
func nonEmpty(ids []string) []string {
	out := ids[:0:0]
	for _, id := range ids {
		if strings.TrimSpace(id) != "" {
			out = append(out, id)
		}
	}
	return out
}

// ProbeCandidates are the unit ids the probe tries, the configured one
// first: the P40's factory setting 255, then 1 and 0, the values other
// tools and gateways default to (KEBA guide §2: range 0–255).
func ProbeCandidates(configured byte) []byte {
	out := []byte{configured}
	for _, u := range []byte{keba.DefaultUnitID, 1, 0} {
		if !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	return out
}
