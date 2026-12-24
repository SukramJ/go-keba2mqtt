// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

// Package diag is this bridge's part of the diagnostic reports
// (go-bridgeui diagreport): its codes and their guided steps, the
// classifier that reads a report's error into a code, the typed error data
// of a step, the Modbus traffic a report shows, the attempts that become
// connection reports, the environment every report carries, and where the
// reports are kept. notes/diagreport-facts.md names the signal behind
// every code.
package diag

import "github.com/SukramJ/go-bridgeui/diagreport"

// The codes of this bridge. A code once published keeps its meaning.
const (
	// CodeModbusUnreachable: no TCP connection to the wallbox (dial,
	// refused, DNS, or the connection dropped).
	CodeModbusUnreachable diagreport.Code = "modbus-unreachable"
	// CodeModbusTimeout: the wallbox accepted the connection but did not
	// answer a request within MODBUS_TIMEOUT.
	CodeModbusTimeout diagreport.Code = "modbus-timeout"
	// CodeModbusUnitMismatch: the wallbox answered for another unit id
	// than MODBUS_UNIT_ID, or the unit-id probe found another one that
	// answers.
	CodeModbusUnitMismatch diagreport.Code = "modbus-unit-mismatch"
	// CodeModbusIllegalAddress: the wallbox refused a register of the
	// catalog with exception 0x02 (its firmware lacks it).
	CodeModbusIllegalAddress diagreport.Code = "modbus-exception-illegal-address"
	// CodeModbusException: the wallbox answered with another Modbus
	// exception.
	CodeModbusException diagreport.Code = "modbus-exception"
	// CodeModbusBadResponse: an answer that does not belong to the
	// request (transaction id, register count, write echo).
	CodeModbusBadResponse diagreport.Code = "modbus-bad-response"
	// CodeValueUnmapped: the wallbox reported an enum code the catalog
	// does not map.
	CodeValueUnmapped diagreport.Code = "value-unmapped"
	// CodeCommandValueInvalid: a command's value is outside what the item
	// takes.
	CodeCommandValueInvalid diagreport.Code = "command-value-invalid"
	// CodeCommandQueueFull: more commands for different registers arrived
	// than the write queue holds; the oldest was dropped.
	CodeCommandQueueFull diagreport.Code = "command-queue-full"
	// CodeWallboxNotReady: a command arrived before the first read of the
	// wallbox's identity.
	CodeWallboxNotReady diagreport.Code = "wallbox-not-ready"
)

// The guided step ids of this bridge's codes.
const (
	GuideCheckNetwork   = "check-wallbox-network"
	GuideEnableModbus   = "enable-modbus-tcp"
	GuideSingleClient   = "single-modbus-client"
	GuideSetUnitID      = "set-modbus-unit-id"
	GuideRaiseTimeout   = "raise-modbus-timeout"
	GuideUpdateFirmware = "update-wallbox-firmware"
	GuideWallboxState   = "check-wallbox-state"
	GuideWaitReconnect  = "wait-reconnect"
	GuideCommandValue   = "check-command-value"
	GuideSlowAutomation = "slow-automation"
	GuideWaitReady      = "wait-wallbox-ready"
)

