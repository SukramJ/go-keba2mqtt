// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package config

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeEnv struct{ vars map[string]string }

func (f fakeEnv) LookupEnv(k string) (string, bool) {
	v, ok := f.vars[k]
	return v, ok
}

func (f fakeEnv) Environ() []string {
	out := make([]string, 0, len(f.vars))
	for k, v := range f.vars {
		out = append(out, k+"="+v)
	}
	return out
}

const minimumYAML = "MODBUS_IP: 192.168.1.50\nMQTT_SERVER: localhost\n"

func TestDefaultsFollowTheSpec(t *testing.T) {
	t.Parallel()
	c, err := Load(strings.NewReader(minimumYAML), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.ModbusPort != 502 || c.ModbusUnitID != 255 {
		t.Errorf("modbus defaults %d/%d, want 502/255 (guide §2)", c.ModbusPort, c.ModbusUnitID)
	}
	if c.ModbusReadIntervalDuration().Milliseconds() != 500 || c.ModbusWriteIntervalDuration().Seconds() != 5 {
		t.Errorf("intervals %v/%v, want 500ms/5s (guide §2)", c.ModbusReadIntervalDuration(), c.ModbusWriteIntervalDuration())
	}
	if c.MQTTTopic != "keba" || c.MQTTPort != 1883 || c.MQTTBrokerURL() != "tcp://localhost" {
		t.Errorf("mqtt defaults %q/%d/%q", c.MQTTTopic, c.MQTTPort, c.MQTTBrokerURL())
	}
	if c.RFIDEnable || c.EVCCEnable || c.FailsafeKeepalive != 0 || c.HASSEnable || c.WebEnable {
		t.Error("an opt-in feature is on by default")
	}
	if c.FailsafeKeepaliveMaxAgeDuration() != 10*time.Minute {
		t.Errorf("keepalive maximum age %v, want 10m", c.FailsafeKeepaliveMaxAgeDuration())
	}
	if !c.MQTTMaintenance || c.MQTTStatsInterval != 60 || c.HASSBaseTopic != "homeassistant" {
		t.Errorf("maintenance/hass defaults: %v/%d/%q", c.MQTTMaintenance, c.MQTTStatsInterval, c.HASSBaseTopic)
	}
}

func TestTLSDefaultPort(t *testing.T) {
	t.Parallel()
	c, err := Load(strings.NewReader(minimumYAML+"MQTT_TLS: true\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.MQTTPort != 8883 || c.MQTTBrokerURL() != "tls://localhost" {
		t.Errorf("TLS: port %d url %q", c.MQTTPort, c.MQTTBrokerURL())
	}
	c, err = Load(strings.NewReader(minimumYAML+"MQTT_TLS: true\nMQTT_PORT: 8884\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.MQTTBrokerURL() != "tls://localhost:8884" {
		t.Errorf("TLS custom port url %q", c.MQTTBrokerURL())
	}
}

func TestEnvOverrides(t *testing.T) {
	t.Parallel()
	env := fakeEnv{vars: map[string]string{
		"KEBA_MODBUS_IP":          "10.0.0.5",
		"KEBA_MODBUS_UNIT_ID":     " 1",
		"KEBA_EVCC_ENABLE":        "true",
		"KEBA_MQTT_PASSWORD":      "007",
		"KEBA_MQTT_TOPIC":         "0055",
		"KEBA_FAILSAFE_KEEPALIVE": "30",
		"OTHER_VAR":               "ignored",
	}}
	c, err := Load(strings.NewReader(minimumYAML), env)
	if err != nil {
		t.Fatal(err)
	}
	if c.ModbusIP != "10.0.0.5" || c.ModbusUnitID != 1 || !c.EVCCEnable || c.FailsafeKeepalive != 30 {
		t.Errorf("overrides not applied: %+v", c)
	}
	if c.MQTTPassword != "007" || c.MQTTTopic != "0055" {
		t.Errorf("string fields coerced: %q %q", c.MQTTPassword, c.MQTTTopic)
	}
}

func TestExplicitZeroIsValidatedNotDefaulted(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"REFRESH_NOW", "refresh_now", "MODBUS_TIMEOUT", "MODBUS_READ_INTERVAL"} {
		_, err := Load(strings.NewReader(minimumYAML+key+": 0\n"), nil)
		if _, ok := errors.AsType[*ValidationError](err); !ok {
			t.Errorf("%s: 0 → %v, want a validation error", key, err)
		}
	}
	c, err := Load(strings.NewReader(minimumYAML+"MQTT_STATS_INTERVAL: 0\nHASS_BIRTH_GRACETIME: 0\n"), nil)
	if err != nil || c.MQTTStatsInterval != 0 || c.HASSBirthGracetime != 0 {
		t.Errorf("explicit legal zeros: %v / %+v", err, c)
	}
}

// yaml.v3 compares a key with the yaml tag exactly, so a key in lower case
// has to be turned into the documented spelling before the values are read.
func TestLowerCaseKeysAreBound(t *testing.T) {
	t.Parallel()
	yaml := minimumYAML + "evcc_enable: true\nrefresh_now: 20\nModbus_Port: 1502\nmqtt_topic: garage\n"
	c, err := Load(strings.NewReader(yaml), fakeEnv{vars: map[string]string{"KEBA_rfid_enable": "true"}})
	if err != nil {
		t.Fatal(err)
	}
	if !c.EVCCEnable || c.RefreshNow != 20 || c.ModbusPort != 1502 || c.MQTTTopic != "garage" || !c.RFIDEnable {
		t.Errorf("lower-case keys dropped: evcc=%v refresh_now=%d port=%d topic=%q rfid=%v",
			c.EVCCEnable, c.RefreshNow, c.ModbusPort, c.MQTTTopic, c.RFIDEnable)
	}
}

// Of two spellings of one key neither can be preferred.
func TestKeyInTwoSpellingsIsRefused(t *testing.T) {
	t.Parallel()
	_, err := Load(strings.NewReader(minimumYAML+"refresh_now: 20\nREFRESH_NOW: 30\n"), nil)
	if _, ok := errors.AsType[*ValidationError](err); !ok || !strings.Contains(err.Error(), "REFRESH_NOW is set more than once") {
		t.Errorf("err = %v, want a validation error naming REFRESH_NOW", err)
	}
}

// The environment wins over the file, whatever the file's spelling.
func TestEnvWinsOverLowerCaseKey(t *testing.T) {
	t.Parallel()
	c, err := Load(strings.NewReader(minimumYAML+"refresh_now: 20\n"), fakeEnv{vars: map[string]string{"KEBA_REFRESH_NOW": "30"}})
	if err != nil || c.RefreshNow != 30 {
		t.Errorf("cfg = %+v, err = %v, want REFRESH_NOW 30", c, err)
	}
}

func TestValidationAggregates(t *testing.T) {
	t.Parallel()
	_, err := Load(strings.NewReader("MODBUS_PORT: 0\nLANGUAGE: fr\nMQTT_TOPIC: \"a/#\"\nFAILSAFE_KEEPALIVE: 2\n"), nil)
	v, ok := errors.AsType[*ValidationError](err)
	if !ok {
		t.Fatalf("got %v", err)
	}
	for _, want := range []string{"MODBUS_IP", "MQTT_SERVER", "MODBUS_PORT", "LANGUAGE", "MQTT_TOPIC", "FAILSAFE_KEEPALIVE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %s in %v", want, v.Issues)
		}
	}
}

