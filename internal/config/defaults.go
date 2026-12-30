// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package config

import "strings"

// Defaults applied when the YAML (and the environment) omit a field.
const (
	DefaultModbusPort          = 502
	DefaultModbusUnitID        = 255
	DefaultModbusTimeout       = 5
	DefaultModbusReadInterval  = 500 // ms, guide §2
	DefaultModbusWriteInterval = 5   // s, guide §2

	DefaultMQTTPort = 1883
	// DefaultMQTTTopic is the instance name when MQTT_TOPIC is unset.
	DefaultMQTTTopic         = "keba"
	DefaultMQTTMaintenance   = true
	DefaultMQTTStatsInterval = 60

	DefaultHASSBaseTopic      = "homeassistant"
	DefaultHASSBirthGracetime = 15

	// The `now` group is ~17 registers at one per 0.5 s, so a full read
	// takes ~9 s; 10 s keeps the loop busy without falling behind.
	DefaultRefreshNow    = 10
	DefaultRefreshConfig = 60
	DefaultRefreshStatic = 3600

	// DefaultFailsafeKeepaliveMaxAge is the longest failsafe timeout the
	// P40 can be set to (register 5018, 5..600 s): the bridge covers for a
	// silent controller no longer than the wallbox itself could.
	DefaultFailsafeKeepaliveMaxAge = 600 // s

	DefaultWebBind  = "127.0.0.1:8080"
	DefaultLanguage = "en"
)

// applyDefaults fills in the documented defaults. For fields whose zero
// value is itself legal (or must be refused by Validate rather than
// silently replaced), key presence in raw decides — not the zero value.
// raw is the merged file and environment, its keys as [canonicalKeys]
// spells them.
func applyDefaults(c *Config, raw map[string]any) {
	has := func(key string) bool {
		_, ok := raw[key]
		return ok
	}
	if !has("MODBUS_PORT") {
		c.ModbusPort = DefaultModbusPort
	}
	if !has("MODBUS_UNIT_ID") {
		c.ModbusUnitID = DefaultModbusUnitID
	}
	if !has("MODBUS_TIMEOUT") {
		c.ModbusTimeout = DefaultModbusTimeout
	}
	if !has("MODBUS_READ_INTERVAL") {
		c.ModbusReadInterval = DefaultModbusReadInterval
	}
	if !has("MODBUS_WRITE_INTERVAL") {
		c.ModbusWriteInterval = DefaultModbusWriteInterval
	}
	if !has("MQTT_PORT") {
		c.MQTTPort = DefaultMQTTPort
		if c.MQTTTLS {
			c.MQTTPort = mqttDefaultTLSPort
		}
	}
	if c.MQTTTopic == "" {
		c.MQTTTopic = DefaultMQTTTopic
	}
	if !has("MQTT_MAINTENANCE") {
		c.MQTTMaintenance = DefaultMQTTMaintenance
	}
	if !has("MQTT_STATS_INTERVAL") {
		c.MQTTStatsInterval = DefaultMQTTStatsInterval
	}
	c.HASSBaseTopic = NormalizeHASSBaseTopic(c.HASSBaseTopic)
	// No default of its own: empty leaves the birth topic to go-hamqtt.
	c.HASSBirthTopic = strings.TrimSpace(c.HASSBirthTopic)
	if !has("HASS_BIRTH_GRACETIME") {
		c.HASSBirthGracetime = DefaultHASSBirthGracetime
	}
	if !has("REFRESH_NOW") {
		c.RefreshNow = DefaultRefreshNow
	}
	if !has("REFRESH_CONFIG") {
		c.RefreshConfig = DefaultRefreshConfig
	}
	if !has("REFRESH_STATIC") {
		c.RefreshStatic = DefaultRefreshStatic
	}
	if !has("FAILSAFE_KEEPALIVE_MAX_AGE") {
		c.FailsafeKeepaliveMaxAge = DefaultFailsafeKeepaliveMaxAge
	}
	if c.WebBind == "" {
		c.WebBind = DefaultWebBind
	}
	c.WebAllowedHosts = normalizeList(c.WebAllowedHosts)
	c.WebTrustedProxies = normalizeList(c.WebTrustedProxies)
	c.WebAllowedPeers = normalizeList(c.WebAllowedPeers)
	if c.Language == "" {
		c.Language = DefaultLanguage
	}
}

// normalizeList trims every entry and drops the empty ones; an empty
// result is nil.
func normalizeList(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// NormalizeHASSBaseTopic trims a trailing slash off the Home Assistant
// discovery prefix and applies [DefaultHASSBaseTopic] to an empty value.
//
// The prefix is a PREFIX: every consumer appends "/<something>", and a
// value written "homeassistant/" would otherwise put the discovery document
// below "homeassistant//device/". An empty topic level is legal and
// distinct, so Home Assistant would never see it.
func NormalizeHASSBaseTopic(s string) string {
	s = strings.TrimRight(s, "/")
	if s == "" {
		return DefaultHASSBaseTopic
	}
	return s
}
