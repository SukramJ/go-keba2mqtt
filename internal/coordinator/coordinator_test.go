// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sukramj.dev/go-hamqtt/discovery"
	"sukramj.dev/go-hamqtt/publisher"
	hagomqtt "sukramj.dev/go-hamqtt/publisher/gomqtt"
	"sukramj.dev/go-modbus"
	"sukramj.dev/go-modbus/modbustest"
	"sukramj.dev/go-mqtt"

	"github.com/SukramJ/go-keba2mqtt/internal/config"
	"github.com/SukramJ/go-keba2mqtt/internal/hass"
	"github.com/SukramJ/go-keba2mqtt/internal/keba"
)

const testSerial = "18416854"

func init() {
	startupBackoff = 10 * time.Millisecond
	staticRetry = 10 * time.Millisecond
	watchdogTick = 20 * time.Millisecond
	writeRetryDelay = 10 * time.Millisecond
}

// --- a broker stub -----------------------------------------------------------

type stubMQTT struct {
	mu       sync.Mutex
	retained map[string][]byte
	log      []string
	handlers map[string]mqtt.MessageHandler
	// refuse, when set, decides an error per subscribed filter.
	refuse func(filter string) error
}

func newStubMQTT() *stubMQTT {
	return &stubMQTT{retained: map[string][]byte{}, handlers: map[string]mqtt.MessageHandler{}}
}

func (s *stubMQTT) Publish(_ context.Context, topic string, payload []byte, _ mqtt.QoS, retain bool, _ ...mqtt.PublishOption) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, topic)
	if retain {
		if len(payload) == 0 {
			delete(s.retained, topic)
		} else {
			s.retained[topic] = slices.Clone(payload)
		}
	}
	return nil
}

func (s *stubMQTT) Subscribe(_ context.Context, filter string, _ mqtt.QoS, h mqtt.MessageHandler, _ ...mqtt.SubscribeOption) (mqtt.SubscribeResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refuse != nil {
		if err := s.refuse(filter); err != nil {
			return mqtt.SubscribeResult{}, err
		}
	}
	s.handlers[filter] = h
	return mqtt.SubscribeResult{}, nil
}

func (s *stubMQTT) Unsubscribe(_ context.Context, filter string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.handlers, filter)
	return nil
}

func (s *stubMQTT) deliver(topic, payload string) {
	s.mu.Lock()
	var hs []mqtt.MessageHandler
	for f, h := range s.handlers {
		if publisher.MatchFilter(f, topic) {
			hs = append(hs, h)
		}
	}
	s.mu.Unlock()
	for _, h := range hs {
		h(&mqtt.Message{Topic: topic, Payload: []byte(payload)})
	}
}

// val returns the `val` of a retained status object, and whether it is there.
func (s *stubMQTT) val(topic string) (any, bool) {
	s.mu.Lock()
	b, ok := s.retained[topic]
	s.mu.Unlock()
	if !ok {
		return nil, false
	}
	var obj struct {
		Val any `json:"val"`
	}
	if json.Unmarshal(b, &obj) != nil {
		return string(b), true
	}
	return obj.Val, true
}

func (s *stubMQTT) raw(topic string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.retained[topic]
	return b, ok
}

// --- a simulated P40 -----------------------------------------------------------

// sim is a P40 whose write registers move their read counterparts, the
// way the real wallbox reports a new limit.
func sim(t *testing.T) (*modbustest.Bank, *modbus.Client) {
	t.Helper()
	bank := simBank()
	srv := modbustest.NewServer(t, bank.Handle)
	cl := modbus.New(modbus.Config{Host: srv.Host(), Port: srv.Port(), UnitID: keba.DefaultUnitID, Timeout: time.Second})
	return bank, cl
}

