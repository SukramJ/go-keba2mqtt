// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package diag

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/SukramJ/go-bridgeui/diagreport"
	"sukramj.dev/go-modbus"
	"sukramj.dev/go-modbus/protocol"
	"sukramj.dev/go-mqtt"
	mqttprotocol "sukramj.dev/go-mqtt/protocol"

	"github.com/SukramJ/go-keba2mqtt/internal/config"
	"github.com/SukramJ/go-keba2mqtt/internal/evcc"
	"github.com/SukramJ/go-keba2mqtt/internal/keba"
)

// The step names of the reports; Classify reads which one failed.
const (
	StepConfig  = "config"
	StepMQTTTLS = "mqtt-tls"
	StepMQTT    = "mqtt"
	// StepConnect is the TCP connection to the wallbox: the start's first
	// one, and the watchdog's reconnects in connection reports.
	StepConnect = "modbus-connect"
	// StepStatic is the start's first read of the identity registers.
	StepStatic = "static-read"
	// StepPoll is a poll group's read in connection reports ("poll-now",
	// "poll-config", "poll-static").
	StepPoll = "poll"
	// StepCommand is the one step of a command report.
	StepCommand = "command"
)

// CheckUnitProbe is the finding of the unit-id probe; its attribute
// "answering" lists the unit ids that answered, "configured" the
// configured one.
const CheckUnitProbe = "modbus-unit-probe"

// Subject is the wallbox's name in the reports and in its log records
// ("subject" attribute).
const Subject = "wallbox"

// Refusal is a command the bridge refused itself, named by its log event.
type Refusal struct {
	Event string
	// Cause is the parse error, when there is one.
	Cause error
}

func (r *Refusal) Error() string {
	if r.Cause != nil {
		return "refused: " + r.Event + ": " + r.Cause.Error()
	}
	return "refused: " + r.Event
}

func (r *Refusal) Unwrap() error { return r.Cause }

// The refusal events (coordinator).
const (
	EventSetRejected    = "coordinator.set_rejected"
	EventQueueFullDrop  = "coordinator.write_queue_full_dropped_oldest"
	EventValueUnmapped  = "coordinator.unmapped_value"
	EventWriteFailed    = "coordinator.write_failed"
	EventModbusObserved = "modbus.event"
)

// Classify reads this bridge's failures into its codes and the common
// ones: the start by its failed step, a poll or reconnect by its error and
// the unit-id probe, a command by its refusal or the wallbox's answer, a
// device profile by its unmapped values.
func Classify(r *diagreport.Report, err error) (diagreport.Code, []string, bool) {
	if r.Kind == diagreport.KindDevice && err == nil {
		return deviceCode(r)
	}
	if err == nil {
		return "", nil, false
	}
	switch r.Kind {
	case diagreport.KindStartup:
		switch failedStep(r) {
		case StepConfig:
			return diagreport.CodeConfigInvalid, configEvidence(err), true
		case StepMQTTTLS:
			return diagreport.CodeMQTTTLS, []string{err.Error()}, true
		case StepMQTT:
			return mqttCode(err)
		case StepConnect, StepStatic:
			return withProbe(r, err)
		}
	case diagreport.KindConnection:
		return withProbe(r, err)
	case diagreport.KindCommand:
		return commandCode(err)
	case diagreport.KindDiscovery, diagreport.KindDevice, diagreport.KindRecording:
		// The built-in rules'.
	}
	return "", nil, false
}

// withProbe classifies a Modbus failure; a unit-id probe that found
// another unit answering than the configured one overrides what a wrong
// unit id explains.
func withProbe(r *diagreport.Report, err error) (diagreport.Code, []string, bool) {
	code, ev, ok := ModbusCode(err)
	if other, detail := probeFoundOther(r); other && (!ok || UnitSuspect(err)) {
		return CodeModbusUnitMismatch, append([]string{detail}, err.Error()), true
	}
	return code, ev, ok
}

// UnitSuspect reports a failure a wrong unit id explains, the one the
// unit-id probe runs for: an answer for another unit, a gateway's
// "target failed to respond" or "path unavailable", or no answer at all.
func UnitSuspect(err error) bool {
	if ex, ok := errors.AsType[*protocol.ExceptionError](err); ok {
		return ex.ExceptionCode == protocol.ExceptionGatewayTargetFailed || ex.ExceptionCode == protocol.ExceptionGatewayPathUnavailable
	}
	code, _, ok := ModbusCode(err)
	return ok && (code == CodeModbusTimeout || code == CodeModbusUnitMismatch)
}

