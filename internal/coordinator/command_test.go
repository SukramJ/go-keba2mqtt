// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package coordinator

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sukramj.dev/go-modbus/modbustest"

	"github.com/SukramJ/go-keba2mqtt/internal/keba"
)

// errNoAnswer stands for a request the wallbox did not answer.
var errNoAnswer = errors.New("no answer")

func current(raw uint16) modbustest.Write {
	return modbustest.Write{Address: keba.RegSetChargingCurrent.Address, Value: raw}
}

// The wallbox reports the old limit after a write: the next command is
// compared with what was written too, not only with that report.
func TestACommandIsWrittenWhileTheReportLags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		reported      uint32
		first, second string
		want          []modbustest.Write
	}{
		{"stop", 0, "16", "0", []modbustest.Write{current(16000), current(0)}},
		{"start", 16000, "0", "16", []modbustest.Write{current(0), current(16000)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := startWith(t, "", func(_ *faultyDevice, b *modbustest.Bank) {
				b.OnWrite(func(uint16, uint16) {}) // the read registers stay
				b.SetUint32(keba.RegMaxChargingCurrent.Address, tc.reported)
			})
			f.waitVal(t, f.topic("now", keba.KeyChargingCurrent), tc.reported/1000)
			f.set("now", keba.KeyChargingCurrent, tc.first)
			f.waitWrites(t, tc.want[0])
			f.set("now", keba.KeyChargingCurrent, tc.second)
			f.waitWrites(t, tc.want...)
		})
	}
}

// A write whose answer was lost may have reached the wallbox: the next
// command is written even when it equals the last value read.
func TestACommandIsWrittenAfterALostAnswer(t *testing.T) {
	t.Parallel()
	var lose atomic.Bool
	lose.Store(true)
	f := startWith(t, "REFRESH_NOW: 3600\n", func(d *faultyDevice, b *modbustest.Bank) {
		b.SetUint32(keba.RegMaxChargingCurrent.Address, 0)
		d.write = func(dev *keba.Device, reg *keba.Register, v uint16) (bool, error) {
			if !lose.Load() {
				return false, nil
			}
			_ = dev.WriteRegister(context.Background(), reg, v)
			return true, errNoAnswer
		}
	})
	f.waitVal(t, f.topic("now", keba.KeyChargingCurrent), 0)
	f.set("now", keba.KeyChargingCurrent, "16")
	eventually(t, "every attempt", func() bool { return len(f.bank.Writes()) == writeRetries })
	lose.Store(false)
	f.set("now", keba.KeyChargingCurrent, "0")
	eventually(t, "the stop", func() bool {
		w := f.bank.Writes()
		return w[len(w)-1] == current(0)
	})
}

// A stop is written each time it is sent, also when the wallbox last
// reported no current: something else may have changed it since.
func TestAStopIsAlwaysWritten(t *testing.T) {
	t.Parallel()
	f := start(t, "EVCC_ENABLE: true\nREFRESH_NOW: 3600\n")
	f.set("now", keba.KeyChargingCurrent, "0")
	f.waitWrites(t, current(0))
	f.waitVal(t, f.topic("now", keba.KeyChargingCurrent), 0)
	f.set("now", keba.KeyChargingCurrent, "0")
	f.waitWrites(t, current(0), current(0))
	f.set("evcc", "enable", "false")
	f.waitWrites(t, current(0), current(0), current(0))
}

// A stop that arrives while an earlier write waits for its answer is written
// too: the answer belongs to the earlier one.
func TestAStopDuringAWriteIsWritten(t *testing.T) {
	t.Parallel()
	started, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	f := startWith(t, "REFRESH_NOW: 3600\n", func(d *faultyDevice, _ *modbustest.Bank) {
		d.write = func(dev *keba.Device, reg *keba.Register, v uint16) (bool, error) {
			err := dev.WriteRegister(context.Background(), reg, v)
			first.Do(func() { close(started); <-release })
			return true, err
		}
	})
	f.set("now", keba.KeyChargingCurrent, "0")
	<-started
	f.set("now", keba.KeyChargingCurrent, "0")
	eventually(t, "the second stop queued", func() bool { return f.c.writes.has("5004") })
	close(release)
	f.waitWrites(t, current(0), current(0))
}

// evcc's stop needs nothing from the wallbox, so it does not wait for a
// register that cannot be read.
func TestEVCCStopNeedsNoRead(t *testing.T) {
	t.Parallel()
	f := startWith(t, "EVCC_ENABLE: true\n", func(d *faultyDevice, _ *modbustest.Bank) {
		d.read = func(it *keba.Item) error {
			if it.Key == keba.KeyChargingCurrent {
				return errNoAnswer
			}
			return nil
		}
	})
	f.set("evcc", "enable", "false")
	f.waitWrites(t, current(0))
}