// simBank is the simulated P40's register bank.
func simBank() *modbustest.Bank {
	bank := modbustest.NewBank().MaxRead(2)
	set := func(r *keba.Register, v uint32) { bank.SetUint32(r.Address, v) }
	for _, it := range keba.NewCatalog(true).Items {
		if it.Read != nil {
			set(it.Read, 0)
		}
	}
	set(keba.RegSerialNumber, 18416854)
	set(keba.RegProduct, 4212311)
	set(keba.RegFirmware, 10201)
	set(keba.RegHWRevision, 3)
	set(keba.RegChargingState, keba.StateCharging)
	set(keba.RegCableState, 7)
	set(keba.RegActivePower, 11_040_000) // 11.04 kW in mW
	set(keba.RegTotalEnergy, 1_234_567)  // 123.4567 kWh in 0.1 Wh
	set(keba.RegCurrentL1, 16000)
	set(keba.RegVoltageL1, 230)
	set(keba.RegMaxChargingCurrent, 16000)
	set(keba.RegPhaseSwitchState, 3)
	bank.OnWrite(func(a, v uint16) {
		switch a {
		case keba.RegSetChargingCurrent.Address:
			set(keba.RegMaxChargingCurrent, uint32(v))
		case keba.RegSetFailsafeCurrent.Address:
			set(keba.RegFailsafeCurrent, uint32(v))
		case keba.RegSetFailsafeTimeout.Address:
			set(keba.RegFailsafeTimeout, uint32(v))
		case keba.RegSetPhaseSource.Address:
			set(keba.RegPhaseSwitchSource, uint32(v))
		case keba.RegTriggerPhaseSwitch.Address:
			set(keba.RegPhaseSwitchState, map[uint16]uint32{0: 1, 1: 3}[v])
		}
	})
	return bank
}

type fixture struct {
	c      *Coordinator
	broker *stubMQTT
	bank   *modbustest.Bank
	cfg    *config.Config
	// clock is added to the time the coordinator sees, in nanoseconds.
	clock *atomic.Int64
	// client is the connection to the simulated wallbox.
	client *modbus.Client
	// ended receives what Run returned; stopped says a test took it.
	ended   chan error
	stopped bool
	cancel  context.CancelFunc
}

func start(t *testing.T, extraYAML string) *fixture {
	t.Helper()
	return startWith(t, extraYAML, nil)
}

// faultyDevice is the paced wallbox with hooks before a write and a read:
// a hook that returns an error is what the caller gets, one that blocks holds
// the request. A nil hook lets everything through.
type faultyDevice struct {
	*keba.Device

	write func(d *keba.Device, reg *keba.Register, v uint16) (handled bool, err error)
	read  func(it *keba.Item) error
}

func (d *faultyDevice) WriteRegister(ctx context.Context, reg *keba.Register, v uint16) error {
	if d.write != nil {
		if handled, err := d.write(d.Device, reg, v); handled {
			return err
		}
	}
	return d.Device.WriteRegister(ctx, reg, v)
}

func (d *faultyDevice) ReadItems(ctx context.Context, items []*keba.Item, firmware uint32) keba.Reading {
	r := d.Device.ReadItems(ctx, items, firmware)
	if d.read == nil {
		return r
	}
	for _, it := range items {
		if it.Read == nil {
			continue
		}
		if err := d.read(it); err != nil {
			delete(r.Values, it.Key)
			delete(r.Raw, it.Read.Address)
			r.Failed[it.Read.Address] = err
			r.Errs = append(r.Errs, err)
		}
	}
	return r
}

func (d *faultyDevice) ReadRegister(ctx context.Context, reg *keba.Register) (uint32, error) {
	if d.read != nil {
		if err := d.read(&keba.Item{Read: reg}); err != nil {
			return 0, err
		}
	}
	return d.Device.ReadRegister(ctx, reg)
}

// startWith is start with a wallbox tweak may change before the first request.
func startWith(t *testing.T, extraYAML string, tweak func(*faultyDevice, *modbustest.Bank)) *fixture {
	t.Helper()
	f := boot(t, extraYAML, func(s *setup) {
		if tweak != nil {
			tweak(s.device, s.bank)
		}
	})
	f.waitVal(t, f.topic("now", keba.KeyChargingState), "Charging")
	return f
}