func TestFailsafeKeepaliveMaxAge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		yaml string
		want int // -1: refused
	}{
		{"FAILSAFE_KEEPALIVE: 30\n", 600},
		{"FAILSAFE_KEEPALIVE: 600\n", 600},
		{"FAILSAFE_KEEPALIVE: 30\nFAILSAFE_KEEPALIVE_MAX_AGE: 0\n", 0},
		{"FAILSAFE_KEEPALIVE: 30\nFAILSAFE_KEEPALIVE_MAX_AGE: 30\n", 30},
		{"FAILSAFE_KEEPALIVE: 30\nFAILSAFE_KEEPALIVE_MAX_AGE: 29\n", -1},
		{"FAILSAFE_KEEPALIVE_MAX_AGE: -1\n", -1},
		{"FAILSAFE_KEEPALIVE_MAX_AGE: 86401\n", -1},
	} {
		c, err := Load(strings.NewReader(minimumYAML+tc.yaml), nil)
		switch {
		case tc.want < 0:
			if err == nil || !strings.Contains(err.Error(), "FAILSAFE_KEEPALIVE_MAX_AGE") {
				t.Errorf("%q: err = %v, want it to name the key", tc.yaml, err)
			}
		case err != nil || c.FailsafeKeepaliveMaxAge != tc.want:
			t.Errorf("%q: %+v, %v, want %d", tc.yaml, c, err, tc.want)
		}
	}
}

