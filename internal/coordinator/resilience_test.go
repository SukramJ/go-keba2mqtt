// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package coordinator

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"
	"sukramj.dev/go-hamqtt/publisher"
	"sukramj.dev/go-modbus"
	"sukramj.dev/go-modbus/modbustest"

	"github.com/SukramJ/go-keba2mqtt/internal/evcc"
	"github.com/SukramJ/go-keba2mqtt/internal/hass"
	"github.com/SukramJ/go-keba2mqtt/internal/keba"
)

const bundleTopic = "homeassistant/device/" + testSerial + "/config"

func (f *fixture) connected() string {
	b, _ := f.broker.raw(hass.ConnectedTopic(f.cfg.MQTTTopic))
	return string(b)
}

// dropLink cuts the connection the way a wallbox that restarts does.
func (f *fixture) dropLink() { _ = f.client.Close() }

// The document is gone from the broker while the link stayed: Home
// Assistant's birth has to bring it back, past the deduplication.
func TestABirthSendsTheDocumentAgain(t *testing.T) {
	t.Parallel()
	f := start(t, "")
	has := func() bool { _, ok := f.broker.raw(bundleTopic); return ok }
	eventually(t, "discovery document", has)
	f.broker.mu.Lock()
	delete(f.broker.retained, bundleTopic)
	f.broker.mu.Unlock()
	f.broker.deliver("homeassistant/status", publisher.BirthPayload)
	eventually(t, "the document after the birth", has)
}

// A subscription the broker refuses must not keep the values away.
func TestARefusedSubscriptionDoesNotStopThePolling(t *testing.T) {
	t.Parallel()
	f := boot(t, "", func(s *setup) {
		s.broker.refuse = func(filter string) error {
			if filter == "homeassistant/status" {
				return errors.New("not authorized")
			}
			return nil
		}
	})
	f.waitVal(t, f.topic("now", keba.KeyChargingState), "Charging")
	f.set("now", keba.KeyChargingCurrent, "10")
	f.waitWrites(t, current(10000))
}

// While the bridge waits for Home Assistant it already takes commands, and
// says `connected` 2 only when it does.
func TestACommandDuringTheBirthGraceIsWritten(t *testing.T) {
	t.Parallel()
	f := boot(t, "HASS_BIRTH_GRACETIME: 30\n", nil)
	eventually(t, "connected 2", func() bool { return f.connected() == "2" })
	eventually(t, "the command subscription", func() bool {
		f.broker.mu.Lock()
		defer f.broker.mu.Unlock()
		return f.broker.handlers[hass.CommandFilter(f.cfg.MQTTTopic)] != nil
	})
	f.set("now", keba.KeyChargingCurrent, "0")
	f.waitWrites(t, current(0))
}

// Before the wallbox has been read, `connected` is not 2, and a stop that
// arrives is carried out as soon as it has been.
func TestAStopBeforeTheIdentityIsMadeUpFor(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		send [][3]string
		want []modbustest.Write
	}{
		"stop":              {[][3]string{{"now", keba.KeyChargingCurrent, "0"}}, []modbustest.Write{current(0)}},
		"evcc stop":         {[][3]string{{evcc.Group, evcc.CmdEnable, "false"}}, []modbustest.Write{current(0)}},
		"cancelled":         {[][3]string{{"now", keba.KeyChargingCurrent, "0"}, {"now", keba.KeyChargingCurrent, "16"}}, nil},
		"another command":   {[][3]string{{"now", keba.KeyChargingCurrent, "10"}}, nil},
		"maxcurrent, after": {[][3]string{{evcc.Group, evcc.CmdEnable, "false"}, {evcc.Group, evcc.CmdMaxCurrent, "10"}}, []modbustest.Write{current(0)}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var ready atomic.Bool
			f := boot(t, "EVCC_ENABLE: true\n", func(s *setup) {
				s.device.read = func(*keba.Item) error {
					if !ready.Load() {
						return errors.New("still booting")
					}
					return nil
				}
			})
			eventually(t, "the command subscription", func() bool {
				f.broker.mu.Lock()
				defer f.broker.mu.Unlock()
				return f.broker.handlers[hass.CommandFilter(f.cfg.MQTTTopic)] != nil
			})
			for _, s := range tc.send {
				f.set(s[0], s[1], s[2])
			}
			time.Sleep(30 * time.Millisecond)
			if c := f.connected(); c == "2" {
				t.Error("connected is 2 before the wallbox was read")
			}
			ready.Store(true)
			f.waitVal(t, f.topic("now", keba.KeyChargingState), "Charging")
			if tc.want == nil {
				time.Sleep(100 * time.Millisecond)
			}
			f.waitWrites(t, tc.want...)
		})
	}
}

