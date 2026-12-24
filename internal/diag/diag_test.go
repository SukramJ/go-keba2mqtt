// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package diag

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"
	"sukramj.dev/go-modbus"
	"sukramj.dev/go-modbus/protocol"
	"sukramj.dev/go-mqtt"
	mqttprotocol "sukramj.dev/go-mqtt/protocol"

	"github.com/SukramJ/go-keba2mqtt/internal/config"
	"github.com/SukramJ/go-keba2mqtt/internal/evcc"
	"github.com/SukramJ/go-keba2mqtt/internal/keba"
)

func failed(kind diagreport.Kind, step string) *diagreport.Report {
	return &diagreport.Report{Kind: kind, Steps: []diagreport.Step{{Name: step, Result: diagreport.StepFailed}}}
}

// Each code from the error its signal carries (the table in
// notes/diagreport-facts.md).
func TestClassifyGolden(t *testing.T) {
	t.Parallel()
	readErr := func(err error) error { return fmt.Errorf("read 1000 (Charging state): %w", err) }
	dial := fmt.Errorf("modbus: dial 192.0.2.1:502: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
	cases := []struct {
		name string
		r    *diagreport.Report
		err  error
		want diagreport.Code
	}{
		{"config", failed(diagreport.KindStartup, StepConfig), &config.ValidationError{Issues: []string{"MODBUS_IP is required"}}, diagreport.CodeConfigInvalid},
		{"mqtt tls", failed(diagreport.KindStartup, StepMQTTTLS), fmt.Errorf("config: MQTT_TLS_CA: %w", mqtt.ErrInvalidCAFile), diagreport.CodeMQTTTLS},
		{"mqtt auth", failed(diagreport.KindStartup, StepMQTT), &mqtt.ReasonError{Code: mqttprotocol.NotAuthorized}, diagreport.CodeMQTTAuthRefused},
		{"mqtt dial", failed(diagreport.KindStartup, StepMQTT), &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, diagreport.CodeMQTTUnreachable},
		{"connect refused", failed(diagreport.KindStartup, StepConnect), dial, CodeModbusUnreachable},
		{"connect timeout", failed(diagreport.KindConnection, StepConnect), fmt.Errorf("modbus: dial 192.0.2.1:502: %w: i/o timeout", os.ErrDeadlineExceeded), CodeModbusUnreachable},
		{"request timeout", failed(diagreport.KindConnection, "poll-now"), readErr(fmt.Errorf("modbus: read header: %w", os.ErrDeadlineExceeded)), CodeModbusTimeout},
		{"dropped", failed(diagreport.KindConnection, "poll-now"), readErr(modbus.ErrNotConnected), CodeModbusUnreachable},
		{"eof", failed(diagreport.KindConnection, "poll-now"), readErr(fmt.Errorf("modbus: read header: %w", io.EOF)), CodeModbusUnreachable},
		{"unit", failed(diagreport.KindStartup, StepStatic), readErr(fmt.Errorf("%w: got 1, want 255", modbus.ErrUnitMismatch)), CodeModbusUnitMismatch},
		{"tid", failed(diagreport.KindConnection, "poll-now"), readErr(modbus.ErrTIDMismatch), CodeModbusBadResponse},
		{"illegal address", failed(diagreport.KindConnection, "poll-config"), readErr(&protocol.ExceptionError{Function: 0x83, ExceptionCode: protocol.ExceptionIllegalDataAddress}), CodeModbusIllegalAddress},
		{"exception", failed(diagreport.KindCommand, StepCommand), &protocol.ExceptionError{Function: 0x86, ExceptionCode: protocol.ExceptionSlaveDeviceFailure}, CodeModbusException},
		{"value", failed(diagreport.KindCommand, StepCommand), &Refusal{Event: EventSetRejected, Cause: fmt.Errorf("%w: charging_current=99", keba.ErrValue)}, CodeCommandValueInvalid},
		{"evcc", failed(diagreport.KindCommand, StepCommand), &Refusal{Event: EventSetRejected, Cause: fmt.Errorf("%w: phases", evcc.ErrCommand)}, CodeCommandValueInvalid},
		{"unknown item", failed(diagreport.KindCommand, StepCommand), &Refusal{Event: EventSetRejected, Cause: keba.ErrUnknownItem}, diagreport.CodeCommandUnroutable},
		{"queue", failed(diagreport.KindCommand, StepCommand), &Refusal{Event: EventQueueFullDrop}, CodeCommandQueueFull},
		{"not ready", failed(diagreport.KindCommand, StepCommand), &Refusal{Event: EventSetRejected, Cause: Mark(ErrNotReady, errors.New("coordinator: not initialised yet"))}, CodeWallboxNotReady},
	}
	catalog := Catalog()
	for _, tc := range cases {
		code, _, ok := Classify(tc.r, tc.err)
		if !ok {
			code = diagreport.CodeInternal
		}
		if code != tc.want {
			t.Errorf("%s: code %s, want %s", tc.name, code, tc.want)
		}
		if _, known := catalog[code]; !known && diagreport.CommonCatalog()[code].Code == "" {
			t.Errorf("%s: %s in no catalog", tc.name, code)
		}
	}
}

// The unit-id probe that found another unit overrides what a wrong unit
// id explains, and only that.
func TestProbeOverride(t *testing.T) {
	t.Parallel()
	r := failed(diagreport.KindStartup, StepStatic)
	r.Findings = []diagreport.Finding{{
		Check: CheckUnitProbe, Result: diagreport.FindingWarn, Detail: "unit 255 answers, MODBUS_UNIT_ID is 1",
		Attrs: []diagreport.Attr{{Key: "answering", Value: "255"}},
	}}
	for _, err := range []error{
		fmt.Errorf("modbus: read header: %w", os.ErrDeadlineExceeded),
		&protocol.ExceptionError{Function: 0x83, ExceptionCode: protocol.ExceptionGatewayTargetFailed},
	} {
		if code, ev, _ := Classify(r, err); code != CodeModbusUnitMismatch || !strings.Contains(ev[0], "unit 255") {
			t.Errorf("%v: %s %v", err, code, ev)
		}
	}
	if code, _, _ := Classify(r, &protocol.ExceptionError{Function: 0x83, ExceptionCode: protocol.ExceptionIllegalDataAddress}); code != CodeModbusIllegalAddress {
		t.Errorf("illegal address overridden: %s", code)
	}
}

func TestDeviceCodeUnmapped(t *testing.T) {
	t.Parallel()
	r := &diagreport.Report{Kind: diagreport.KindDevice, Device: &diagreport.DeviceProfile{Known: true, Capabilities: []diagreport.Capability{
		{Key: "1004", Mapping: "cable_state", Value: "9", Coverage: diagreport.CoverageUnknown},
	}}}
	if code, ev, ok := Classify(r, nil); !ok || code != CodeValueUnmapped || len(ev) != 1 {
		t.Errorf("code %s %v", code, ev)
	}
	r.Device.Known = false
	if _, _, ok := Classify(r, nil); ok {
		t.Error("an unknown model is the built-in device-unsupported")
	}
}

// A Modbus event becomes a message head: never a value, never the address.
func TestTrafficMessages(t *testing.T) {
	t.Parallel()
	tr := NewTraffic(nil)
	start := time.Now()
	tr.Observe(modbus.Event{
		Kind: modbus.EventRequest, Addr: "192.0.2.7:502", Start: start, Duration: 30 * time.Millisecond,
		Function: protocol.FCWriteSingleRegister, UnitID: 255, TransactionID: 9, Address: 5004, Quantity: 1, Sent: true,
		Err: &protocol.ExceptionError{Function: 0x86, ExceptionCode: 0x02}, Exception: 0x02,
	})
	tr.Observe(modbus.Event{Kind: modbus.EventConnected, Addr: "192.0.2.7:502", Start: start})
	ms := tr.Messages(start.Add(-time.Second))
	if len(ms) != 2 {
		t.Fatalf("messages = %+v", ms)
	}
	m := ms[0]
	if m.Method != "write_single" || m.Resource != "unit 255 register 5004 ×1" || m.Status != "exception 0x02" || m.Channel != "modbus" {
		t.Errorf("message = %+v", m)
	}
	for _, m := range ms {
		if strings.Contains(fmt.Sprint(m), "192.0.2.7") {
			t.Errorf("message names the address: %+v", m)
		}
	}
	if got := tr.Messages(start.Add(time.Hour)); len(got) != 0 {
		t.Errorf("since the future: %+v", got)
	}
	for range trafficSize + 5 {
		tr.Observe(modbus.Event{Kind: modbus.EventRequest, Start: start})
	}
	if n := len(tr.Since(time.Time{})); n != trafficSize {
		t.Errorf("ring holds %d", n)
	}
}

// Two failed polls in a row make one report; the run's later failures
// and the recovery none; a new run reports again.
func TestAttemptsFailAfter(t *testing.T) {
	t.Parallel()
	store := openStore(t)
	var completed int
	a := &Attempts{Store: store, FailAfter: 2, Complete: func(*diagreport.Recorder, error, time.Time) { completed++ }}
	fail := errors.New("boom")
	run := func(err error) { a.Attempt(Attempt{Step: "poll-now", Quiet: true})(err) }
	run(fail)
	if n := len(store.List(diagreport.KindConnection)); n != 0 {
		t.Fatalf("one failure reported: %d", n)
	}
	run(fail)
	run(fail)
	run(nil)
	if n := len(store.List(diagreport.KindConnection)); n != 1 || completed != 1 {
		t.Fatalf("reports %d, completed %d", n, completed)
	}
	run(fail)
	run(fail)
	if n := len(store.List(diagreport.KindConnection)); n != 2 {
		t.Fatalf("second run: %d", n)
	}
	var nilA *Attempts
	nilA.Attempt(Attempt{Step: "x"})(fail)
}

func TestProbeCandidates(t *testing.T) {
	t.Parallel()
	if got := ProbeCandidates(1); !slices.Equal(got, []byte{1, 255, 0}) {
		t.Errorf("1: %v", got)
	}
	if got := ProbeCandidates(255); !slices.Equal(got, []byte{255, 1, 0}) {
		t.Errorf("255: %v", got)
	}
}

func TestDir(t *testing.T) {
	t.Parallel()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if got := Dir(env(map[string]string{"KEBA_DATA_DIR": "data", "HOME": "h"})); got != filepath.Join("data", "diagreports") {
		t.Errorf("data dir: %s", got)
	}
	if got := Dir(env(map[string]string{"XDG_STATE_HOME": "s"})); got != filepath.Join("s", "keba2mqtt", "diagreports") {
		t.Errorf("xdg: %s", got)
	}
	if got := Dir(env(map[string]string{"HOME": "h"})); got != filepath.Join("h", ".local", "state", "keba2mqtt", "diagreports") {
		t.Errorf("home: %s", got)
	}
	if got := Dir(env(nil)); got != "" {
		t.Errorf("none: %s", got)
	}
}

// Describe names the typed fields a step's error carries.
func TestDescribe(t *testing.T) {
	t.Parallel()
	d := Describe(fmt.Errorf("write 5016: %w", &protocol.ExceptionError{Function: 0x86, ExceptionCode: 0x03}))
	if d == nil || d.Class != "ExceptionError" || d.Status != "0x03" || d.Code != "FC06" {
		t.Errorf("exception: %+v", d)
	}
	if d := Describe(fmt.Errorf("x: %w", modbus.ErrUnitMismatch)); d == nil || d.Class != "ErrUnitMismatch" {
		t.Errorf("unit: %+v", d)
	}
	if d := Describe(errors.New("plain")); d != nil {
		t.Errorf("plain: %+v", d)
	}
}

func openStore(t *testing.T) *diagreport.Store {
	t.Helper()
	s, err := diagreport.Open(diagreport.Options{Catalog: Catalog(), Classifiers: []diagreport.Classifier{Classify}, Describe: Describe})
	if err != nil {
		t.Fatal(err)
	}
	return s
}
