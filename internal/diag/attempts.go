// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package diag

import (
	"sync"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"
)

// Attempt names one attempt to reach the wallbox, for the diagnostic
// reports: the step (a poll group, a reconnect) and whether the step's
// first success is reported (Quiet: no).
type Attempt struct {
	Step string
	// Quiet attempts report failures only.
	Quiet bool
}

// failHistory is the log before the first failed attempt of a run that a
// failure report starts with.
const failHistory = 30 * time.Second

// Attempts turns the attempts into connection reports: one for a step's
// first outcome (trigger "start", unless Quiet), and one when a run of
// failures reaches FailAfter ("failure"). The attempts of a failing step
// and the ordinary successes record nothing. Each step is a run of its
// own. A report's log is the wallbox's captured history since the run
// started (its records carry "subject": wallbox); Complete adds what the
// coordinator knows besides: the Modbus traffic of the run, the
// identifiers, the unit-id probe.
type Attempts struct {
	// Store receives the reports; nil records nothing.
	Store *diagreport.Store
	// FailAfter is how many failures in a row make a failure report;
	// below 1 means 1.
	FailAfter int
	// Model names the wallbox's product type once known.
	Model func() string
	// Complete, when set, adds to a report before it is finished; since
	// is when its run of failures (or the attempt) started.
	Complete func(rec *diagreport.Recorder, err error, since time.Time)
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu    sync.Mutex
	steps map[string]*attemptState
}

type attemptState struct {
	reported     bool
	fails        int
	failedAt     time.Time
	failReported bool
}

func (a *Attempts) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Attempt starts an attempt; the func it returns takes its outcome and
// the attributes its step reports. A nil *Attempts records nothing.
func (a *Attempts) Attempt(at Attempt) func(err error, attrs ...diagreport.Attr) {
	if a == nil {
		return func(error, ...diagreport.Attr) {}
	}
	start := a.now()
	return func(err error, attrs ...diagreport.Attr) {
		begin, since, ok := a.settle(at, start, err)
		if !ok || a.Store == nil {
			return
		}
		begin.Subject = Subject
		if a.Model != nil {
			begin.Model = a.Model()
		}
		rec := a.Store.Begin(diagreport.KindConnection, begin)
		all := make([]diagreport.Attr, 0, 1+len(attrs))
		all = append(all, diagreport.Attr{Key: "duration", Value: a.now().Sub(start).Round(time.Millisecond).String()})
		st := rec.Step(at.Step, append(all, attrs...)...)
		st.End(err)
		if a.Complete != nil {
			a.Complete(rec, err, since)
		}
		rec.Finish(err)
	}
}

// settle records err's outcome for at and says whether it gets a report,
// how it begins, and since when its run lasts.
func (a *Attempts) settle(at Attempt, start time.Time, err error) (diagreport.Begin, time.Time, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.steps == nil {
		a.steps = map[string]*attemptState{}
	}
	st, ok := a.steps[at.Step]
	if !ok {
		st = &attemptState{}
		a.steps[at.Step] = st
	}
	if err == nil {
		first := !st.reported
		st.fails, st.failReported, st.reported = 0, false, true
		if first && !at.Quiet {
			return diagreport.Begin{Trigger: "start", History: a.now().Sub(start) + time.Second}, start, true
		}
		return diagreport.Begin{}, time.Time{}, false
	}
	if st.fails == 0 {
		st.failedAt = start
	}
	st.fails++
	if st.failReported || st.fails < max(a.FailAfter, 1) {
		return diagreport.Begin{}, time.Time{}, false
	}
	trigger := "failure"
	if !st.reported && !at.Quiet {
		trigger = "start"
	}
	st.failReported, st.reported = true, true
	return diagreport.Begin{Trigger: trigger, History: a.now().Sub(st.failedAt) + failHistory, KeepLog: true}, st.failedAt, true
}