// A lost answer for the firmware register must not decide the energy scale
// for the whole run.
func TestALostFirmwareAnswerDoesNotFixTheEnergyScale(t *testing.T) {
	t.Parallel()
	var failed atomic.Bool
	f := boot(t, "", func(s *setup) {
		s.bank.SetUint32(keba.RegFirmware.Address, 10200)
		s.device.read = func(it *keba.Item) error {
			if it.Key == keba.KeyFirmware && failed.CompareAndSwap(false, true) {
				return errors.New("timeout")
			}
			return nil
		}
	})
	f.waitVal(t, f.topic("now", keba.KeyTotalEnergy), 1234.567)
}

// A wallbox whose firmware cannot be read at all is still served.
func TestAFirmwareThatIsNeverReadDoesNotStopTheBridge(t *testing.T) {
	t.Parallel()
	f := boot(t, "", func(s *setup) {
		s.device.read = func(it *keba.Item) error {
			if it.Key == keba.KeyFirmware {
				return errors.New("illegal address")
			}
			return nil
		}
	})
	f.waitVal(t, f.topic("now", keba.KeyChargingState), "Charging")
}

// The wallbox is updated while the bridge runs: it restarts, and its new
// firmware counts from then on.
func TestAFirmwareUpdateChangesTheEnergyScale(t *testing.T) {
	t.Parallel()
	f := startWith(t, "", func(_ *faultyDevice, b *modbustest.Bank) {
		b.SetUint32(keba.RegFirmware.Address, 10200)
	})
	energy := f.topic("now", keba.KeyTotalEnergy)
	f.waitVal(t, energy, 1234.567)
	f.bank.SetUint32(keba.RegFirmware.Address, 10201)
	f.dropLink()
	f.waitVal(t, energy, 123.4567)
	f.waitVal(t, f.topic("static", keba.KeyFirmware), "1.2.1")
	eventually(t, "the document with the new firmware", func() bool {
		b, _ := f.broker.raw(bundleTopic)
		return strings.Contains(string(b), `"1.2.1"`)
	})
}