// afterFirst returns the writes behind the first w.
func afterFirst(writes []modbustest.Write, w modbustest.Write) []modbustest.Write {
	i := slices.Index(writes, w)
	if i < 0 {
		return nil
	}
	return writes[i+1:]
}

// runKeepalive runs a fast keepalive until the test ends.
func (f *fixture) runKeepalive(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.c.keepaliveEvery(ctx, 10*time.Millisecond)
	}()
	t.Cleanup(func() { cancel(); <-done })
}

// While a stop is on its way the keepalive has nothing to repeat, and
// afterwards it repeats the stop.
func TestTheKeepaliveFollowsAStop(t *testing.T) {
	t.Parallel()
	stopping, release := make(chan struct{}, 16), make(chan struct{})
	f := startWith(t, "", func(d *faultyDevice, _ *modbustest.Bank) {
		d.write = func(_ *keba.Device, _ *keba.Register, v uint16) (bool, error) {
			if v == 0 {
				select {
				case stopping <- struct{}{}:
				default:
				}
				<-release
			}
			return false, nil
		}
	})
	f.set("now", keba.KeyChargingCurrent, "8")
	f.waitWrites(t, current(8000))
	f.set("now", keba.KeyChargingCurrent, "0")
	<-stopping
	f.runKeepalive(t)
	time.Sleep(100 * time.Millisecond) // several ticks
	close(release)
	eventually(t, "the stop repeated", func() bool {
		return len(afterFirst(f.bank.Writes(), current(0))) >= 3
	})
	if rest := afterFirst(f.bank.Writes(), current(0)); slices.Contains(rest, current(8000)) {
		t.Errorf("writes after the stop: %v", rest)
	}
}

// A stop the wallbox did not take is what the keepalive repeats once the
// wallbox answers again, not the current before it.
func TestTheKeepaliveRepeatsAStopThatFailed(t *testing.T) {
	t.Parallel()
	var down atomic.Bool
	var refused atomic.Int32
	f := startWith(t, "", func(d *faultyDevice, _ *modbustest.Bank) {
		d.write = func(*keba.Device, *keba.Register, uint16) (bool, error) {
			if down.Load() {
				refused.Add(1)
				return true, errNoAnswer
			}
			return false, nil
		}
	})
	f.set("now", keba.KeyChargingCurrent, "8")
	f.waitWrites(t, current(8000))
	down.Store(true)
	f.set("now", keba.KeyChargingCurrent, "0")
	eventually(t, "the stop given up", func() bool { return int(refused.Load()) == writeRetries })
	time.Sleep(50 * time.Millisecond)
	down.Store(false)
	f.runKeepalive(t)
	eventually(t, "a repeated current", func() bool { return len(f.bank.Writes()) >= 3 })
	if rest := f.bank.Writes()[1:]; slices.Contains(rest, current(8000)) {
		t.Errorf("writes after the stop: %v", rest)
	}
}

// evcc's maxcurrent is a limit, not a start: it does not end a stop given
// by Home Assistant or the web UI. evcc's enable does.
func TestMaxcurrentLeavesAStopInForce(t *testing.T) {
	t.Parallel()
	f := start(t, "EVCC_ENABLE: true\n")
	f.set("evcc", "enable", "true")
	f.set("evcc", "maxcurrent", "10")
	f.waitWrites(t, current(10000))
	f.set("now", keba.KeyChargingCurrent, "0")
	f.waitWrites(t, current(10000), current(0))
	f.set("evcc", "maxcurrent", "10")
	f.set("evcc", "maxcurrent", "12")
	time.Sleep(150 * time.Millisecond)
	f.waitWrites(t, current(10000), current(0))
	f.set("evcc", "enable", "true")
	f.waitWrites(t, current(10000), current(0), current(12000))
}

// A keepalive takes a free slot only: it never replaces a queued command.
func TestTheKeepaliveNeverReplacesACommand(t *testing.T) {
	t.Parallel()
	q := newWriteQueue(4)
	stop := &writeJob{target: "5004", desc: "stop"}
	q.push(stop)
	if q.pushFree(&writeJob{target: "5004", desc: "keepalive"}) {
		t.Error("the keepalive took a taken slot")
	}
	if got := q.pop(); got != stop {
		t.Errorf("next job %v, want the command", got)
	}
	if !q.pushFree(&writeJob{target: "5004", desc: "keepalive"}) {
		t.Error("the keepalive was refused a free slot")
	}
}