// probeFoundOther reports a unit-id probe finding that names an answering
// unit other than the configured one.
func probeFoundOther(r *diagreport.Report) (found bool, detail string) {
	for _, f := range r.Findings {
		if f.Check != CheckUnitProbe || f.Result == diagreport.FindingOK {
			continue
		}
		for _, a := range f.Attrs {
			if a.Key == "answering" && a.Value != "" && a.Value != "none" {
				return true, f.Detail
			}
		}
	}
	return false, ""
}

// deviceCode names a device profile with values the catalog does not map,
// for a model the bridge knows; the rest is the built-in rules'.
func deviceCode(r *diagreport.Report) (diagreport.Code, []string, bool) {
	if r.Device == nil || !r.Device.Known {
		return "", nil, false
	}
	var ev []string
	for i := range r.Device.Capabilities {
		c := &r.Device.Capabilities[i]
		if c.Coverage == diagreport.CoverageUnknown {
			ev = append(ev, c.Key+" "+c.Mapping+" = "+c.Value)
		}
	}
	if len(ev) == 0 {
		return "", nil, false
	}
	return CodeValueUnmapped, ev, true
}

// commandCode classifies a refused or failed command.
func commandCode(err error) (diagreport.Code, []string, bool) {
	ev := []string{err.Error()}
	if rf, ok := errors.AsType[*Refusal](err); ok && rf.Event == EventQueueFullDrop {
		return CodeCommandQueueFull, ev, true
	}
	switch {
	case errors.Is(err, keba.ErrValue), errors.Is(err, evcc.ErrCommand):
		return CodeCommandValueInvalid, ev, true
	case errors.Is(err, keba.ErrUnknownItem), errors.Is(err, keba.ErrNotWritable):
		return diagreport.CodeCommandUnroutable, ev, true
	case errors.Is(err, ErrNotReady):
		return CodeWallboxNotReady, ev, true
	}
	if _, ok := errors.AsType[*Refusal](err); ok {
		return diagreport.CodeCommandUnroutable, ev, true
	}
	return ModbusCode(err)
}

// ErrNotReady classes a command that arrived before the wallbox's
// identity was read; the coordinator's own sentinel wraps it.
var ErrNotReady = errors.New("wallbox identity not read yet")

// ModbusCode classifies an error of the Modbus path: the wallbox's
// exception first, then the frame checks, then the transport.
func ModbusCode(err error) (diagreport.Code, []string, bool) {
	ev := []string{err.Error()}
	if ex, ok := errors.AsType[*protocol.ExceptionError](err); ok {
		if ex.ExceptionCode == protocol.ExceptionIllegalDataAddress {
			return CodeModbusIllegalAddress, ev, true
		}
		return CodeModbusException, ev, true
	}
	switch {
	case errors.Is(err, modbus.ErrUnitMismatch):
		return CodeModbusUnitMismatch, ev, true
	case errors.Is(err, modbus.ErrTIDMismatch), errors.Is(err, modbus.ErrCountMismatch), errors.Is(err, modbus.ErrEchoMismatch):
		return CodeModbusBadResponse, ev, true
	case errors.Is(err, context.Canceled):
		return "", nil, false
	case isDial(err):
		return CodeModbusUnreachable, ev, true
	case isTimeout(err):
		return CodeModbusTimeout, ev, true
	case errors.Is(err, modbus.ErrNotConnected), isNet(err), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return CodeModbusUnreachable, ev, true
	}
	return "", nil, false
}

// isDial reports a failed TCP connect, timeout or not: go-modbus names it
// "modbus: dial …", and a dial's net.OpError says "dial".
func isDial(err error) bool {
	if oe, ok := errors.AsType[*net.OpError](err); ok && oe.Op == "dial" {
		return true
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	return strings.Contains(err.Error(), "modbus: dial ") || errors.Is(err, syscall.ECONNREFUSED)
}

func isTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	ne, ok := errors.AsType[net.Error](err)
	return ok && ne.Timeout()
}