// Another wallbox at the same address is not served under the old serial.
func TestAReplacedWallboxEndsTheRun(t *testing.T) {
	t.Parallel()
	f := start(t, "")
	f.bank.SetUint32(keba.RegSerialNumber.Address, 99999999)
	f.dropLink()
	f.set("now", keba.KeyChargingCurrent, "10")
	select {
	case err := <-f.ended:
		f.stopped = true
		if !errors.Is(err, ErrWallboxReplaced) {
			t.Errorf("Run = %v, want ErrWallboxReplaced", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("the bridge goes on with another wallbox")
	}
	if w := f.bank.Writes(); len(w) != 0 {
		t.Errorf("writes to the other wallbox: %v", w)
	}
}

// `online` means that the wallbox answers, not that a socket is open.
func TestOnlineFollowsTheAnswers(t *testing.T) {
	t.Parallel()
	var silent atomic.Bool
	f := startWith(t, "", func(d *faultyDevice, _ *modbustest.Bank) {
		d.read = func(*keba.Item) error {
			if silent.Load() {
				return errors.New("no answer")
			}
			return nil
		}
	})
	online := hass.OnlineTopic("keba", testSerial)
	f.waitVal(t, online, true)
	silent.Store(true)
	f.waitVal(t, online, false)
	eventually(t, "connected 1", func() bool { return f.connected() == "1" })
	// A new connection alone changes nothing.
	f.dropLink()
	eventually(t, "the reconnect", f.client.IsConnected)
	for range 20 {
		if v, _ := f.broker.val(online); v != false {
			t.Fatal("online is true after a reconnect without an answer")
		}
		time.Sleep(5 * time.Millisecond)
	}
	silent.Store(false)
	f.waitVal(t, online, true)
	eventually(t, "connected 2", func() bool { return f.connected() == "2" })
}

// After a reconnect every group is read at once, and a command is not
// skipped because of what the wallbox reported before it.
func TestAReconnectForgetsWhatTheWallboxReported(t *testing.T) {
	t.Parallel()
	f := start(t, "REFRESH_NOW: 3600\n")
	f.set("now", keba.KeyChargingCurrent, "10")
	f.waitWrites(t, current(10000))
	f.waitVal(t, f.topic("now", keba.KeyChargingCurrent), 10)
	f.bank.SetUint32(keba.RegMaxChargingCurrent.Address, 6000)
	f.dropLink()
	f.waitVal(t, f.topic("now", keba.KeyChargingCurrent), 6)
	f.set("now", keba.KeyChargingCurrent, "10")
	f.waitWrites(t, current(10000), current(10000))
}

// A stop that could not be written during an outage is written once the
// wallbox answers again; a later start takes it back.
func TestAStopDuringAnOutageIsMadeUpFor(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		then []string
		want []modbustest.Write
	}{
		"stop":            {nil, []modbustest.Write{current(0)}},
		"start afterward": {[]string{"10"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var away atomic.Bool
			var tries atomic.Int32
			f := startWith(t, "", func(d *faultyDevice, _ *modbustest.Bank) {
				d.write = func(*keba.Device, *keba.Register, uint16) (bool, error) {
					if away.Load() {
						tries.Add(1)
						return true, modbus.ErrNotConnected
					}
					return false, nil
				}
			})
			away.Store(true)
			f.set("now", keba.KeyChargingCurrent, "0")
			want := int32(writeRetries) //nolint:gosec // a small constant
			eventually(t, "the attempts", func() bool { return tries.Load() == want })
			for _, v := range tc.then {
				f.set("now", keba.KeyChargingCurrent, v)
				want += int32(writeRetries) //nolint:gosec // a small constant
				eventually(t, "the attempts", func() bool { return tries.Load() == want })
			}
			time.Sleep(20 * time.Millisecond)
			away.Store(false)
			f.dropLink()
			if tc.want == nil {
				time.Sleep(300 * time.Millisecond)
			}
			f.waitWrites(t, tc.want...)
			time.Sleep(100 * time.Millisecond)
			if w := f.bank.Writes(); !slices.Equal(w, tc.want) {
				t.Errorf("writes %v, want %v once", w, tc.want)
			}
		})
	}
}

// What a switched-off option once published does not stay on the broker.
func TestTopicsOfSwitchedOffOptionsAreCleared(t *testing.T) {
	t.Parallel()
	rfid := hass.StateTopic("keba", testSerial, "now", keba.KeyRFID)
	status := hass.StateTopic("keba", testSerial, evcc.Group, evcc.KeyStatus)
	old := func(s *setup) {
		s.broker.retained[rfid] = []byte(`{"val":"CAFE"}`)
		s.broker.retained[status] = []byte(`{"val":"C"}`)
	}
	t.Run("off", func(t *testing.T) {
		t.Parallel()
		f := boot(t, "", old)
		eventually(t, "the cleared topics", func() bool {
			_, a := f.broker.raw(rfid)
			_, b := f.broker.raw(status)
			return !a && !b
		})
	})
	t.Run("on", func(t *testing.T) {
		t.Parallel()
		f := boot(t, "RFID_ENABLE: true\nEVCC_ENABLE: true\n", old)
		f.waitVal(t, f.topic("now", keba.KeyChargingState), "Charging")
		if _, ok := f.broker.raw(rfid); !ok {
			t.Error("the RFID topic in use was cleared")
		}
	})
}

// 256 remembered codes are no reason to report the next one at every poll.
func TestAFullMemoryOfUnknownCodesStaysQuiet(t *testing.T) {
	t.Parallel()
	f := start(t, "")
	f.c.mu.Lock()
	f.c.unmappedSeen = map[string]struct{}{}
	for i := range 256 {
		f.c.unmappedSeen[strings.Repeat("x", i+1)] = struct{}{}
	}
	f.c.mu.Unlock()
	r := keba.Reading{Errs: []error{keba.ErrUnknownCode}}
	for range 2 {
		if f.c.logReadErrors(f.c.log, r) {
			t.Error("reported as new although it cannot be remembered")
		}
	}
}

// A page that gives up waiting says that the write is still under way.
func TestAnEndedWebWriteSaysItIsStillUnderWay(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	f := startWith(t, "", func(d *faultyDevice, _ *modbustest.Bank) {
		d.write = func(*keba.Device, *keba.Register, uint16) (bool, error) {
			<-release
			return false, nil
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := f.c.Write(ctx, keba.KeyChargingCurrent, "10")
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "under way") {
		t.Errorf("Write = %v", err)
	}
	f.waitWrites(t, current(10000))
}

// A command failed and the bridge is restarted at once: the report that
// explains it is kept.
func TestTheStopFinishesReportsUnderWay(t *testing.T) {
	t.Parallel()
	f := startDiag(t, "", 0, func(b *modbustest.Bank) { b.ReadOnly(keba.RegSetFailsafeTimeout.Address) })
	f.waitReport(t, diagreport.KindStartup, diagreport.CodeOK)
	f.set("config", keba.KeyFailsafeTimeout, "60")
	eventually(t, "the failed command", func() bool {
		f.c.diag.mu.Lock()
		defer f.c.diag.mu.Unlock()
		return len(f.c.diag.commandOpen) > 0
	})
	f.stop()
	if got := f.store.List(diagreport.KindCommand); len(got) != 1 {
		t.Errorf("%d command reports after the stop, want 1", len(got))
	}
}

// A wallbox that is still booting drops the connection before it has named
// itself: the bridge connects again rather than reading a dead socket.
func TestALinkLostBeforeTheIdentityIsConnectedAgain(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	f := boot(t, "", func(s *setup) {
		s.device.read = func(it *keba.Item) error {
			if it.Key == keba.KeySerial && n.Add(1) <= 2 {
				_ = s.device.Close()
				return modbus.ErrNotConnected
			}
			return nil
		}
	})
	f.waitVal(t, f.topic("now", keba.KeyChargingState), "Charging")
}
