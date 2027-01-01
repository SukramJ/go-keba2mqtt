// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package coordinator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"
	"sukramj.dev/go-modbus"

	"github.com/SukramJ/go-keba2mqtt/internal/diag"
	"github.com/SukramJ/go-keba2mqtt/internal/evcc"
	"github.com/SukramJ/go-keba2mqtt/internal/keba"
)

// commandFollow is how long a command report waits after the failure
// before it reads the target back. A test shortens it.
var commandFollow = time.Second

// commandHistory is the log before the command a command report starts
// with.
const commandHistory = 30 * time.Second

// refusalQuiet is how long the same refusal (topic and kind of error) is
// not reported again: an automation may repeat its command, and one report
// says all a repeat would, with another wrong value too.
const refusalQuiet = 10 * time.Minute

// refusalMax is how many refusals are reported within refusalQuiet: half of
// the command reports the store keeps, so that refused commands do not push
// out the ones the wallbox did not take. The log has every refusal.
const refusalMax = diagreport.DefaultKeep / 2

// readbackTimeout bounds a command report's read-back through the paced
// device.
const readbackTimeout = 15 * time.Second

// diagState is the coordinator's part of the diagnostic reports: the start
// report it finishes, the attempts of the polls and reconnects, the Modbus
// traffic, the unit-id probe, the open command reports and the learn
// recordings' feeds.
type diagState struct {
	reports  *diagreport.Store
	startup  *diagreport.Recorder
	traffic  *diag.Traffic
	probe    func(context.Context) []keba.UnitProbe
	ids      []string
	attempts *diag.Attempts

	startupDone atomic.Bool
	// runCtx is Run's context once it runs: what a report asks the wallbox
	// ends with the bridge.
	runCtx atomic.Pointer[context.Context]
	// recordings counts the running learn recordings: while one runs, the
	// config group is polled as often as the now group.
	recordings atomic.Int32

	mu sync.Mutex
	// readErrs is the last read error per register address, cleared by a
	// successful read.
	readErrs    map[uint16]error
	commandOpen map[string]bool
	refusedAt   map[string]time.Time
	watchers    map[int]func(keba.Group, keba.Reading)
	nextWatch   int
}

// pollFailAfter is how many failed reads of one group in a row make a
// connection report. go-modbus does not retry: one lost answer poisons
// the socket and the watchdog reconnects within 5 s, so a single failed
// poll is ordinary noise on a wallbox's network; two in a row are not.
const pollFailAfter = 2

// initDiag sets up the coordinator's part of the reports from d.
func (c *Coordinator) initDiag(d *Deps) {
	s := &c.diag
	s.reports, s.startup, s.traffic, s.probe, s.ids = d.Reports, d.Startup, d.Traffic, d.ProbeUnits, d.Identifiers
	s.readErrs = map[uint16]error{}
	if d.Reports == nil {
		// Without a store nothing records; the start report too.
		s.startupDone.Store(d.Startup == nil)
		return
	}
	s.attempts = &diag.Attempts{Store: d.Reports, FailAfter: pollFailAfter}
	c.diag.attempts.Model = c.model
	c.diag.attempts.Complete = func(rec *diagreport.Recorder, err error, since time.Time) {
		c.identify(rec)
		c.diag.traffic.Attach(rec, since)
		if errors.Is(err, modbus.ErrUnitMismatch) {
			if f, ok := c.unitProbe(c.diag.context()); ok {
				rec.Finding(f)
			}
		}
	}
}

// context is the context of the running bridge.
func (s *diagState) context() context.Context {
	if p := s.runCtx.Load(); p != nil {
		return *p
	}
	return context.Background()
}

// model names the wallbox's product type for the reports.
func (c *Coordinator) model() string {
	if id := c.ident.Load(); id != nil {
		return keba.ProductDescription(id.productCode)
	}
	return ""
}

// identify names the configuration's and the wallbox's identifiers in
// rec: the address, the broker, the accounts, the serial number and the
// RFID card last read.
func (c *Coordinator) identify(rec *diagreport.Recorder) {
	rec.Identify("config", c.diag.ids...)
	if id := c.ident.Load(); id != nil {
		rec.Identify("serial", id.serial)
	}
	c.mu.Lock()
	raw := c.raw[keba.RegRFID.Address]
	c.mu.Unlock()
	identifyRFID(rec, raw)
}