// setup is what a test may change before the coordinator runs.
type setup struct {
	device *faultyDevice
	bank   *modbustest.Bank
	broker *stubMQTT
}

// boot starts the coordinator and waits for nothing.
func boot(t *testing.T, extraYAML string, tweak func(*setup)) *fixture {
	t.Helper()
	if !strings.Contains(extraYAML, "REFRESH_NOW") {
		extraYAML += "REFRESH_NOW: 1\n"
	}
	cfg, err := config.Load(strings.NewReader(`
MODBUS_IP: 127.0.0.1
MQTT_SERVER: broker
HASS_ENABLE: true
`+graceZero(extraYAML)+extraYAML), nil)
	if err != nil {
		t.Fatal(err)
	}
	bank, cl := sim(t)
	device := &faultyDevice{Device: keba.NewDevice(cl, keba.WithIntervals(time.Millisecond, 20*time.Millisecond))}
	clock := &atomic.Int64{}
	broker := newStubMQTT()
	if tweak != nil {
		tweak(&setup{device: device, bank: bank, broker: broker})
	}
	log := slog.New(slog.DiscardHandler)
	haCfg := HARuntimeConfig(cfg, log)
	newRT := func() *publisher.Runtime { return publisher.New(hagomqtt.Split(broker, broker), haCfg) }
	rt := newRT()
	c := New(Deps{
		Cfg:          cfg,
		Catalog:      keba.NewCatalog(cfg.RFIDEnable),
		Device:       device,
		MQTT:         broker,
		Logger:       log,
		Now:          func() time.Time { return time.Now().Add(time.Duration(clock.Load())) },
		NewHARuntime: newRT,
		StatePlane: publisher.StateFor(rt, publisher.StateConfig{
			QoS:            StateQoS,
			PulseQoS:       StateQoS,
			Encoding:       discovery.StatusObjectEncoding,
			CommandFilters: []string{hass.CommandFilter(cfg.MQTTTopic)},
			Logger:         log,
		}),
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	f := &fixture{c: c, broker: broker, bank: bank, cfg: cfg, clock: clock, client: cl, ended: done, cancel: cancel}
	t.Cleanup(func() {
		cancel()
		if f.stopped {
			return
		}
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	return f
}

// graceZero switches the birth grace period off unless yaml names one.
func graceZero(yaml string) string {
	if strings.Contains(yaml, "HASS_BIRTH_GRACETIME") {
		return ""
	}
	return "HASS_BIRTH_GRACETIME: 0\n"
}

func (f *fixture) topic(group, key string) string {
	return hass.StateTopic(f.cfg.MQTTTopic, testSerial, group, key)
}

func (f *fixture) set(group, key, payload string) {
	f.broker.deliver(hass.CommandTopic(f.cfg.MQTTTopic, testSerial, group, key), payload)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *fixture) waitVal(t *testing.T, topic string, want any) {
	t.Helper()
	eventually(t, fmt.Sprintf("%s = %v", topic, want), func() bool {
		v, ok := f.broker.val(topic)
		return ok && fmt.Sprint(v) == fmt.Sprint(want)
	})
}

func (f *fixture) waitWrites(t *testing.T, want ...modbustest.Write) {
	t.Helper()
	eventually(t, fmt.Sprintf("writes %v", want), func() bool {
		return slices.Equal(f.bank.Writes(), want)
	})
}

// --- tests ---------------------------------------------------------------------

func TestBootPublishesIdentityValuesAndDiscovery(t *testing.T) {
	t.Parallel()
	f := start(t, "")
	f.waitVal(t, f.topic("static", keba.KeyFirmware), "1.2.1")
	f.waitVal(t, f.topic("static", keba.KeyModel), "KC-P40, 32 A, cable, 3-phase, legal meter, RFID, button")
	f.waitVal(t, f.topic("now", keba.KeyPower), 11040)
	f.waitVal(t, f.topic("now", keba.KeyTotalEnergy), 123.4567)
	f.waitVal(t, f.topic("now", keba.KeyChargingCurrent), 16)
	f.waitVal(t, f.topic("now", keba.KeyPhases), keba.OptionThreePhase)
	f.waitVal(t, hass.OnlineTopic("keba", testSerial), true)

	eventually(t, "discovery document", func() bool {
		_, ok := f.broker.raw("homeassistant/device/" + testSerial + "/config")
		return ok
	})
	doc, _ := f.broker.raw("homeassistant/device/" + testSerial + "/config")
	var bundle struct {
		Device     map[string]any            `json:"device"`
		Components map[string]map[string]any `json:"components"`
	}
	if err := json.Unmarshal(doc, &bundle); err != nil {
		t.Fatal(err)
	}
	if bundle.Device["model"] != "KeContact P40" || bundle.Device["sw_version"] != "1.2.1" {
		t.Errorf("device block = %v", bundle.Device)
	}
	if len(bundle.Components) != len(keba.NewCatalog(false).Items) {
		t.Errorf("%d components, want one per item", len(bundle.Components))
	}
	if _, ok := bundle.Components[keba.KeyRFID]; ok {
		t.Error("RFID entity announced without RFID_ENABLE")
	}
	// The evcc profile is off by default.
	if _, ok := f.broker.val(f.topic("evcc", "status")); ok {
		t.Error("evcc profile published without EVCC_ENABLE")
	}
}

func TestSetWritesOnceAndRefreshes(t *testing.T) {
	t.Parallel()
	f := start(t, "")
	f.set("now", keba.KeyChargingCurrent, "10")
	f.waitWrites(t, modbustest.Write{Address: 5004, Value: 10000})
	f.waitVal(t, f.topic("now", keba.KeyChargingCurrent), 10)

	// Unchanged value: no second write.
	f.set("now", keba.KeyChargingCurrent, `{"val": 10}`)
	time.Sleep(100 * time.Millisecond)
	f.waitWrites(t, modbustest.Write{Address: 5004, Value: 10000})

	// Out of range and wrong group: refused, never written.
	f.set("now", keba.KeyChargingCurrent, "5")
	f.set("config", keba.KeyChargingCurrent, "12")
	// German select label.
	f.set("config", keba.KeyPhaseSwitchSource, "Modbus TCP")
	f.waitWrites(t,
		modbustest.Write{Address: 5004, Value: 10000},
		modbustest.Write{Address: 5050, Value: 3})
	f.waitVal(t, f.topic("config", keba.KeyPhaseSwitchSource), keba.OptionSourceModbus)
}

func TestOptimisticAndActionItems(t *testing.T) {
	t.Parallel()
	f := start(t, "")
	f.set("config", keba.KeyEnergyLimit, "5.5")
	f.waitVal(t, f.topic("config", keba.KeyEnergyLimit), 5.5)
	f.set("config", keba.KeyChargingEnabled, "false")
	f.waitVal(t, f.topic("config", keba.KeyChargingEnabled), false)
	f.set("config", keba.KeyUnlockPlug, "PRESS")
	f.waitWrites(t,
		modbustest.Write{Address: 5010, Value: 550},
		modbustest.Write{Address: 5014, Value: 0},
		modbustest.Write{Address: 5012, Value: 0})
	// An action repeats, and so does a value the wallbox has no read
	// register for: nothing tells whether it still holds it.
	f.set("config", keba.KeyChargingEnabled, "false")
	f.set("config", keba.KeyUnlockPlug, "PRESS")
	f.waitWrites(t,
		modbustest.Write{Address: 5010, Value: 550},
		modbustest.Write{Address: 5014, Value: 0},
		modbustest.Write{Address: 5012, Value: 0},
		modbustest.Write{Address: 5014, Value: 0},
		modbustest.Write{Address: 5012, Value: 0})
}

func TestCommandsForAnotherSerialAreIgnored(t *testing.T) {
	t.Parallel()
	f := start(t, "")
	f.broker.deliver(hass.CommandTopic("keba", "999", "now", keba.KeyChargingCurrent), "10")
	time.Sleep(100 * time.Millisecond)
	if w := f.bank.Writes(); len(w) != 0 {
		t.Fatalf("wrote %v for another wallbox's command", w)
	}
}

func TestEVCCProfile(t *testing.T) {
	t.Parallel()
	f := start(t, "EVCC_ENABLE: true\n")
	f.waitVal(t, f.topic("evcc", "status"), "C")
	f.waitVal(t, f.topic("evcc", "enabled"), true)
	f.waitVal(t, f.topic("evcc", "power"), 11040)
	f.waitVal(t, f.topic("evcc", "energy"), 123.4567)
	f.waitVal(t, f.topic("evcc", "phases"), 3)
	f.waitVal(t, f.topic("evcc", "maxcurrent"), 16)

	// Disable, then change the current while disabled: only the disable
	// reaches the wallbox, the current is remembered.
	f.set("evcc", "enable", "false")
	f.waitWrites(t, modbustest.Write{Address: 5004, Value: 0})
	f.waitVal(t, f.topic("evcc", "enabled"), false)
	f.set("evcc", "maxcurrent", "10")
	time.Sleep(100 * time.Millisecond)
	f.waitWrites(t, modbustest.Write{Address: 5004, Value: 0})

	f.set("evcc", "enable", "true")
	f.waitWrites(t, modbustest.Write{Address: 5004, Value: 0}, modbustest.Write{Address: 5004, Value: 10000})
	f.set("evcc", "maxcurrentmillis", "12.5")
	f.waitWrites(t,
		modbustest.Write{Address: 5004, Value: 0},
		modbustest.Write{Address: 5004, Value: 10000},
		modbustest.Write{Address: 5004, Value: 12500})
	f.waitVal(t, f.topic("evcc", "maxcurrent"), 12.5)

	// A repeated command is free.
	f.set("evcc", "enable", "true")
	f.set("evcc", "maxcurrent", "12.5")
	time.Sleep(100 * time.Millisecond)
	if n := len(f.bank.Writes()); n != 3 {
		t.Fatalf("%d writes after unchanged re-sends, want 3", n)
	}

	// Phase switching sets the source to Modbus TCP first.
	f.set("evcc", "phases1p3p", "1")
	f.waitWrites(t,
		modbustest.Write{Address: 5004, Value: 0},
		modbustest.Write{Address: 5004, Value: 10000},
		modbustest.Write{Address: 5004, Value: 12500},
		modbustest.Write{Address: 5050, Value: 3},
		modbustest.Write{Address: 5052, Value: 0})
	f.waitVal(t, f.topic("evcc", "phases"), 1)

	// Garbage is refused.
	f.set("evcc", "phases1p3p", "2")
	f.set("evcc", "maxcurrent", "40")
	time.Sleep(100 * time.Millisecond)
	if n := len(f.bank.Writes()); n != 5 {
		t.Fatalf("%d writes after invalid commands, want 5", n)
	}
}

func TestFailsafeKeepalive(t *testing.T) {
	t.Parallel()
	f := start(t, "")
	// Nothing commanded yet: the keepalive writes nothing.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = f.c.keepaliveEvery(ctx, 30*time.Millisecond) }()
	time.Sleep(100 * time.Millisecond)
	if w := f.bank.Writes(); len(w) != 0 {
		t.Fatalf("keepalive wrote %v before any command", w)
	}
	f.set("now", keba.KeyChargingCurrent, "8")
	// Not waitWrites: the keepalive may already have added its rewrite by
	// the time the command's write is seen, on a slow runner.
	eventually(t, "command and keepalive rewrite", func() bool { return len(f.bank.Writes()) >= 2 })
	for _, w := range f.bank.Writes() {
		if w != (modbustest.Write{Address: 5004, Value: 8000}) {
			t.Fatalf("keepalive wrote %v", w)
		}
	}
}

// Regression: evcc's first maxcurrent can arrive before the first poll
// has read register 1100. That must not be taken for "disabled" — it
// would write 0 and stop a charging car. The limit is read first.
func TestEVCCFirstCommandBeforeFirstPoll(t *testing.T) {
	t.Parallel()
	f := start(t, "EVCC_ENABLE: true\nREFRESH_NOW: 3600\n")
	f.c.mu.Lock()
	delete(f.c.raw, keba.RegMaxChargingCurrent.Address)
	f.c.mu.Unlock()
	f.set("evcc", "maxcurrent", "10")
	f.waitWrites(t, modbustest.Write{Address: 5004, Value: 10000})
}

// TestTheBirthTopicIsTheRuntimesWhateverThePrefix: Home Assistant announces
// its (re)start on homeassistant/status whatever the discovery prefix is
// (go-hamqtt: publisher.DefaultBirthTopic), so the coordinator subscribes the topic the
// runtime itself watches (publisher.Runtime.BirthTopic), not
// `<HASS_BASE_TOPIC>/status`, which under a non-default prefix is a topic Home
// Assistant never publishes on.
func TestTheBirthTopicIsTheRuntimesWhateverThePrefix(t *testing.T) {
	t.Parallel()
	f := start(t, "HASS_BASE_TOPIC: custom\n")
	if got := f.c.hassStatus; got != publisher.DefaultBirthTopic {
		t.Errorf("hassStatus = %q, want %q", got, publisher.DefaultBirthTopic)
	}
	if got := f.c.ha().BirthTopic(); got != f.c.hassStatus {
		t.Errorf("the coordinator watches %q, the runtime %q", f.c.hassStatus, got)
	}
	f.broker.mu.Lock()
	_, subscribed := f.broker.handlers[publisher.DefaultBirthTopic]
	_, wrong := f.broker.handlers["custom/status"]
	f.broker.mu.Unlock()
	if !subscribed || wrong {
		t.Errorf("birth subscriptions: %s=%v, custom/status=%v; want only the former",
			publisher.DefaultBirthTopic, subscribed, wrong)
	}
}

// TestTransientWriteErrorsFollowGoModbusClasses pins isTransient against the
// error classes go-modbus v0.3.0 reports: a write the caller
// cancels mid-transaction matches context.Canceled and is final — no retry
// and no `write_retry` warn at shutdown, which it used to cost as a bare
// `i/o timeout`; a device that misses Config.Timeout matches
// os.ErrDeadlineExceeded only and is retried; ErrNotConnected is retried,
// because the watchdog reconnects the wallbox.
func TestTransientWriteErrorsFollowGoModbusClasses(t *testing.T) {
	t.Parallel()
	bank := modbustest.NewBank().Set(5000, 0)
	slow := modbustest.NewServer(t, bank.Handle).WithDelay(500 * time.Millisecond)
	dial := func(timeout time.Duration) *modbus.Client {
		cl := modbus.New(modbus.Config{Host: slow.Host(), Port: slow.Port(), UnitID: keba.DefaultUnitID, Timeout: timeout})
		if err := cl.Connect(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cl.Close() })
		return cl
	}

	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	cancelled := dial(5*time.Second).WriteSingleRegister(ctx, 5000, 1)
	if !errors.Is(cancelled, context.Canceled) {
		t.Fatalf("a write cancelled mid-transaction returned %v, want context.Canceled", cancelled)
	}
	if isTransient(cancelled) {
		t.Errorf("a cancelled write (%v) is retried", cancelled)
	}

	timedOut := dial(50*time.Millisecond).WriteSingleRegister(t.Context(), 5000, 1)
	if !errors.Is(timedOut, os.ErrDeadlineExceeded) || errors.Is(timedOut, context.DeadlineExceeded) {
		t.Fatalf("a device timeout returned %v, want os.ErrDeadlineExceeded alone", timedOut)
	}
	if !isTransient(timedOut) {
		t.Errorf("a device timeout (%v) is not retried", timedOut)
	}

	if !isTransient(fmt.Errorf("write: %w", modbus.ErrNotConnected)) {
		t.Error("ErrNotConnected is not retried; the watchdog's reconnect window is what the retry covers")
	}
}

// TestTheDocumentPreflightMeasuresThePublish: the document is checked
// against the broker's advertised maximum by the PUBLISH it becomes,
// measured by go-mqtt's encoder (mqtt.TCPClient.PublishSize) instead of
// payload and topic plus an estimated 64 bytes. A limit of exactly the packet
// publishes, one byte less does not, and so does payload plus topic alone; a
// wired PublishSize hook is the measure, asked at the discovery QoS.
func TestTheDocumentPreflightMeasuresThePublish(t *testing.T) {
	t.Parallel()
	bundle := &discovery.Bundle{NodeID: "keba_" + testSerial, Components: map[string]discovery.Component{}}
	topic := publisher.BundleConfigTopic(config.DefaultHASSBaseTopic, bundle.NodeID)
	payload, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	packet, err := v5Measure.PublishSize(topic, payload, mqtt.QoS(discoveryWireQoS))
	if err != nil {
		t.Fatal(err)
	}
	if packet <= len(payload)+len(topic) {
		t.Fatalf("the measured packet (%d) is not larger than payload and topic (%d)", packet, len(payload)+len(topic))
	}
	fits := func(limit int, size func(string, []byte, byte) (int, error)) bool {
		c := &Coordinator{
			deps: Deps{
				BrokerMaxPacketSize: func() (uint32, bool) { return uint32(limit), true }, //nolint:gosec // a test-sized limit
				PublishSize:         size,
			},
			log:         slog.New(slog.DiscardHandler),
			bundle:      bundle,
			bundleTopic: topic,
		}
		return c.bundleFitsBroker()
	}
	for _, tc := range []struct {
		name  string
		limit int
		want  bool
	}{
		{"exactly the packet", packet, true},
		{"one byte short of the packet", packet - 1, false},
		{"payload and topic alone", len(payload) + len(topic), false},
	} {
		if got := fits(tc.limit, nil); got != tc.want {
			t.Errorf("%s (%d against a %d-byte packet): fits = %v, want %v", tc.name, tc.limit, packet, got, tc.want)
		}
	}
	var asked byte = 0xff
	if !fits(10, func(_ string, _ []byte, qos byte) (int, error) { asked = qos; return 10, nil }) {
		t.Error("a document the hook measured at the limit was refused")
	}
	if asked != discoveryWireQoS {
		t.Errorf("measured at QoS %d, want the discovery QoS %d", asked, discoveryWireQoS)
	}
	if fits(1<<20, func(string, []byte, byte) (int, error) { return 0, errors.New("refused") }) {
		t.Error("a document the encoder refused was let through")
	}
}

// TestTheBirthSubscriptionFollowsHASSBirthTopic: with HASS_BIRTH_TOPIC set
// the coordinator subscribes Home Assistant's birth where the operator moved
// it, read off the real runtime HARuntimeConfig builds — and not the default.
func TestTheBirthSubscriptionFollowsHASSBirthTopic(t *testing.T) {
	t.Parallel()
	f := start(t, "HASS_BIRTH_TOPIC: ha/lifecycle\n")
	if got := f.c.ha().BirthTopic(); got != "ha/lifecycle" {
		t.Errorf("the runtime watches %q, want ha/lifecycle", got)
	}
	f.broker.mu.Lock()
	_, configured := f.broker.handlers["ha/lifecycle"]
	_, dflt := f.broker.handlers[publisher.DefaultBirthTopic]
	f.broker.mu.Unlock()
	if !configured || dflt {
		t.Errorf("birth subscriptions: ha/lifecycle=%v, %s=%v; want only the former",
			configured, publisher.DefaultBirthTopic, dflt)
	}
}
