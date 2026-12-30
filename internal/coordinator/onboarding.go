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
	"sync"
	"time"

	bridgeui "github.com/SukramJ/go-bridgeui"
	"github.com/SukramJ/go-bridgeui/diagreport"

	"github.com/SukramJ/go-keba2mqtt/internal/diag"
	"github.com/SukramJ/go-keba2mqtt/internal/keba"
)

// Onboarding offers the device actions of the diagnostics section for the
// one wallbox: its register excerpt (device profile) and the learn
// recording. Both only read what the polls already read; nothing probes a
// register the catalog does not know, and nothing writes. It satisfies
// go-bridgeui's Onboarding.
type Onboarding struct{ c *Coordinator }

// Onboarding returns the coordinator's device actions.
func (c *Coordinator) Onboarding() *Onboarding { return &Onboarding{c: c} }

// check accepts the dashboard's ids of the wallbox: its serial once known,
// "wallbox" before.
func (o *Onboarding) check(device string) error {
	id := o.c.ident.Load()
	if id == nil {
		if device == diag.Subject {
			return bridgeui.ErrNotReady
		}
		return fmt.Errorf("%w: %s", bridgeui.ErrUnknownDevice, device)
	}
	if device != id.serial && device != diag.Subject {
		return fmt.Errorf("%w: %s", bridgeui.ErrUnknownDevice, device)
	}
	return nil
}

// DeviceProfile is the register excerpt of the last polls with each
// register's coverage: curated (a catalog item maps it), unknown (its
// value is an enum code the catalog does not map), skipped (the RFID
// register while RFID_ENABLE is off, a register whose read failed).
func (o *Onboarding) DeviceProfile(ctx context.Context, device string) (string, diagreport.DeviceProfile, error) {
	rec := diagreport.FromContext(ctx)
	o.c.identify(rec) // first, so that the report of a refusal has them too
	if err := o.check(device); err != nil {
		return "", diagreport.DeviceProfile{}, err
	}
	o.c.diag.traffic.Attach(rec, o.c.deps.Now().Add(-o.c.deps.Cfg.RefreshNowDuration()))
	return o.c.model(), o.c.profile(rec), nil
}

// Watch feeds every value the polls read into a learn recording: a change
// per item whose value differs from the one before, an event per unmapped
// enum code and per failed register. While it runs the config group is
// read as often as the now group (the device's pacing stays); the static
// group keeps its interval.
func (o *Onboarding) Watch(_ context.Context, device string, rec *diagreport.Recorder) ([]diagreport.Attr, time.Duration, func(), error) {
	if err := o.check(device); err != nil {
		return nil, 0, nil, err
	}
	c := o.c
	rec.SetModel(c.model())
	c.mu.Lock()
	last := map[string]string{}
	for k, v := range c.values {
		last[k] = fmt.Sprint(v)
	}
	tag := c.raw[keba.RegRFID.Address]
	c.mu.Unlock()
	c.identify(rec)
	identifyRFID(rec, tag) // the one in the baseline; a poll may have read another since
	baseline := make([]diagreport.Attr, 0, len(last))
	for _, k := range slices.Sorted(maps.Keys(last)) {
		baseline = append(baseline, diagreport.Attr{Key: k, Value: last[k]})
	}
	var mu sync.Mutex
	stopWatch := c.watch(func(_ keba.Group, r keba.Reading) {
		mu.Lock()
		defer mu.Unlock()
		for _, k := range slices.Sorted(maps.Keys(r.Values)) {
			v := fmt.Sprint(r.Values[k])
			if k == keba.KeyRFID {
				identifyRFID(rec, r.Raw[keba.RegRFID.Address])
			}
			if old, ok := last[k]; !ok || old != v {
				rec.Change(k, old, v)
				last[k] = v
			}
		}
		for _, err := range r.Errs {
			if errors.Is(err, keba.ErrUnknownCode) {
				rec.Event("unmapped", err.Error())
			}
		}
		for _, addr := range slices.Sorted(maps.Keys(r.Failed)) {
			rec.Event("read_failed", strconv.Itoa(int(addr))+": "+r.Failed[addr].Error())
		}
	})
	c.diag.recordings.Add(1)
	var once sync.Once
	stop := func() {
		once.Do(func() {
			stopWatch()
			c.diag.recordings.Add(-1)
		})
	}
	return baseline, c.deps.Cfg.RefreshNowDuration(), stop, nil
}