// identifyRFID names an RFID card in rec in both of its spellings: the
// hexadecimal one the bridge publishes and the decimal one of the register.
func identifyRFID(rec *diagreport.Recorder, raw uint32) {
	if raw == 0 {
		return // no card was used
	}
	rec.Identify("rfid", keba.FormatRFID(raw), strconv.FormatUint(uint64(raw), 10))
}

// startupStep runs fn as a step of the start report while it is open.
func (c *Coordinator) startupStep(name string, fn func() error) error {
	if c.diag.startupDone.Load() {
		return fn()
	}
	st := c.diag.startup.Step(name)
	err := fn()
	st.End(err)
	return err
}

// finishStartup ends the start report once: with the first failure of its
// Modbus steps, or once the identity is read.
func (c *Coordinator) finishStartup(err error) {
	if c.diag.startupDone.Swap(true) {
		return
	}
	if c.diag.startup == nil {
		return
	}
	c.identify(c.diag.startup)
	c.diag.startup.SetModel(c.model())
	c.diag.traffic.Attach(c.diag.startup, c.startedAt)
	c.diag.startup.Finish(err)
}

// startupProbe adds the unit-id probe to the start report when its first
// identity read failed in a way a wrong unit id explains (diag.UnitSuspect).
func (c *Coordinator) startupProbe(ctx context.Context, err error) {
	if c.diag.startupDone.Load() || c.diag.startup == nil {
		return
	}
	if !diag.UnitSuspect(err) {
		return
	}
	if f, ok := c.unitProbe(ctx); ok {
		c.diag.startup.Finding(f)
	}
}

// unitProbe asks the device which unit ids answer (keba.Device.ProbeUnits:
// under the device's gate, the bridge's own connection closed meanwhile)
// and turns the outcome into a finding.
func (c *Coordinator) unitProbe(ctx context.Context) (diagreport.Finding, bool) {
	if c.diag.probe == nil {
		return diagreport.Finding{}, false
	}
	configured := c.deps.Cfg.ModbusUnitID
	res := c.diag.probe(ctx)
	if len(res) == 0 {
		return diagreport.Finding{}, false
	}
	f := diagreport.Finding{Check: diag.CheckUnitProbe, Attrs: []diagreport.Attr{
		{Key: "configured", Value: strconv.Itoa(int(configured))},
	}}
	var answering []byte
	for _, r := range res {
		result := "ok"
		if r.Err != nil {
			result = "error"
			if code, _, ok := diag.ModbusCode(r.Err); ok {
				result = string(code)
			}
		} else {
			answering = append(answering, r.Unit)
		}
		f.Attrs = append(f.Attrs, diagreport.Attr{Key: "unit_" + strconv.Itoa(int(r.Unit)) + ".result", Value: result})
	}
	switch {
	case slices.Contains(answering, configured):
		f.Result = diagreport.FindingOK
		f.Detail = fmt.Sprintf("unit %d (MODBUS_UNIT_ID) answers", configured)
	case len(answering) > 0:
		f.Result = diagreport.FindingWarn
		f.Detail = fmt.Sprintf("unit %d answers, MODBUS_UNIT_ID is %d", answering[0], configured)
		f.Attrs = append(f.Attrs, diagreport.Attr{Key: "answering", Value: strconv.Itoa(int(answering[0]))})
	default:
		f.Result = diagreport.FindingFail
		f.Detail = "no probed unit id answered: Modbus TCP may be off on the wallbox, or another client holds its connection"
	}
	return f, true
}

// pollAttempt is the attempt of one poll group's read.
func (c *Coordinator) pollAttempt(g keba.Group) func(error, ...diagreport.Attr) {
	return c.diag.attempts.Attempt(diag.Attempt{Step: diag.StepPoll + "-" + string(g), Quiet: true})
}