func isNet(err error) bool {
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return true
	}
	_, ok := errors.AsType[*net.DNSError](err)
	return ok
}

// failedStep names the last failed step of r, "" when none failed.
func failedStep(r *diagreport.Report) string {
	for i := len(r.Steps) - 1; i >= 0; i-- {
		if r.Steps[i].Result == diagreport.StepFailed {
			return r.Steps[i].Name
		}
	}
	return ""
}

// configEvidence is the validation's issues, one each.
func configEvidence(err error) []string {
	if ve, ok := errors.AsType[*config.ValidationError](err); ok && len(ve.Issues) > 0 {
		return append([]string(nil), ve.Issues...)
	}
	return []string{err.Error()}
}

func mqttCode(err error) (diagreport.Code, []string, bool) {
	if re, ok := errors.AsType[*mqtt.ReasonError](err); ok {
		ev := []string{"broker reason code 0x" + strconv.FormatUint(uint64(re.Code), 16) + " " + re.Code.String()}
		if re.Code == mqttprotocol.NotAuthorized || re.Code == mqttprotocol.BadUserNameOrPassword {
			return diagreport.CodeMQTTAuthRefused, ev, true
		}
		return diagreport.CodeInternal, ev, true
	}
	if isTLS(err) {
		return diagreport.CodeMQTTTLS, []string{err.Error()}, true
	}
	if isNet(err) || isTimeout(err) {
		return diagreport.CodeMQTTUnreachable, []string{err.Error()}, true
	}
	return "", nil, false
}

func isTLS(err error) bool {
	if errors.Is(err, mqtt.ErrInvalidCAFile) {
		return true
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.AlertError](err); ok {
		return true
	}
	_, ok := errors.AsType[tls.RecordHeaderError](err)
	return ok
}

// Describe adds the typed fields of this bridge's errors to a step's
// error: the Modbus exception, the frame check, the broker's reason code,
// the refusal event, the network operation.
func Describe(err error) *diagreport.StepError {
	if ex, ok := errors.AsType[*protocol.ExceptionError](err); ok {
		return &diagreport.StepError{
			Class: "ExceptionError", Status: fmt.Sprintf("0x%02x", ex.ExceptionCode),
			Code: fmt.Sprintf("FC%02d", ex.Function&0x7f), Message: err.Error(),
		}
	}
	if re, ok := errors.AsType[*mqtt.ReasonError](err); ok {
		return &diagreport.StepError{
			Class: "ReasonError", Status: fmt.Sprintf("0x%02x %s", byte(re.Code), re.Code), Code: re.Packet, Message: err.Error(),
		}
	}
	if rf, ok := errors.AsType[*Refusal](err); ok {
		return &diagreport.StepError{Class: "Refusal", Code: rf.Event, Message: err.Error()}
	}
	for _, s := range []struct {
		err   error
		class string
	}{
		{modbus.ErrUnitMismatch, "ErrUnitMismatch"},
		{modbus.ErrTIDMismatch, "ErrTIDMismatch"},
		{modbus.ErrCountMismatch, "ErrCountMismatch"},
		{modbus.ErrEchoMismatch, "ErrEchoMismatch"},
		{modbus.ErrNotConnected, "ErrNotConnected"},
		{keba.ErrValue, "ErrValue"},
		{keba.ErrNotWritable, "ErrNotWritable"},
		{keba.ErrUnknownItem, "ErrUnknownItem"},
		{evcc.ErrCommand, "ErrCommand"},
		{ErrNotReady, "ErrNotReady"},
		{os.ErrDeadlineExceeded, "ErrDeadlineExceeded"},
	} {
		if errors.Is(err, s.err) {
			return &diagreport.StepError{Class: s.class, Message: err.Error()}
		}
	}
	if oe, ok := errors.AsType[*net.OpError](err); ok {
		return &diagreport.StepError{Class: "net.OpError", Code: oe.Op, Message: err.Error()}
	}
	return nil
}

// marked is err with a class and its own text.
type marked struct{ class, err error }

func (e marked) Error() string   { return e.err.Error() }
func (e marked) Unwrap() []error { return []error{e.class, e.err} }

// Mark classes err as class, keeping err's text.
func Mark(class, err error) error { return marked{class, err} }
