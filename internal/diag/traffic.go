// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package diag

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"
	"sukramj.dev/go-modbus"
	"sukramj.dev/go-modbus/protocol"
)

// trafficSize bounds the remembered Modbus events: at the P40's pacing
// (one request per 0.5 s at most) a little over two minutes.
const trafficSize = 256

// Traffic remembers the latest Modbus events of the go-modbus client
// (its Config.Observer) and hands them to a report as messages. An event
// never carries register values (go-modbus guarantees it for both
// directions); the messages name the function, unit, register and count,
// the outcome and the round trip. The wallbox's address is left out: it
// is the configuration's, and an identifier.
type Traffic struct {
	mu     sync.Mutex
	ring   []modbus.Event
	next   int
	filled bool
	// onEvent, when set, sees every event after it is kept.
	onEvent func(modbus.Event)
}

// NewTraffic returns an empty ring. onEvent (optional) sees each event.
func NewTraffic(onEvent func(modbus.Event)) *Traffic {
	return &Traffic{ring: make([]modbus.Event, trafficSize), onEvent: onEvent}
}

// Observe is the go-modbus Config.Observer.
func (t *Traffic) Observe(ev modbus.Event) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.ring[t.next] = ev
	t.next = (t.next + 1) % len(t.ring)
	if t.next == 0 {
		t.filled = true
	}
	t.mu.Unlock()
	if t.onEvent != nil {
		t.onEvent(ev)
	}
}

// Since returns the events that ended at or after since, oldest first.
func (t *Traffic) Since(since time.Time) []modbus.Event {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var all []modbus.Event
	if t.filled {
		all = append(all, t.ring[t.next:]...)
	}
	all = append(all, t.ring[:t.next]...)
	out := all[:0:0]
	for _, ev := range all {
		end := ev.Start.Add(ev.Duration)
		if ev.Start.IsZero() || !end.Before(since) {
			out = append(out, ev)
		}
	}
	return out
}

// Messages returns the events since since as report messages.
func (t *Traffic) Messages(since time.Time) []diagreport.Message {
	evs := t.Since(since)
	out := make([]diagreport.Message, 0, len(evs))
	for i := range evs {
		out = append(out, Message(&evs[i]))
	}
	return out
}

// Attach adds the events since since to rec as messages.
func (t *Traffic) Attach(rec *diagreport.Recorder, since time.Time) {
	if rec == nil {
		return
	}
	ms := t.Messages(since)
	for i := range ms {
		rec.Message(ms[i])
	}
}

// Message is one Modbus event as a report message: the head only.
func Message(ev *modbus.Event) diagreport.Message {
	at := ev.Start
	if at.IsZero() {
		at = time.Now()
	}
	m := diagreport.Message{
		At: at, Direction: "out", Channel: "modbus", Method: ev.Kind.String(),
		DurationMS: ev.Duration.Milliseconds(), Status: eventStatus(ev),
	}
	if ev.Kind != modbus.EventRequest {
		return m
	}
	switch ev.Function {
	case protocol.FCReadHoldingRegisters:
		m.Method = "read_holding"
	case protocol.FCWriteSingleRegister:
		m.Method = "write_single"
	default:
		m.Method = fmt.Sprintf("fc%02d", ev.Function)
	}
	m.Resource = "unit " + strconv.Itoa(int(ev.UnitID)) + " register " + strconv.Itoa(int(ev.Address)) + " ×" + strconv.Itoa(int(ev.Quantity))
	m.Note = "tid " + strconv.Itoa(int(ev.TransactionID))
	if !ev.Sent {
		m.Note += ", not sent"
	}
	return m
}

// eventStatus is an event's outcome in a few words.
func eventStatus(ev *modbus.Event) string {
	if ev.Err == nil {
		return "ok"
	}
	if ev.Exception != 0 {
		return fmt.Sprintf("exception 0x%02x", ev.Exception)
	}
	if code, _, ok := ModbusCode(ev.Err); ok {
		return string(code)
	}
	if errors.Is(ev.Err, context.Canceled) {
		return "cancelled"
	}
	return "error"
}