// readingErr is the failure of a reading for the reports: every register
// error, not the unmapped enum codes (a catalog gap, reported as a device
// profile) nor the cancellation of a shutdown.
func readingErr(r keba.Reading) error {
	var errs []error
	for _, err := range r.Errs {
		if errors.Is(err, keba.ErrUnknownCode) || errors.Is(err, context.Canceled) {
			continue
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// noteReading keeps a reading's register errors and feeds the recordings.
func (c *Coordinator) noteReading(g keba.Group, r keba.Reading) {
	c.diag.mu.Lock()
	for addr := range r.Raw {
		delete(c.diag.readErrs, addr)
	}
	maps.Copy(c.diag.readErrs, r.Failed)
	fns := slices.Collect(maps.Values(c.diag.watchers))
	c.diag.mu.Unlock()
	for _, fn := range fns {
		fn(g, r)
	}
}

// watch registers fn for every reading and returns the func that removes
// it.
func (c *Coordinator) watch(fn func(keba.Group, keba.Reading)) func() {
	c.diag.mu.Lock()
	defer c.diag.mu.Unlock()
	if c.diag.watchers == nil {
		c.diag.watchers = map[int]func(keba.Group, keba.Reading){}
	}
	c.diag.nextWatch++
	n := c.diag.nextWatch
	c.diag.watchers[n] = fn
	return func() {
		c.diag.mu.Lock()
		delete(c.diag.watchers, n)
		c.diag.mu.Unlock()
	}
}

// unmappedReport cuts a device profile when a poll first meets an enum
// code the catalog does not map: the report the maintainer needs to map
// it (code value-unmapped). From the cached registers, no extra read.
func (c *Coordinator) unmappedReport(trigger string) {
	if c.diag.reports == nil || c.ident.Load() == nil {
		return
	}
	rec := c.diag.reports.Begin(diagreport.KindDevice, diagreport.Begin{Subject: diag.Subject, Model: c.model(), Trigger: trigger, KeepLog: true})
	c.identify(rec)
	rec.SetDevice(c.profile(rec))
	rec.Finish(nil)
}

// reportCommand records a failed command: the request, the typed cause,
// the Modbus traffic since the command started, and the target register
// read back after commandFollow. One report per target at a time.
func (c *Coordinator) reportCommand(ctx context.Context, j *writeJob, err error, start time.Time) {
	if c.diag.reports == nil || err == nil || errors.Is(err, context.Canceled) {
		return
	}
	c.diag.mu.Lock()
	if c.diag.commandOpen[j.target] {
		c.diag.mu.Unlock()
		return
	}
	if c.diag.commandOpen == nil {
		c.diag.commandOpen = map[string]bool{}
	}
	c.diag.commandOpen[j.target] = true
	c.diag.mu.Unlock()

	rec := c.diag.reports.Begin(diagreport.KindCommand, diagreport.Begin{
		Subject: diag.Subject, Model: c.model(), Trigger: "set",
		History: c.deps.Now().Sub(start) + commandHistory, KeepLog: true,
	})
	c.identify(rec)
	attrs := []diagreport.Attr{
		{Key: "command", Value: j.desc},
		{Key: "register", Value: j.target},
	}
	if j.topic != "" {
		attrs = append(attrs, diagreport.Attr{Key: "topic", Value: j.topic}, diagreport.Attr{Key: "payload", Value: j.payload})
	} else {
		attrs = append(attrs, diagreport.Attr{Key: "source", Value: "web"})
	}
	st := rec.Step(diag.StepCommand, attrs...)
	st.End(err)
	c.reporting.Go(func() {
		// The bridge that stops keeps the report, without the look back.
		select {
		case <-ctx.Done():
		case <-time.After(commandFollow):
			if s, ok := c.readback(ctx, j.item); ok {
				rec.Section(s)
			}
		}
		c.diag.traffic.Attach(rec, start)
		rec.Finish(err)
		c.diag.mu.Lock()
		delete(c.diag.commandOpen, j.target)
		c.diag.mu.Unlock()
	})
}

// readback reads the command's target back through the paced device: its
// read counterpart, or — for a write-only item — what this process wrote
// last. It says what the wallbox reports, not what the car does.
func (c *Coordinator) readback(ctx context.Context, it *keba.Item) (diagreport.Section, bool) {
	if it == nil {
		return diagreport.Section{}, false
	}
	sec := diagreport.Section{
		Source: "wallbox", Title: "Target after the command",
		Text: "The target register as the wallbox reported it after the command. It says what the wallbox reports, not what the car or the relays physically did.",
	}
	sec.Attrs = append(sec.Attrs, diagreport.Attr{Key: "item", Value: it.Key}, diagreport.Attr{Key: "write_register", Value: strconv.Itoa(int(it.Write.Address))})
	c.mu.Lock()
	if w, ok := c.written[it.Key]; ok {
		sec.Attrs = append(sec.Attrs, diagreport.Attr{Key: "last_written", Value: strconv.Itoa(int(w))})
	}
	c.mu.Unlock()
	if it.Read == nil {
		sec.Text += " This item has no read register (the guide pairs none with it); its state is the last value written."
		return sec, true
	}
	ctx, cancel := context.WithTimeout(ctx, readbackTimeout)
	defer cancel()
	r := c.deps.Device.ReadItems(ctx, []*keba.Item{it}, c.firmwareRaw())
	sec.Attrs = append(sec.Attrs, diagreport.Attr{Key: "read_register", Value: strconv.Itoa(int(it.Read.Address))})
	if raw, ok := r.Raw[it.Read.Address]; ok {
		sec.Attrs = append(sec.Attrs,
			diagreport.Attr{Key: "raw", Value: strconv.FormatUint(uint64(raw), 10)},
			diagreport.Attr{Key: "value", Value: fmt.Sprint(r.Values[it.Key])})
	} else if err := r.Err(); err != nil {
		sec.Attrs = append(sec.Attrs, diagreport.Attr{Key: "error", Value: err.Error()})
	}
	return sec, true
}

// reportRefusal records a command the bridge refused before it reached
// the wallbox: one it could not parse, or the queue dropped. The same
// refusal — subject is the topic it counts for — is reported once per
// refusalQuiet, and refusalMax of all in that time.
func (c *Coordinator) reportRefusal(subject, topic, payload string, err *diag.Refusal) {
	if c.diag.reports == nil {
		return
	}
	key := subject + "\x00" + err.Event + "\x00" + refusalKind(err)
	now := c.deps.Now()
	c.diag.mu.Lock()
	maps.DeleteFunc(c.diag.refusedAt, func(_ string, at time.Time) bool { return now.Sub(at) >= refusalQuiet })
	if _, ok := c.diag.refusedAt[key]; ok || len(c.diag.refusedAt) >= refusalMax {
		c.diag.mu.Unlock()
		return
	}
	if c.diag.refusedAt == nil {
		c.diag.refusedAt = map[string]time.Time{}
	}
	c.diag.refusedAt[key] = now
	c.diag.mu.Unlock()

	rec := c.diag.reports.Begin(diagreport.KindCommand, diagreport.Begin{
		Subject: diag.Subject, Model: c.model(), Trigger: "set", History: commandHistory, KeepLog: true,
	})
	c.identify(rec)
	attrs := []diagreport.Attr{{Key: "event", Value: err.Event}}
	if topic != "" {
		attrs = append(attrs, diagreport.Attr{Key: "topic", Value: topic}, diagreport.Attr{Key: "payload", Value: payload})
	}
	st := rec.Step(diag.StepCommand, attrs...)
	st.End(err)
	rec.Finish(err)
}

// refusalKind names the kind of a refusal's cause, without the text of the
// command an error message quotes.
func refusalKind(err error) string {
	for _, k := range []error{
		keba.ErrUnknownItem, keba.ErrNotWritable, keba.ErrValue, evcc.ErrCommand, ErrNotReady, ErrWriteQueueFull,
	} {
		if errors.Is(err, k) {
			return k.Error()
		}
	}
	return ""
}

// profileCatalog is every item the bridge knows, the opt-in RFID item
// included, so the profile can say why one is left out.
var profileCatalog = keba.NewCatalog(true)

// profile is the wallbox's register excerpt from the last polls: every
// register the catalog knows, its current value and what the bridge makes
// of it. It reads nothing itself, so it never probes a register the
// catalog does not know. It names the RFID card it shows in rec, the report
// the profile goes into: a poll may have read it after identify.
func (c *Coordinator) profile(rec *diagreport.Recorder) diagreport.DeviceProfile {
	id := c.ident.Load()
	c.mu.Lock()
	raw := maps.Clone(c.raw)
	written := maps.Clone(c.written)
	c.mu.Unlock()
	c.diag.mu.Lock()
	readErrs := maps.Clone(c.diag.readErrs)
	c.diag.mu.Unlock()

	p := diagreport.DeviceProfile{Identity: []diagreport.Attr{{Key: "brand", Value: "KEBA"}}}
	var fw uint32
	if id != nil {
		fw = id.firmwareRaw
		prod := keba.DecodeProduct(id.productCode)
		p.Known = prod.Valid && prod.Family == 4
		p.Identity = append(p.Identity,
			diagreport.Attr{Key: "model", Value: keba.ModelName(id.productCode)},
			diagreport.Attr{Key: "type", Value: keba.ProductDescription(id.productCode)},
			diagreport.Attr{Key: "product_code", Value: strconv.FormatUint(uint64(id.productCode), 10)},
			diagreport.Attr{Key: "firmware", Value: id.firmware},
			diagreport.Attr{Key: "hw_version", Value: id.hwRevision},
			diagreport.Attr{Key: "serial", Value: id.serial},
		)
	}
	hassOn := c.deps.Cfg.HASSEnable
	byRead := map[uint16][]*keba.Item{}
	var reads []*keba.Register
	for _, it := range profileCatalog.Items {
		if it.Read != nil {
			if _, ok := byRead[it.Read.Address]; !ok {
				reads = append(reads, it.Read)
			}
			byRead[it.Read.Address] = append(byRead[it.Read.Address], it)
		}
	}
	for _, reg := range reads {
		items := byRead[reg.Address]
		cp := diagreport.Capability{
			Key: strconv.Itoa(int(reg.Address)), Name: reg.Name, Type: "uint32", Access: "read",
			Coverage: diagreport.CoverageCurated, Mapping: itemKeys(items),
		}
		for _, it := range items {
			if it.Unit != "" {
				cp.Unit = it.Unit
			}
			if it.Kind == keba.KindEnum {
				cp.Values = keba.Labels(it)
			}
			if hassOn {
				cp.Entities = append(cp.Entities, entityOf(it))
			}
		}
		v, ok := raw[reg.Address]
		switch {
		case items[0].RFID && !c.deps.Cfg.RFIDEnable:
			cp.Coverage, cp.Reason = diagreport.CoverageSkipped, "RFID_ENABLE is off: the card number is personal data and not read"
		case readErrs[reg.Address] != nil:
			cp.Coverage, cp.Reason = diagreport.CoverageSkipped, "read failed: "+readErrs[reg.Address].Error()
		case ok:
			cp.Value = valueText(items, v, fw)
			if items[0].RFID {
				identifyRFID(rec, v)
			}
			for _, it := range items {
				if _, err := keba.Decode(it, v, fw); errors.Is(err, keba.ErrUnknownCode) {
					cp.Coverage, cp.Mapping = diagreport.CoverageUnknown, it.Key
					cp.Value = strconv.FormatUint(uint64(v), 10)
				}
			}
		}
		p.Capabilities = append(p.Capabilities, cp)
	}
	for _, it := range profileCatalog.Items {
		if it.Write == nil {
			continue
		}
		cp := diagreport.Capability{
			Key: strconv.Itoa(int(it.Write.Address)), Name: it.Write.Name, Type: "uint16", Access: "write",
			Coverage: diagreport.CoverageCurated, Mapping: it.Key, Range: writeRange(it),
		}
		for _, o := range it.Options {
			if o.Write >= 0 {
				cp.Values = append(cp.Values, o.Label)
			}
		}
		if w, ok := written[it.Key]; ok {
			cp.Value = strconv.Itoa(int(w))
		}
		if hassOn && it.Read == nil {
			cp.Entities = append(cp.Entities, entityOf(it))
		}
		p.Capabilities = append(p.Capabilities, cp)
	}
	return p
}

func itemKeys(items []*keba.Item) string {
	keys := make([]string, 0, len(items))
	for _, it := range items {
		keys = append(keys, it.Key)
	}
	return strings.Join(keys, ",")
}

// valueText is a register's value as its items publish it, with the raw
// value when it differs. The RFID card has no raw value beside it: that is
// the same number again.
func valueText(items []*keba.Item, raw, fw uint32) string {
	v, _ := keba.Decode(items[0], raw, fw)
	s := fmt.Sprint(v)
	if r := strconv.FormatUint(uint64(raw), 10); r != s && !items[0].RFID {
		return s + " (raw " + r + ")"
	}
	return s
}

func writeRange(it *keba.Item) string {
	parts := make([]string, 0, len(it.WriteRanges))
	for _, r := range it.WriteRanges {
		parts = append(parts, strconv.FormatFloat(r[0], 'f', -1, 64)+".."+strconv.FormatFloat(r[1], 'f', -1, 64))
	}
	return strings.Join(parts, ",")
}

func entityOf(it *keba.Item) diagreport.Entity {
	return diagreport.Entity{Platform: string(it.Platform), ObjectID: it.Key, Category: it.Category, DeviceClass: it.DeviceClass}
}
