// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package coordinator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"sukramj.dev/go-hamqtt/publisher"
	"sukramj.dev/go-modbus/protocol"

	"github.com/SukramJ/go-keba2mqtt/internal/diag"
	"github.com/SukramJ/go-keba2mqtt/internal/evcc"
	"github.com/SukramJ/go-keba2mqtt/internal/keba"
)

// Errors surfaced to synchronous (web UI) writers.
var (
	// ErrWriteQueueFull means the command was not accepted.
	ErrWriteQueueFull = errors.New("coordinator: write queue full")
	// ErrWriteSuperseded means a newer command for the same target
	// replaced this one before it ran — the newer one is what runs.
	ErrWriteSuperseded = errors.New("coordinator: write superseded by a newer command")
	// ErrNotReady means the wallbox identity is not known yet.
	ErrNotReady = diag.Mark(diag.ErrNotReady, errors.New("coordinator: not initialised yet"))
)

// writeJob is one command for the wallbox.
type writeJob struct {
	// target coalesces jobs: a newer job for the same target replaces a
	// queued older one. It is the write register for device items, and
	// shared by every command that ends on that register (evcc's enable
	// and maxcurrent both end on 5004).
	target string
	// desc is the log label ("charging_current=16").
	desc string
	run  func(ctx context.Context) error
	// current is the raw charging current the command asks for, on a job
	// for the item that sets it; nil on every other job.
	current *uint16
	// item is the catalog item the job ends on, for the read-back of a
	// failed command's report.
	item *keba.Item
	// topic/payload are the `set` request as it arrived, for the warn line
	// a failed request gets (mqtt-smarthome §3.3). Empty for the web UI.
	topic, payload string
	// reply, when non-nil (capacity 1), receives the outcome once.
	reply chan error
}

func (j *writeJob) done(err error) {
	if j.reply == nil {
		return
	}
	select {
	case j.reply <- err:
	default:
	}
}

// writeQueue is a bounded queue with one slot per target.
//
// Coalescing matters twice here. A dragged Home Assistant slider emits a
// burst of commands and only the last one is worth the 5 s the P40 makes
// every write wait; and commands that arrive faster than the 5-second
// write interval would let the queue grow faster than it drains.
type writeQueue struct {
	mu     sync.Mutex
	order  []string
	jobs   map[string]*writeJob
	limit  int
	signal chan struct{}
}

func newWriteQueue(limit int) *writeQueue {
	return &writeQueue{jobs: map[string]*writeJob{}, limit: limit, signal: make(chan struct{}, 1)}
}

// push queues j, replacing a queued job for the same target in place.
// A full queue drops its oldest job to make room.
func (q *writeQueue) push(j *writeJob) (replaced, dropped *writeJob) {
	q.mu.Lock()
	if old, ok := q.jobs[j.target]; ok {
		q.jobs[j.target] = j
		replaced = old
	} else {
		if len(q.order) >= q.limit {
			oldest := q.order[0]
			q.order = q.order[1:]
			dropped = q.jobs[oldest]
			delete(q.jobs, oldest)
		}
		q.order = append(q.order, j.target)
		q.jobs[j.target] = j
	}
	q.mu.Unlock()
	select {
	case q.signal <- struct{}{}:
	default:
	}
	return replaced, dropped
}

// pushFree queues j only while no job for its target is queued: a keepalive
// must not take the place of a command.
func (q *writeQueue) pushFree(j *writeJob) bool {
	q.mu.Lock()
	_, taken := q.jobs[j.target]
	if taken || len(q.order) >= q.limit {
		q.mu.Unlock()
		return false
	}
	q.order = append(q.order, j.target)
	q.jobs[j.target] = j
	q.mu.Unlock()
	select {
	case q.signal <- struct{}{}:
	default:
	}
	return true
}

func (q *writeQueue) pop() *writeJob {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.order) == 0 {
		return nil
	}
	t := q.order[0]
	q.order = q.order[1:]
	j := q.jobs[t]
	delete(q.jobs, t)
	return j
}

func (q *writeQueue) has(target string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	_, ok := q.jobs[target]
	return ok
}