var (
	issue         = diagreport.Guide{ID: diagreport.GuideReportIssue, Text: "Open an issue with this report."}
	deviceReport  = diagreport.Guide{ID: diagreport.GuideSendDeviceReport, Text: "Create a device profile in the Diagnostics section and send it with the Device support form."}
	network       = diagreport.Guide{ID: GuideCheckNetwork, Text: "Check MODBUS_IP and MODBUS_PORT (502), that the wallbox is powered and reachable from the bridge, and its network connection."}
	enableModbus  = diagreport.Guide{ID: GuideEnableModbus, Text: "Enable the Modbus TCP control interface of the wallbox (it is off by default) in the KEBA eMobility App, and check its port there."}
	singleClient  = diagreport.Guide{ID: GuideSingleClient, Text: "The wallbox serves one Modbus client: stop other energy managers or tools that talk Modbus to it, and connect them through MQTT instead."}
	setUnit       = diagreport.Guide{ID: GuideSetUnitID, Text: "Set MODBUS_UNIT_ID to the unit id the probe found answering (the P40's factory setting is 255; the KEBA eMobility App shows and changes it)."}
	raiseTimeout  = diagreport.Guide{ID: GuideRaiseTimeout, Text: "Raise MODBUS_TIMEOUT if the wallbox answers slowly on this network."}
	firmware      = diagreport.Guide{ID: GuideUpdateFirmware, Text: "Update the wallbox's firmware: older firmware lacks registers of the Modbus guide V1.03."}
	wallboxState  = diagreport.Guide{ID: GuideWallboxState, Text: "Check the wallbox's state: some commands are refused while it is in an error state or its configuration does not allow them (phase switching needs Modbus TCP as its source)."}
	waitReconnect = diagreport.Guide{ID: GuideWaitReconnect, Text: "Wait: the bridge reconnects on its own; a wallbox that is rebooting or updating answers again by itself."}
	commandValue  = diagreport.Guide{ID: GuideCommandValue, Text: "Check the value the automation sends: the evidence names the accepted range or options."}
	slowDown      = diagreport.Guide{ID: GuideSlowAutomation, Text: "Check automations that send many commands at once; the wallbox takes one write every 5 s."}
	waitReady     = diagreport.Guide{ID: GuideWaitReady, Text: "Wait until the bridge has read the wallbox's identity after its start, then send the command again."}
)

// Catalog returns this bridge's codes; they extend the common catalog.
func Catalog() diagreport.Catalog {
	c := diagreport.Catalog{}
	for _, e := range []diagreport.Entry{
		{Code: CodeModbusUnreachable, Responsibility: diagreport.ResponsibilityEnvironment, Summary: "The wallbox could not be reached over Modbus TCP.", Steps: []diagreport.Guide{network, enableModbus, waitReconnect}},
		{Code: CodeModbusTimeout, Responsibility: diagreport.ResponsibilityEnvironment, Summary: "The wallbox did not answer a Modbus request in time.", Steps: []diagreport.Guide{setUnit, singleClient, raiseTimeout, waitReconnect}},
		{Code: CodeModbusUnitMismatch, Responsibility: diagreport.ResponsibilityUser, Summary: "The wallbox answers under another Modbus unit id than the configured one.", Steps: []diagreport.Guide{setUnit}},
		{Code: CodeModbusIllegalAddress, Responsibility: diagreport.ResponsibilityBridge, Summary: "The wallbox does not know a register the bridge reads or writes.", Steps: []diagreport.Guide{firmware, issue}},
		{Code: CodeModbusException, Responsibility: diagreport.ResponsibilityDevice, Summary: "The wallbox refused a Modbus request.", Steps: []diagreport.Guide{wallboxState, issue}},
		{Code: CodeModbusBadResponse, Responsibility: diagreport.ResponsibilityDevice, Summary: "The wallbox sent an answer that does not belong to the request.", Steps: []diagreport.Guide{singleClient, waitReconnect}},
		{Code: CodeValueUnmapped, Responsibility: diagreport.ResponsibilityBridge, Summary: "The wallbox reported a value the bridge does not know yet.", Steps: []diagreport.Guide{deviceReport}},
		{Code: CodeCommandValueInvalid, Responsibility: diagreport.ResponsibilityUser, Summary: "A command's value is not one the item takes.", Steps: []diagreport.Guide{commandValue}},
		{Code: CodeCommandQueueFull, Responsibility: diagreport.ResponsibilityUser, Summary: "More commands arrived than the bridge can queue; the oldest was dropped.", Steps: []diagreport.Guide{slowDown}},
		{Code: CodeWallboxNotReady, Responsibility: diagreport.ResponsibilityEnvironment, Summary: "A command arrived before the bridge had read the wallbox's identity.", Steps: []diagreport.Guide{waitReady}},
	} {
		c[e.Code] = e
	}
	return c
}
