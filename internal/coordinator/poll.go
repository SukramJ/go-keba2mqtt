// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package coordinator

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"strconv"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"
	"sukramj.dev/go-hamqtt/publisher"

	"github.com/SukramJ/go-keba2mqtt/internal/diag"
	"github.com/SukramJ/go-keba2mqtt/internal/evcc"
	"github.com/SukramJ/go-keba2mqtt/internal/hass"
	"github.com/SukramJ/go-keba2mqtt/internal/keba"
)

// pollLoop is the one scheduler for every group.
//
// One loop rather than one goroutine per group, because the groups share
// a single paced wallbox: three loops would only queue behind the same
// gate and make the order in which they get through it an accident. Here
// every pass starts with the `now` group, and a group is due again
// REFRESH_<GROUP> after its previous read STARTED, so a slow read does
// not push the schedule back. After a reconnect every group is due at once,
// the static one first: it says whether the firmware is still the same.
func (c *Coordinator) pollLoop(ctx context.Context) error {
	cfg := c.deps.Cfg
	every := map[keba.Group]time.Duration{
		keba.GroupNow:    cfg.RefreshNowDuration(),
		keba.GroupConfig: cfg.RefreshConfigDuration(),
		keba.GroupStatic: cfg.RefreshStaticDuration(),
	}
	now := c.deps.Now()
	// The static group was just read by Run.
	last := map[keba.Group]time.Time{keba.GroupStatic: now}
	c.log.Info("coordinator.poll_start",
		slog.Duration("now", every[keba.GroupNow]),
		slog.Duration("config", every[keba.GroupConfig]),
		slog.Duration("static", every[keba.GroupStatic]))
	configEvery := every[keba.GroupConfig]
	groups := keba.Groups
	for {
		// A learn recording follows the settings too: while one runs, the
		// config group is read as often as the now group.
		every[keba.GroupConfig] = configEvery
		if c.diag.recordings.Load() > 0 {
			every[keba.GroupConfig] = min(configEvery, every[keba.GroupNow])
		}
		for _, g := range groups {
			select {
			case <-ctx.Done():
				return nil
			default:
			}
			if t, ok := last[g]; ok && c.deps.Now().Sub(t) < every[g] {
				continue
			}
			last[g] = c.deps.Now()
			if err := c.pollGroup(ctx, g); err != nil {
				return err
			}
		}
		groups = keba.Groups
		next := time.Duration(1<<63 - 1)
		for _, g := range keba.Groups {
			next = min(next, last[g].Add(every[g]).Sub(c.deps.Now()))
		}
		if next <= 0 {
			continue
		}
		t := time.NewTimer(next)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		case <-c.repoll:
			t.Stop()
			clear(last)
			groups = afterReconnect
		}
	}
}

// afterReconnect is the order of the first poll on a new connection.
var afterReconnect = []keba.Group{keba.GroupStatic, keba.GroupNow, keba.GroupConfig}

// pollGroup reads one group and publishes what it got. Its only error is
// [ErrWallboxReplaced].
func (c *Coordinator) pollGroup(ctx context.Context, g keba.Group) error {
	log := c.log.With(slog.String("group", string(g)))
	if !c.deps.Device.IsConnected() {
		log.Debug("coordinator.poll_skipped_disconnected")
		return nil
	}
	done := c.pollAttempt(g)
	link := c.linkGen.Load()
	r := c.deps.Device.ReadItems(ctx, c.deps.Catalog.ByGroup(g), c.firmwareRaw())
	if ctx.Err() == nil {
		done(readingErr(r),
			diagreport.Attr{Key: "group", Value: string(g)},
			diagreport.Attr{Key: "registers_read", Value: strconv.Itoa(len(r.Raw))},
			diagreport.Attr{Key: "registers_failed", Value: strconv.Itoa(len(r.Failed))})
	}
	if ctx.Err() != nil {
		return nil //nolint:nilerr // the stop is no failure
	}
	unmapped := c.logReadErrors(log, r)
	if c.linkGen.Load() != link {
		// Read on a connection that is gone; the new one is polled at once.
		return nil
	}
	if g == keba.GroupStatic {
		if err := c.followIdentity(r); err != nil {
			c.log.Error("coordinator.wallbox_replaced", slog.String("err", err.Error()))
			return err
		}
	}
	switch {
	case len(r.Raw) > 0:
		c.answering.Store(true)
		c.makeUpStop()
	case g == keba.GroupNow:
		c.answering.Store(false)
	}
	c.updateUpstream(ctx)
	c.apply(ctx, g, r)
	if unmapped {
		// After apply, so the profile holds the value.
		c.reporting.Go(func() { c.unmappedReport("unmapped") })
	}
	return nil
}