// enqueue queues a job, answering any job it replaced or dropped.
func (c *Coordinator) enqueue(j *writeJob) {
	replaced, dropped := c.writes.push(j)
	if replaced != nil {
		c.log.Debug("coordinator.write_coalesced", slog.String("replaced", replaced.desc), slog.String("by", j.desc))
		replaced.done(ErrWriteSuperseded)
	}
	if dropped != nil {
		c.log.Warn(diag.EventQueueFullDrop, slog.String("dropped", dropped.desc))
		dropped.done(ErrWriteQueueFull)
		c.reportRefusal(dropped.topic, dropped.topic, dropped.payload, &diag.Refusal{Event: diag.EventQueueFullDrop, Cause: ErrWriteQueueFull})
	}
}

// writeWorker drains the queue, one job at a time — the device paces
// them anyway.
func (c *Coordinator) writeWorker(ctx context.Context) error {
	c.writeWorkerUp.Store(true)
	defer c.writeWorkerUp.Store(false)
	for {
		j := c.writes.pop()
		if j == nil {
			select {
			case <-ctx.Done():
				return nil
			case <-c.writes.signal:
			}
			continue
		}
		start := c.deps.Now()
		err := c.runRetrying(ctx, j)
		j.done(err)
		if err != nil && ctx.Err() == nil {
			c.reportCommand(ctx, j, err, start)
		}
		if err != nil {
			c.noteFailedStop(j, err)
			attrs := []any{slog.String("command", j.desc), slog.String("err", err.Error())}
			if j.topic != "" {
				attrs = append(attrs, slog.String("topic", j.topic), slog.String("payload", j.payload))
			}
			c.log.Warn(diag.EventWriteFailed, attrs...)
			continue
		}
		c.log.Info("coordinator.write_ok", slog.String("command", j.desc))
	}
}

// writeRetries / writeRetryDelay bound the retry of a transient failure
// (a write landing in the watchdog's reconnect window). Vars for tests.
var (
	writeRetries    = 3
	writeRetryDelay = time.Second
)

func (c *Coordinator) runRetrying(ctx context.Context, j *writeJob) error {
	var err error
	for attempt := 1; attempt <= writeRetries; attempt++ {
		err = j.run(ctx)
		if err == nil || !isTransient(err) || attempt == writeRetries {
			return err
		}
		c.log.Warn("coordinator.write_retry", slog.String("command", j.desc),
			slog.Int("attempt", attempt), slog.String("err", err.Error()))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(writeRetryDelay):
		}
	}
	return err
}

func isTransient(err error) bool {
	return !errors.Is(err, keba.ErrValue) &&
		!errors.Is(err, keba.ErrNotWritable) &&
		!errors.Is(err, keba.ErrUnknownItem) &&
		!errors.Is(err, evcc.ErrCommand) &&
		!errors.Is(err, ErrWallboxReplaced) &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, context.DeadlineExceeded)
}