func TestWebValidation(t *testing.T) {
	t.Parallel()
	if _, err := Load(strings.NewReader(minimumYAML+"WEB_ENABLE: true\nWEB_USER: a\n"), nil); err == nil {
		t.Error("half basic-auth accepted")
	}
	if _, err := Load(strings.NewReader(minimumYAML+"WEB_ENABLE: false\nWEB_BIND: garbage\n"), nil); err != nil {
		t.Errorf("disabled web validated: %v", err)
	}
	if _, err := Load(strings.NewReader(minimumYAML+"WEB_ENABLE: true\nWEB_BIND: 0.0.0.0:99999\n"), nil); err == nil {
		t.Error("bad port accepted")
	}
}

func TestWebAccessLists(t *testing.T) {
	t.Parallel()
	c, err := Load(strings.NewReader(minimumYAML), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.WebAllowedHosts)+len(c.WebTrustedProxyPrefixes())+len(c.WebAllowedPeerPrefixes()) != 0 {
		t.Errorf("a web access list is set by default: %+v", c)
	}

	// From the file as lists, from the environment separated by commas; a
	// bare address is a prefix with that one address.
	for name, load := range map[string]func() (*Config, error){
		"file": func() (*Config, error) {
			return Load(strings.NewReader(minimumYAML+`WEB_ENABLE: true
WEB_ALLOWED_HOSTS: [nas.local, " bridge "]
WEB_TRUSTED_PROXIES: ["172.30.32.2/32"]
WEB_ALLOWED_PEERS: ["192.168.1.0/24", "fd00::1"]
`), nil)
		},
		"environment": func() (*Config, error) {
			return Load(strings.NewReader(minimumYAML), fakeEnv{vars: map[string]string{
				"KEBA_WEB_ENABLE":          "true",
				"KEBA_WEB_ALLOWED_HOSTS":   " nas.local, bridge ,,",
				"KEBA_WEB_TRUSTED_PROXIES": "172.30.32.2",
				"KEBA_WEB_ALLOWED_PEERS":   "192.168.1.0/24,fd00::1",
			}})
		},
	} {
		c, err := load()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !slices.Equal(c.WebAllowedHosts, []string{"nas.local", "bridge"}) {
			t.Errorf("%s: WEB_ALLOWED_HOSTS = %q", name, c.WebAllowedHosts)
		}
		if got := c.WebTrustedProxyPrefixes(); len(got) != 1 || got[0].String() != "172.30.32.2/32" {
			t.Errorf("%s: WEB_TRUSTED_PROXIES = %v", name, got)
		}
		if got := c.WebAllowedPeerPrefixes(); len(got) != 2 || got[0].String() != "192.168.1.0/24" || got[1].String() != "fd00::1/128" {
			t.Errorf("%s: WEB_ALLOWED_PEERS = %v", name, got)
		}
	}
}

func TestWebAccessListValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ key, value string }{
		{"WEB_ALLOWED_HOSTS", "http://nas.local"},
		{"WEB_ALLOWED_HOSTS", "nas.local:8080"},
		{"WEB_ALLOWED_HOSTS", "*.local"},
		{"WEB_TRUSTED_PROXIES", "proxy.local"},
		{"WEB_TRUSTED_PROXIES", "172.30.32.2/33"},
		{"WEB_ALLOWED_PEERS", "192.168.1"},
	} {
		env := fakeEnv{vars: map[string]string{"KEBA_WEB_ENABLE": "true", "KEBA_" + tc.key: tc.value}}
		_, err := Load(strings.NewReader(minimumYAML), env)
		refused, ok := errors.AsType[*ValidationError](err)
		if !ok || !strings.Contains(err.Error(), tc.key) || !strings.Contains(err.Error(), tc.value) {
			t.Errorf("%s=%s: %v, want a validation error naming both", tc.key, tc.value, err)
			continue
		}
		if refused.Config == nil || refused.Config.MQTTServer != "localhost" {
			t.Errorf("%s=%s: the error does not carry the refused configuration", tc.key, tc.value)
		}
	}
	for _, host := range []string{"nas", "nas_1.fritz.box", "192.168.1.5", "::1"} {
		env := fakeEnv{vars: map[string]string{"KEBA_WEB_ENABLE": "true", "KEBA_WEB_ALLOWED_HOSTS": host}}
		if _, err := Load(strings.NewReader(minimumYAML), env); err != nil {
			t.Errorf("WEB_ALLOWED_HOSTS=%s: %v", host, err)
		}
	}
}

func TestHASSBaseTopicNormalised(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"homeassistant/": "homeassistant", "ha//": "ha", "": "homeassistant", "/": "homeassistant"} {
		if got := NormalizeHASSBaseTopic(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

func TestTemplateLoads(t *testing.T) {
	t.Parallel()
	f, err := os.Open("../../config-template.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c, err := Load(f, nil)
	if err != nil {
		t.Fatalf("config-template.yaml does not load: %v", err)
	}
	if c.ModbusUnitID != 255 || c.MQTTTopic != DefaultMQTTTopic {
		t.Errorf("template drifted: unit %d topic %q", c.ModbusUnitID, c.MQTTTopic)
	}
}

func TestLocate(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	if _, ok := Locate(fakeEnv{}); ok {
		t.Fatal("found a config in an empty directory")
	}
	if err := os.WriteFile(ConfigFile, []byte(minimumYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if p, ok := Locate(fakeEnv{}); !ok || !strings.HasSuffix(p, ConfigFile) {
		t.Fatalf("Locate = %q/%v", p, ok)
	}
}

// TestHASSBirthTopic: unset is empty (go-hamqtt's default applies), a value
// is taken trimmed from the file or the environment, and a wildcard or a
// NUL is refused naming the key.
func TestHASSBirthTopic(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		yaml string
		env  map[string]string
		want string
	}{
		{"unset", "", nil, ""},
		{"blank", "HASS_BIRTH_TOPIC: \"  \"\n", nil, ""},
		{"file", "HASS_BIRTH_TOPIC: \" ha/lifecycle \"\n", nil, "ha/lifecycle"},
		{"environment", "", map[string]string{"KEBA_HASS_BIRTH_TOPIC": "ha/lifecycle"}, "ha/lifecycle"},
	} {
		c, err := Load(strings.NewReader(minimumYAML+tc.yaml), fakeEnv{vars: tc.env})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if c.HASSBirthTopic != tc.want {
			t.Errorf("%s: HASS_BIRTH_TOPIC = %q, want %q", tc.name, c.HASSBirthTopic, tc.want)
		}
	}
	for _, bad := range []string{"homeassistant/#", "ha/+/status", "ha/\x00"} {
		_, err := Load(strings.NewReader(minimumYAML), fakeEnv{vars: map[string]string{"KEBA_HASS_BIRTH_TOPIC": bad}})
		if err == nil || !strings.Contains(err.Error(), "HASS_BIRTH_TOPIC") {
			t.Errorf("HASS_BIRTH_TOPIC %q: err = %v, want a refusal naming the key", bad, err)
		}
	}
}