func (c *Coordinator) firmwareRaw() uint32 {
	if id := c.ident.Load(); id != nil {
		return id.firmwareRaw
	}
	return 0
}

// maxUnmapped is how many unknown codes are remembered as reported.
const maxUnmapped = 256

// logReadErrors logs a group's failures: unmapped enum codes once per
// (item, code), everything else at warn. It reports whether an unmapped
// code was new.
func (c *Coordinator) logReadErrors(log *slog.Logger, r keba.Reading) (newUnmapped bool) {
	for _, err := range r.Errs {
		if errors.Is(err, context.Canceled) {
			continue
		}
		if errors.Is(err, keba.ErrUnknownCode) {
			c.mu.Lock()
			if c.unmappedSeen == nil {
				c.unmappedSeen = map[string]struct{}{}
			}
			_, seen := c.unmappedSeen[err.Error()]
			if !seen {
				if len(c.unmappedSeen) < maxUnmapped {
					c.unmappedSeen[err.Error()] = struct{}{}
				} else {
					// It cannot be remembered, so it would be new at every poll.
					seen = true
				}
			}
			c.mu.Unlock()
			if !seen {
				log.Warn(diag.EventValueUnmapped, slog.String("err", err.Error()))
				newUnmapped = true
			}
			continue
		}
		log.Warn("coordinator.read_failed", slog.String("err", err.Error()))
	}
	return newUnmapped
}

// apply caches a reading and publishes every value in it, then the evcc
// profile values that depend on it.
func (c *Coordinator) apply(ctx context.Context, g keba.Group, r keba.Reading) {
	c.noteReading(g, r)
	if len(r.Values) == 0 {
		return
	}
	c.mu.Lock()
	maps.Copy(c.values, r.Values)
	maps.Copy(c.raw, r.Raw)
	c.mu.Unlock()
	c.publishValues(ctx, string(g), r.Values)
	if c.deps.Cfg.EVCCEnable {
		c.publishEVCC(ctx)
	}
}

// publishValues publishes a set of values of one group and mirrors them
// into the web UI store.
func (c *Coordinator) publishValues(ctx context.Context, group string, values map[string]any) {
	id := c.ident.Load()
	if id == nil {
		return
	}
	now := c.deps.Now()
	for key, val := range values {
		t := hass.StateTopic(c.deps.Cfg.MQTTTopic, id.serial, group, key)
		if _, err := c.deps.StatePlane.PublishStatus(ctx, t, publisher.Observation{Value: val, At: now}); err != nil {
			c.log.Log(ctx, c.publishLevel(), "coordinator.publish_failed", slog.String("topic", t), slog.String("err", err.Error()))
		}
	}
	if c.deps.Store != nil {
		c.deps.Store.UpdateGroup(group, values, now)
	}
}

// publishEVCC derives and publishes the evcc profile from everything
// read so far. The state plane deduplicates on the value, so an
// unchanged derivation costs nothing on the wire.
func (c *Coordinator) publishEVCC(ctx context.Context) {
	c.mu.Lock()
	derived := evcc.Derive(maps.Clone(c.values), maps.Clone(c.raw))
	c.mu.Unlock()
	if len(derived) > 0 {
		c.publishValues(ctx, evcc.Group, derived)
	}
}

// refresh re-reads the registers behind items right after a write, so
// Home Assistant and evcc see the effect within a second rather than at
// the next poll.
func (c *Coordinator) refresh(ctx context.Context, items ...*keba.Item) {
	byGroup := map[keba.Group][]*keba.Item{}
	for _, it := range items {
		if it.Read == nil {
			continue
		}
		// Every item that reads the same register moves with it.
		for _, other := range c.deps.Catalog.Items {
			if other.Read != nil && other.Read.Address == it.Read.Address {
				byGroup[other.Group] = append(byGroup[other.Group], other)
			}
		}
	}
	for g, its := range byGroup {
		link := c.linkGen.Load()
		r := c.deps.Device.ReadItems(ctx, its, c.firmwareRaw())
		c.logReadErrors(c.log.With(slog.String("group", string(g))), r)
		if c.linkGen.Load() != link {
			return
		}
		c.apply(ctx, g, r)
	}
}