// noteFailedStop remembers a stop that could not be written although the
// wallbox would have taken it: the car must not go on charging for that. A
// stop the wallbox refused is not repeated.
func (c *Coordinator) noteFailedStop(j *writeJob, err error) {
	if j.item == nil || j.item.Write != keba.RegSetChargingCurrent || !isTransient(err) {
		return
	}
	if _, refused := errors.AsType[*protocol.ExceptionError](err); refused {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.currentCmd == nil || *c.currentCmd != 0 || c.stopOwed {
		return
	}
	c.stopOwed = true
	c.log.Warn("coordinator.stop_owed", slog.String("note", "written as soon as the wallbox answers, unless a new current is commanded"))
}

// makeUpStop queues the stop that is owed, if one is, now that the wallbox
// answers. A command waiting for the register decides instead.
func (c *Coordinator) makeUpStop() {
	c.mu.Lock()
	owed := c.stopOwed
	c.mu.Unlock()
	if !owed {
		return
	}
	cur := c.deps.Catalog.Item(keba.KeyChargingCurrent)
	c.writes.pushFree(&writeJob{
		target: strconv.Itoa(int(cur.Write.Address)),
		desc:   "stop made up after the outage",
		item:   cur,
		run: func(ctx context.Context) error {
			c.mu.Lock()
			owed := c.stopOwed
			c.mu.Unlock()
			if !owed {
				return nil
			}
			return c.writeCurrent(ctx, cur, 0)
		},
	})
}

// earlyStop is a stop that arrived before the wallbox's identity was read.
type earlyStop struct {
	cmd publisher.Command
	v   publisher.SetValue
}

// tooEarly refuses a command that arrives before the identity is known, with
// a line in the log and a report. A stop is kept and carried out once the
// wallbox has been read, unless a start follows it; its serial is compared
// then. It reports false when the identity has become known meanwhile.
func (c *Coordinator) tooEarly(cmd publisher.Command, v publisher.SetValue) bool {
	stop, start := currentIntent(cmd, v)
	c.mu.Lock()
	if c.ident.Load() != nil {
		c.mu.Unlock()
		return false
	}
	switch {
	case stop:
		c.early = &earlyStop{cmd: cmd, v: v}
	case start:
		c.early = nil
	}
	c.mu.Unlock()
	topic, payload := clip(cmd.Topic, maxLogTopic), clip(string(cmd.Payload), maxSetText)
	if stop {
		c.log.Warn("coordinator.stop_owed", slog.String("topic", topic), slog.String("payload", payload),
			slog.String("note", "the wallbox has not been read yet; written once it has, unless a start follows"))
		return true
	}
	c.log.Warn(diag.EventSetRejected, slog.String("topic", topic),
		slog.String("payload", payload), slog.String("err", ErrNotReady.Error()))
	c.reportRefusal(topic, topic, payload, &diag.Refusal{Event: diag.EventSetRejected, Cause: ErrNotReady})
	return true
}

// currentIntent says whether a command stops charging or starts it.
func currentIntent(cmd publisher.Command, v publisher.SetValue) (stop, start bool) {
	if len(cmd.Wildcards) != 3 || v.Structured() || len(v.Text) > maxSetText {
		return false, false
	}
	switch group, key := cmd.Wildcards[1], cmd.Wildcards[2]; {
	case group == string(keba.GroupNow) && key == keba.KeyChargingCurrent:
		f, err := strconv.ParseFloat(strings.TrimSpace(v.Text), 64)
		return err == nil && f == 0, err == nil && f > 0
	case group == evcc.Group && key == evcc.CmdEnable:
		on, err := evcc.ParseBool(v.Text)
		return err == nil && !on, err == nil && on
	}
	return false, false
}

// replayEarlyStop carries out the stop tooEarly kept.
func (c *Coordinator) replayEarlyStop(ctx context.Context) {
	c.mu.Lock()
	e := c.early
	c.early = nil
	c.mu.Unlock()
	if e != nil {
		c.onSet(ctx, e.cmd, e.v)
	}
}

// --- inbound `set` ----------------------------------------------------------

const (
	// maxSetText is the longest value a command may carry, in bytes. The
	// longest one an item takes is an option's label (under 20 bytes) or a
	// number; 64 leaves room for any spelling of one.
	maxSetText = 64
	// maxLogTopic is how much of a command's topic is logged and reported.
	maxLogTopic = 256
)

// clip cuts s to at most n bytes for the log, marking the cut.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const mark = "…"
	return strings.ToValidUTF8(s[:n-len(mark)], "") + mark
}