// keepaliveWrites counts the writes a running keepalive adds in the time of
// several ticks.
func (f *fixture) keepaliveWrites() int {
	time.Sleep(60 * time.Millisecond) // a write already on its way
	n := len(f.bank.Writes())
	time.Sleep(200 * time.Millisecond)
	return len(f.bank.Writes()) - n
}

// Without a command for FAILSAFE_KEEPALIVE_MAX_AGE the keepalive ends, so the
// wallbox's own failsafe takes over. Any command renews it, one that changes
// nothing too; once it has ended only a new charging current starts it, and
// that one is written although the wallbox reported it before.
func TestTheKeepaliveEndsWithoutCommands(t *testing.T) {
	t.Parallel()
	f := start(t, "EVCC_ENABLE: true\nREFRESH_NOW: 3600\n") // the default: 600 s
	f.set("evcc", "maxcurrent", "10")
	f.waitWrites(t, current(10000))
	f.waitVal(t, f.topic("evcc", "maxcurrent"), 10)
	f.runKeepalive(t)

	f.clock.Add(int64(400 * time.Second))
	f.set("evcc", "maxcurrent", "10")
	time.Sleep(50 * time.Millisecond)
	f.clock.Add(int64(400 * time.Second))
	if f.keepaliveWrites() == 0 {
		t.Fatal("the keepalive ended although a command came 400 s ago")
	}

	f.clock.Add(int64(201 * time.Second))
	if n := f.keepaliveWrites(); n != 0 {
		t.Fatalf("%d writes 601 s after the last command", n)
	}

	f.set("config", keba.KeyChargingEnabled, "true")
	eventually(t, "the other command", func() bool {
		return slices.Contains(f.bank.Writes(), modbustest.Write{Address: 5014, Value: 1})
	})
	if n := f.keepaliveWrites(); n != 0 {
		t.Fatalf("%d writes of an ended keepalive after a command for something else", n)
	}

	n := len(f.bank.Writes())
	f.set("evcc", "maxcurrent", "10")
	eventually(t, "the current and its repeats", func() bool { return len(f.bank.Writes()) >= n+2 })
	if got := f.bank.Writes()[n]; got != current(10000) {
		t.Errorf("wrote %v, want the current again", got)
	}
}

// 0 switches the limit off.
func TestTheKeepaliveWithoutAMaximumAge(t *testing.T) {
	t.Parallel()
	f := start(t, "FAILSAFE_KEEPALIVE_MAX_AGE: 0\n")
	f.set("now", keba.KeyChargingCurrent, "8")
	f.waitWrites(t, current(8000))
	f.runKeepalive(t)
	f.clock.Add(int64(24 * time.Hour))
	if f.keepaliveWrites() == 0 {
		t.Error("the keepalive ended without a maximum age")
	}
}

// After the keepalive ended, the next current is written even when it is
// the one the wallbox reported last.
func TestTheFirstCurrentAfterTheKeepaliveIsWritten(t *testing.T) {
	t.Parallel()
	f := start(t, "REFRESH_NOW: 3600\n")
	f.set("now", keba.KeyChargingCurrent, "8")
	f.waitWrites(t, current(8000))
	f.waitVal(t, f.topic("now", keba.KeyChargingCurrent), 8)
	f.clock.Add(int64(601 * time.Second))
	if _, ok := f.c.keepaliveCurrent(); ok {
		t.Fatal("the keepalive did not end")
	}
	f.set("now", keba.KeyChargingCurrent, "8")
	f.waitWrites(t, current(8000), current(8000))
}

// The maximum age does not end a stop: it is repeated until a new current is
// commanded, and that one has the maximum age again.
func TestTheKeepaliveRepeatsAStopWithoutLimit(t *testing.T) {
	t.Parallel()
	f := start(t, "") // the default maximum age: 600 s
	f.set("now", keba.KeyChargingCurrent, "0")
	f.waitWrites(t, current(0))
	f.runKeepalive(t)
	f.clock.Add(int64(24 * time.Hour))
	if f.keepaliveWrites() == 0 {
		t.Fatal("the stop is no longer repeated a day after the command")
	}

	f.set("now", keba.KeyChargingCurrent, "8")
	eventually(t, "the new current", func() bool { return slices.Contains(f.bank.Writes(), current(8000)) })
	f.clock.Add(int64(601 * time.Second))
	if n := f.keepaliveWrites(); n != 0 {
		t.Errorf("%d writes 601 s after the current was commanded", n)
	}
}