// onSet handles one routed `<name>/set/<serial>/<group>/<key>` publish.
// A command for another serial belongs to a sibling instance on the same
// broker and is ignored.
func (c *Coordinator) onSet(_ context.Context, cmd publisher.Command, v publisher.SetValue) {
	if c.ident.Load() == nil && c.tooEarly(cmd, v) {
		return
	}
	id := c.ident.Load()
	if len(cmd.Wildcards) != 3 || cmd.Wildcards[0] != id.serial {
		return
	}
	group, key := cmd.Wildcards[1], cmd.Wildcards[2]
	// The topic and the payload are a peer's and of any length: from here on
	// only a cut of them is logged or kept.
	topic, payload := clip(cmd.Topic, maxLogTopic), clip(string(cmd.Payload), maxSetText)
	it := c.deps.Catalog.Item(key)
	var known bool
	if group == evcc.Group {
		known = slices.Contains(evcc.Commands, key)
	} else {
		known = it != nil && string(it.Group) == group
	}
	var (
		j   *writeJob
		err error
	)
	switch {
	case !known:
		err = fmt.Errorf("%w: %s/%s", keba.ErrUnknownItem, clip(group, maxSetText), clip(key, maxSetText))
	case v.Structured():
		err = fmt.Errorf("%w: structured payload, this item takes a plain value", keba.ErrValue)
	case len(v.Text) > maxSetText:
		err = fmt.Errorf("%w: %d bytes, a value has at most %d", keba.ErrValue, len(v.Text), maxSetText)
	case group == evcc.Group:
		j, err = c.evccJob(key, v.Text)
	default:
		j, err = c.itemJob(it, v.Text)
	}
	if err != nil {
		c.log.Warn(diag.EventSetRejected, slog.String("topic", topic),
			slog.String("payload", payload), slog.String("err", err.Error()))
		subject := topic
		if !known {
			subject = "" // unknown topics count as one
		}
		c.reportRefusal(subject, topic, payload, &diag.Refusal{Event: diag.EventSetRejected, Cause: err})
		return
	}
	j.topic, j.payload = topic, payload
	c.accept(j)
	c.enqueue(j)
}

// accept notes what a command changes the moment it is taken, before it
// waits its turn. Every command shows that a controller is there and renews
// the keepalive.
//
// A current set directly also moves evcc's side of the register
// ([Coordinator.evccJob]): after a stop, a maxcurrent from evcc is
// remembered and does not start the wallbox again, not even when it takes
// the stop's place in the queue. evcc's enable does.
func (c *Coordinator) accept(j *writeJob) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastCommand = c.deps.Now()
	if j.current == nil {
		return
	}
	on := *j.current > 0
	if !on {
		c.unsettle(keba.KeyChargingCurrent)
	}
	if !on || c.evccEnabled != nil {
		c.evccEnabled = &on
	}
}

// Write is the web UI's synchronous write: it waits for the outcome.
func (c *Coordinator) Write(ctx context.Context, key, value string) error {
	it := c.deps.Catalog.Item(key)
	if it == nil {
		return fmt.Errorf("%w: %s", keba.ErrUnknownItem, clip(key, maxSetText))
	}
	if len(value) > maxSetText {
		return fmt.Errorf("%w: %d bytes, a value has at most %d", keba.ErrValue, len(value), maxSetText)
	}
	j, err := c.itemJob(it, value)
	if err != nil {
		return err
	}
	c.accept(j)
	if !c.writeWorkerUp.Load() {
		return j.run(ctx)
	}
	j.reply = make(chan error, 1)
	c.enqueue(j)
	select {
	case err := <-j.reply:
		return err
	case <-ctx.Done():
		// The queue keeps the command: the page must not say it failed.
		return fmt.Errorf("coordinator: %s is still under way and may yet be written: %w", j.desc, ctx.Err())
	}
}

// itemJob parses a command for a device item into a job.
func (c *Coordinator) itemJob(it *keba.Item, text string) (*writeJob, error) {
	if c.ident.Load() == nil {
		return nil, ErrNotReady
	}
	if !it.Writable() {
		return nil, fmt.Errorf("%w: %s", keba.ErrNotWritable, it.Key)
	}
	text = strings.TrimSpace(text)
	var (
		raw   uint16
		state any // the value published for an optimistic item
		err   error
	)
	switch it.Kind {
	case keba.KindNumber:
		f, perr := strconv.ParseFloat(text, 64)
		if perr != nil {
			return nil, fmt.Errorf("%w: %s=%q is not a number", keba.ErrValue, it.Key, text)
		}
		raw, err = keba.EncodeNumber(it, f)
		state = keba.Round(f, it.Precision)
	case keba.KindEnum:
		var token string
		raw, token, err = keba.EncodeOption(it, text)
		state = token
	case keba.KindBool:
		var on bool
		on, err = evcc.ParseBool(text)
		if on {
			raw = 1
		}
		state = on
		if err != nil {
			err = fmt.Errorf("%w: %s: %w", keba.ErrValue, it.Key, err)
		}
	case keba.KindAction:
		raw = it.ActionValue
	default:
		return nil, fmt.Errorf("%w: %s", keba.ErrNotWritable, it.Key)
	}
	if err != nil {
		return nil, err
	}
	j := &writeJob{
		target: strconv.Itoa(int(it.Write.Address)),
		desc:   fmt.Sprintf("%s=%s", it.Key, text),
		item:   it,
		run: func(ctx context.Context) error {
			return c.writeItem(ctx, it, raw, state, false)
		},
	}
	if it.Write == keba.RegSetChargingCurrent {
		j.current = &raw
		j.run = func(ctx context.Context) error { return c.writeCurrent(ctx, it, raw) }
	}
	return j, nil
}

// writeCurrent runs a command that sets the charging current. From here on
// raw is the current the keepalive repeats, whether the wallbox takes the
// write or not: a stop that got lost must not leave the current before it in
// force, and is repeated instead.
func (c *Coordinator) writeCurrent(ctx context.Context, cur *keba.Item, raw uint16) error {
	c.mu.Lock()
	c.currentCmd = &raw
	if raw != 0 {
		c.stopOwed = false
	}
	c.mu.Unlock()
	err := c.writeItem(ctx, cur, raw, nil, false)
	if err == nil && raw == 0 {
		c.mu.Lock()
		c.stopOwed = false
		c.mu.Unlock()
	}
	return err
}

// writeItem writes one raw value, unless the wallbox already holds it,
// then refreshes what the write changed. force skips that check (the
// failsafe keepalive must reach the device).
func (c *Coordinator) writeItem(ctx context.Context, it *keba.Item, raw uint16, state any, force bool) error {
	if !force && c.alreadyAt(it, raw) {
		c.log.Debug("coordinator.write_skipped_unchanged", slog.String("item", it.Key), slog.Int("raw", int(raw)))
		return nil
	}
	mark, err := c.writeConfirmed(ctx, it, raw)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.written[it.Key] = raw
	if c.unsettled[it.Key] == mark {
		delete(c.unsettled, it.Key)
	}
	c.mu.Unlock()
	if it.Optimistic && state != nil {
		c.mu.Lock()
		c.values[it.Key] = state
		c.mu.Unlock()
		c.publishValues(ctx, string(it.Group), map[string]any{it.Key: state})
	}
	c.refresh(ctx, it)
	return nil
}

// writeConfirmed writes to the wallbox that named the serial number on this
// connection, and returns the item's mark.
func (c *Coordinator) writeConfirmed(ctx context.Context, it *keba.Item, raw uint16) (uint64, error) {
	c.linkMu.RLock()
	defer c.linkMu.RUnlock()
	if err := c.confirmWallbox(ctx); err != nil {
		return 0, err
	}
	// Without an answer the wallbox may have taken the value or not, so the
	// item stays unsettled until a write is acknowledged.
	c.mu.Lock()
	mark := c.unsettle(it.Key)
	c.mu.Unlock()
	return mark, c.deps.Device.WriteRegister(ctx, it.Write, raw)
}

// unsettle marks an item so that its next command is written, and returns the
// mark. Callers hold c.mu.
func (c *Coordinator) unsettle(key string) uint64 {
	c.unsettleSeq++
	c.unsettled[key] = c.unsettleSeq
	return c.unsettleSeq
}

// alreadyAt reports whether the wallbox already holds raw for it: its
// read register reported the matching value last, and nothing says that
// report is behind — no write without an answer, no stop waiting to be
// written, no other value written by this process since. The last matters
// because a report can lag: a poll reads its registers over seconds, and a
// refresh right after a write may still see the old value.
//
// An item without a read register is always written: something else may
// have changed it, and nothing would tell. So is an action.
//
// It is what makes repeated commands free: each write the P40 takes
// costs 5 s of the write interval.
func (c *Coordinator) alreadyAt(it *keba.Item, raw uint16) bool {
	if it.Kind == keba.KindAction || it.Read == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.unsettled[it.Key]; ok {
		return false
	}
	if last, ok := c.written[it.Key]; ok && last != raw {
		return false
	}
	cur, ok := c.raw[it.Read.Address]
	if !ok {
		return false
	}
	if it.Kind == keba.KindEnum {
		for _, o := range it.Options {
			if o.Write == int64(raw) {
				return o.Read == int64(cur)
			}
		}
		return false
	}
	return cur == uint32(raw)
}

// --- evcc ----------------------------------------------------------------

// evccJob turns an evcc profile command into a job.
//
// evcc drives a charger with two independent commands, enable and
// maxcurrent, and expects maxcurrent to be remembered while charging is
// disabled. The P40 has one register for both (5004: 0 suspends), so the
// two are folded into one desired state here and one job on 5004
// computes the register value from it when it runs — whichever command
// came last, the queued job writes the combination of both.
func (c *Coordinator) evccJob(key, text string) (*writeJob, error) {
	if c.ident.Load() == nil {
		return nil, ErrNotReady
	}
	cur := c.deps.Catalog.Item(keba.KeyChargingCurrent)
	switch key {
	case evcc.CmdEnable:
		on, err := evcc.ParseBool(text)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.evccEnabled = &on
		if !on {
			c.unsettle(cur.Key)
		}
		c.mu.Unlock()
	case evcc.CmdMaxCurrent, evcc.CmdMaxCurrentMillis:
		f, err := evcc.ParseCurrent(text)
		if err != nil {
			return nil, err
		}
		if _, err := keba.EncodeNumber(cur, f); err != nil || f == 0 {
			return nil, fmt.Errorf("%w: maxcurrent %v A outside 6..32 A", evcc.ErrCommand, f)
		}
		c.mu.Lock()
		c.evccCurrent = &f
		c.mu.Unlock()
	case evcc.CmdPhases1p3p:
		n, err := evcc.ParsePhases(text)
		if err != nil {
			return nil, err
		}
		return c.phasesJob(n), nil
	default:
		return nil, fmt.Errorf("%w: unknown evcc command %q", evcc.ErrCommand, key)
	}
	return &writeJob{
		target: strconv.Itoa(int(cur.Write.Address)),
		desc:   fmt.Sprintf("evcc %s=%s", key, text),
		item:   cur,
		run: func(ctx context.Context) error {
			on, amps, err := c.evccTarget(ctx, cur)
			if err != nil {
				// A command came and its current is not known: the one
				// before it is no longer the commanded one.
				c.mu.Lock()
				c.currentCmd = nil
				c.stopOwed = false
				c.mu.Unlock()
				return err
			}
			if !on {
				amps = 0
			}
			raw, err := keba.EncodeNumber(cur, amps)
			if err != nil {
				return err
			}
			return c.writeCurrent(ctx, cur, raw)
		},
	}, nil
}

// errCurrentUnknown means the wallbox's current limit could not be read,
// so an evcc command that leaves enable or the current open cannot be
// completed safely. Transient: the job is retried.
var errCurrentUnknown = errors.New("coordinator: charging current limit not known yet")

// evccTarget resolves evcc's charger state at the moment the job runs.
// Disabled needs nothing else, so a stop never waits for a read. What evcc
// has said wins; what it has not said yet is taken from the wallbox — enabled when a current is set, at that current (or the 6 A
// minimum). Register 1100 is read first when no poll has reported it:
// guessing "disabled" from a missing value would stop a charging car the
// moment evcc sends its first maxcurrent after a restart.
func (c *Coordinator) evccTarget(ctx context.Context, cur *keba.Item) (on bool, amps float64, err error) {
	c.mu.Lock()
	if c.evccEnabled != nil && !*c.evccEnabled {
		c.mu.Unlock()
		return false, 0, nil
	}
	_, known := c.raw[keba.RegMaxChargingCurrent.Address]
	needWallbox := c.evccEnabled == nil || c.evccCurrent == nil
	c.mu.Unlock()
	if needWallbox && !known {
		c.refresh(ctx, cur)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	limit, known := c.raw[keba.RegMaxChargingCurrent.Address]
	if needWallbox && !known {
		return false, 0, errCurrentUnknown
	}
	if c.evccEnabled != nil {
		on = *c.evccEnabled
	} else {
		on = limit > 0
	}
	switch {
	case c.evccCurrent != nil:
		amps = *c.evccCurrent
	case float64(limit)/1000 >= 6:
		amps = float64(limit) / 1000
	default:
		amps = 6
	}
	return on, amps, nil
}

// phasesJob switches between 1- and 3-phase charging. The P40 only takes
// the trigger (5052) from Modbus when the phase switching source (5050)
// is Modbus TCP, so the source is set first when it is not.
func (c *Coordinator) phasesJob(n int) *writeJob {
	phases := c.deps.Catalog.Item(keba.KeyPhases)
	source := c.deps.Catalog.Item(keba.KeyPhaseSwitchSource)
	return &writeJob{
		target: strconv.Itoa(int(phases.Write.Address)),
		desc:   fmt.Sprintf("evcc %s=%d", evcc.CmdPhases1p3p, n),
		item:   phases,
		run: func(ctx context.Context) error {
			want, _, err := keba.EncodeOption(phases, evcc.PhaseOption(n))
			if err != nil {
				return err
			}
			if c.alreadyAt(phases, want) {
				return nil
			}
			modbus, _, err := keba.EncodeOption(source, keba.OptionSourceModbus)
			if err != nil {
				return err
			}
			if err := c.writeItem(ctx, source, modbus, nil, false); err != nil {
				return fmt.Errorf("set phase switching source to Modbus TCP: %w", err)
			}
			return c.writeItem(ctx, phases, want, nil, false)
		},
	}
}

// keepalive re-writes the last commanded charging current every
// FAILSAFE_KEEPALIVE, so the wallbox's EMS failsafe does not engage while a
// command stands. It writes nothing until something has commanded a
// current, and never takes the place of a command: one that is queued
// writes the register itself. A current above 0 ends
// FAILSAFE_KEEPALIVE_MAX_AGE after the last command, a stop does not; see
// [Coordinator.keepaliveCurrent].
func (c *Coordinator) keepalive(ctx context.Context) error {
	return c.keepaliveEvery(ctx, c.deps.Cfg.FailsafeKeepaliveDuration())
}

func (c *Coordinator) keepaliveEvery(ctx context.Context, every time.Duration) error {
	cur := c.deps.Catalog.Item(keba.KeyChargingCurrent)
	target := strconv.Itoa(int(cur.Write.Address))
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		if _, ok := c.keepaliveCurrent(); !ok || !c.deps.Device.IsConnected() {
			continue
		}
		c.writes.pushFree(&writeJob{
			target: target,
			desc:   "keepalive " + cur.Key,
			item:   cur,
			run: func(ctx context.Context) error {
				// Read now, not at the tick: a command may have run since.
				raw, ok := c.keepaliveCurrent()
				if !ok || c.writes.has(target) {
					return nil
				}
				return c.writeItem(ctx, cur, raw, nil, true)
			},
		})
	}
}

// keepaliveCurrent is the raw current the keepalive repeats, if any.
//
// A stop is repeated until a new current is commanded: ending it would let
// the wallbox charge at its failsafe current. For a current above 0 it ends
// the keepalive when the last command is older than
// FAILSAFE_KEEPALIVE_MAX_AGE: the current is forgotten, so that a later
// command for something else does not bring it back, and the next one for the
// current is written whatever the wallbox reported before its failsafe.
func (c *Coordinator) keepaliveCurrent() (raw uint16, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.currentCmd == nil {
		return 0, false
	}
	if *c.currentCmd == 0 {
		return 0, true
	}
	maxAge := c.deps.Cfg.FailsafeKeepaliveMaxAgeDuration()
	if age := c.deps.Now().Sub(c.lastCommand); maxAge > 0 && age > maxAge {
		c.log.Warn("coordinator.keepalive_ended",
			slog.String("reason", "no command within FAILSAFE_KEEPALIVE_MAX_AGE; the wallbox's failsafe takes over"),
			slog.Duration("max_age", maxAge), slog.Int("current_ma", int(*c.currentCmd)))
		c.currentCmd = nil
		c.unsettle(keba.KeyChargingCurrent)
		return 0, false
	}
	return *c.currentCmd, true
}
