// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package coordinator

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"
	"sukramj.dev/go-hamqtt/discovery"
	"sukramj.dev/go-hamqtt/publisher"
	hagomqtt "sukramj.dev/go-hamqtt/publisher/gomqtt"
	"sukramj.dev/go-modbus"
	"sukramj.dev/go-modbus/modbustest"

	"github.com/SukramJ/go-keba2mqtt/internal/config"
	"github.com/SukramJ/go-keba2mqtt/internal/diag"
	"github.com/SukramJ/go-keba2mqtt/internal/hass"
	"github.com/SukramJ/go-keba2mqtt/internal/keba"
)

// Low-entropy stand-ins for the secrets a report must never carry.
const (
	fixtureMQTTPassword = "fixture-mqtt-password"
	fixtureWebPassword  = "fixture-web-password"
)

type diagFixture struct {
	c       *Coordinator
	broker  *stubMQTT
	bank    *modbustest.Bank
	cfg     *config.Config
	store   *diagreport.Store
	startup *diagreport.Recorder
	log     *slog.Logger
	// stop ends Run and waits for it.
	stop func()
}

// startDiag runs the coordinator against the simulated P40 with the
// diagnostic reports wired as main wires them. serverUnit, when not 0, is
// the only unit id the wallbox answers; tweak changes the bank first.
func startDiag(t *testing.T, extraYAML string, serverUnit byte, tweak func(*modbustest.Bank)) *diagFixture {
	t.Helper()
	cfg, err := config.Load(strings.NewReader(`
MODBUS_IP: 127.0.0.1
MQTT_SERVER: broker
MQTT_LOGIN: fixture-user
MQTT_PASSWORD: `+fixtureMQTTPassword+`
WEB_PASSWORD: `+fixtureWebPassword+`
HASS_ENABLE: true
HASS_BIRTH_GRACETIME: 0
REFRESH_NOW: 1
`+extraYAML), nil)
	if err != nil {
		t.Fatal(err)
	}
	bank := simBank()
	if tweak != nil {
		tweak(bank)
	}
	srv := modbustest.NewServer(t, bank.Handle)
	if serverUnit != 0 {
		srv.WithUnitID(serverUnit)
	}

	redactor := diagreport.NewRedactor()
	redactor.AddSecretKey(diag.SecretKeys...)
	redactor.AddSecret(diag.Secrets(cfg)...)
	capture := diagreport.NewCapture(slog.DiscardHandler, diagreport.CaptureOptions{Redactor: redactor})
	log := slog.New(capture)
	store, err := diagreport.Open(diagreport.Options{
		Bridge: diag.Bridge(), Capture: capture, Catalog: diag.Catalog(),
		Classifiers: []diagreport.Classifier{diag.Classify}, Describe: diag.Describe,
		Environment: diag.Environment(func() *config.Config { return cfg }, func() string { return "" }),
		Logger:      log,
	})
	if err != nil {
		t.Fatal(err)
	}
	startup := store.Begin(diagreport.KindStartup, diagreport.Begin{Trigger: "start", Global: true})
	startup.Identify("config", diag.Identifiers(cfg)...)

	traffic := diag.NewTraffic(nil)
	newClient := func(unit byte) *modbus.Client {
		return modbus.New(modbus.Config{
			Host: srv.Host(), Port: srv.Port(), UnitID: unit, Timeout: 300 * time.Millisecond,
			Logger: log.With(slog.String("subject", diag.Subject)), Observer: traffic.Observe,
		})
	}
	device := keba.NewDevice(newClient(cfg.ModbusUnitID), keba.WithIntervals(time.Millisecond, 20*time.Millisecond))

	broker := newStubMQTT()
	haCfg := HARuntimeConfig(cfg, log)
	newRT := func() *publisher.Runtime { return publisher.New(hagomqtt.Split(broker, broker), haCfg) }
	rt := newRT()
	c := New(Deps{
		Cfg:          cfg,
		Catalog:      keba.NewCatalog(cfg.RFIDEnable),
		Device:       device,
		MQTT:         broker,
		Logger:       log,
		NewHARuntime: newRT,
		StatePlane: publisher.StateFor(rt, publisher.StateConfig{
			QoS: StateQoS, PulseQoS: StateQoS, Encoding: discovery.StatusObjectEncoding,
			CommandFilters: []string{hass.CommandFilter(cfg.MQTTTopic)}, Logger: log,
		}),
		Reports: store,
		Startup: startup,
		Traffic: traffic,
		ProbeUnits: func(ctx context.Context) []keba.UnitProbe {
			return device.ProbeUnits(ctx, func(u byte) keba.Transport { return newClient(u) },
				keba.RegSerialNumber, diag.ProbeCandidates(cfg.ModbusUnitID))
		},
		Identifiers: diag.Identifiers(cfg),
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		<-done
	})
	t.Cleanup(stop)
	return &diagFixture{stop: stop, c: c, broker: broker, bank: bank, cfg: cfg, store: store, startup: startup, log: log}
}

// waitReport waits for a report of kind with code and returns it.
func (f *diagFixture) waitReport(t *testing.T, kind diagreport.Kind, code diagreport.Code) *diagreport.Report {
	t.Helper()
	var got []string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got = got[:0]
		list := f.store.List(kind)
		for i := range list {
			s := &list[i]
			got = append(got, string(s.Code))
			if s.Code == code {
				r, err := f.store.Get(s.ID)
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no %s report with code %s; have %v", kind, code, got)
	return nil
}

func (f *diagFixture) set(group, key, payload string) {
	f.broker.deliver(hass.CommandTopic(f.cfg.MQTTTopic, testSerial, group, key), payload)
}

// noLeaks checks both variants for the secrets and the public one for
// the identifiers in plain text.
func noLeaks(t *testing.T, r *diagreport.Report) {
	t.Helper()
	full, err := r.JSON(diagreport.Full)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := r.JSON(diagreport.Public)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{fixtureMQTTPassword, fixtureWebPassword} {
		if strings.Contains(string(full), s) || strings.Contains(string(pub), s) || strings.Contains(r.Issue(), s) {
			t.Errorf("%s report carries the secret %q", r.Kind, s)
		}
	}
	for _, id := range []string{testSerial, "127.0.0.1", "fixture-user"} {
		if strings.Contains(string(pub), id) || strings.Contains(r.Issue(), id) {
			t.Errorf("public %s report carries the identifier %q", r.Kind, id)
		}
	}
}

func TestStartReportSucceeds(t *testing.T) {
	t.Parallel()
	f := startDiag(t, "", 0, nil)
	r := f.waitReport(t, diagreport.KindStartup, diagreport.CodeOK)
	steps := make([]string, 0, len(r.Steps))
	for _, s := range r.Steps {
		steps = append(steps, s.Name)
	}
	if !strings.Contains(strings.Join(steps, ","), diag.StepConnect+","+diag.StepStatic) {
		t.Errorf("steps = %v", steps)
	}
	noLeaks(t, r)
}

// A wallbox that answers under another unit id is named
// by the start report, with the unit the probe found.
func TestStartReportProbesTheUnitID(t *testing.T) {
	t.Parallel()
	f := startDiag(t, "MODBUS_UNIT_ID: 7\n", keba.DefaultUnitID, nil)
	r := f.waitReport(t, diagreport.KindStartup, diag.CodeModbusUnitMismatch)
	var probe *diagreport.Finding
	for i := range r.Findings {
		if r.Findings[i].Check == diag.CheckUnitProbe {
			probe = &r.Findings[i]
		}
	}
	if probe == nil || probe.Result != diagreport.FindingWarn || !strings.Contains(probe.Detail, "unit 255 answers") {
		t.Fatalf("probe finding = %+v", probe)
	}
	// The probe hands the connection back: with the right id the bridge
	// would run; here it keeps retrying under unit 7 — and reads nothing.
	if f.c.ident.Load() != nil {
		t.Error("identity read under a unit id the wallbox does not answer")
	}
	noLeaks(t, r)
}

func TestCommandReportReadsBack(t *testing.T) {
	t.Parallel()
	f := startDiag(t, "", 0, func(b *modbustest.Bank) { b.ReadOnly(keba.RegSetFailsafeTimeout.Address) })
	f.waitReport(t, diagreport.KindStartup, diagreport.CodeOK)
	f.set("config", keba.KeyFailsafeTimeout, "60")
	r := f.waitReport(t, diagreport.KindCommand, diag.CodeModbusIllegalAddress)
	if len(r.Sections) == 0 || r.Sections[0].Title != "Target after the command" {
		t.Fatalf("sections = %+v", r.Sections)
	}
	var sawWrite bool
	for _, m := range r.Messages {
		if m.Method == "write_single" && strings.Contains(m.Status, "0x02") {
			sawWrite = true
		}
	}
	if !sawWrite {
		t.Errorf("messages lack the refused write: %+v", r.Messages)
	}
	noLeaks(t, r)
}

func TestRefusedCommandReport(t *testing.T) {
	t.Parallel()
	f := startDiag(t, "", 0, nil)
	f.waitReport(t, diagreport.KindStartup, diagreport.CodeOK)
	f.set("now", keba.KeyChargingCurrent, "99")
	r := f.waitReport(t, diagreport.KindCommand, diag.CodeCommandValueInvalid)
	if r.Steps[0].Error == nil || r.Steps[0].Error.Class != "Refusal" {
		t.Errorf("step error = %+v", r.Steps[0].Error)
	}
	f.set("now", "no_such_item", "1")
	f.waitReport(t, diagreport.KindCommand, diagreport.CodeCommandUnroutable)
	noLeaks(t, r)
}

// An enum code the catalog does not map cuts a device profile: the work
// list for the maintainer (value-unmapped).
func TestUnmappedValueCutsDeviceProfile(t *testing.T) {
	t.Parallel()
	f := startDiag(t, "", 0, func(b *modbustest.Bank) { b.SetUint32(keba.RegCableState.Address, 9) })
	r := f.waitReport(t, diagreport.KindDevice, diag.CodeValueUnmapped)
	if r.Device == nil || !r.Device.Known || r.Device.Coverage[diagreport.CoverageUnknown] != 1 {
		t.Fatalf("device = %+v", r.Device)
	}
	var skippedRFID bool
	for _, c := range r.Device.Capabilities {
		if c.Key == "1500" && c.Coverage == diagreport.CoverageSkipped {
			skippedRFID = true
		}
	}
	if !skippedRFID {
		t.Error("the RFID register is not skipped while RFID_ENABLE is off")
	}
	noLeaks(t, r)
}

func TestOnboardingProfileAndRecording(t *testing.T) {
	t.Parallel()
	f := startDiag(t, "", 0, nil)
	f.waitReport(t, diagreport.KindStartup, diagreport.CodeOK)
	ob := f.c.Onboarding()
	if _, _, err := ob.DeviceProfile(context.Background(), "other"); err == nil {
		t.Error("profile of an unknown device")
	}
	model, p, err := ob.DeviceProfile(context.Background(), testSerial)
	if err != nil || !p.Known || !strings.Contains(model, "KC-P40") {
		t.Fatalf("profile: %q %+v %v", model, p.Known, err)
	}
	// After the first polls, which the recording would count as changes.
	eventually(t, "the first polls", func() bool {
		_, now := f.broker.val(hass.StateTopic(f.cfg.MQTTTopic, testSerial, string(keba.GroupNow), keba.KeyPower))
		_, config := f.broker.val(hass.StateTopic(f.cfg.MQTTTopic, testSerial, "config", "phase_switch_source"))
		return now && config
	})
	id, err := f.store.StartRecording(context.Background(), diagreport.Begin{Subject: testSerial}, time.Minute,
		func(ctx context.Context, rec *diagreport.Recorder) ([]diagreport.Attr, time.Duration, func(), error) {
			return ob.Watch(ctx, testSerial, rec)
		})
	if err != nil {
		t.Fatal(err)
	}
	f.bank.SetUint32(keba.RegActivePower.Address, 7_000_000)
	eventually(t, "power change recorded", func() bool {
		rec := f.store.Recordings()
		return len(rec) == 1 && rec[0].Changes > 0
	})
	r, err := f.store.StopRecording(id, "user")
	if err != nil {
		t.Fatal(err)
	}
	var power bool
	for _, c := range r.Recording.Changes {
		if c.Key == keba.KeyPower && c.To == "7000" {
			power = true
		}
	}
	if !power {
		t.Errorf("changes = %+v", r.Recording.Changes)
	}
	if f.c.diag.recordings.Load() != 0 {
		t.Error("recording still counted after stop")
	}
	noLeaks(t, r)
}

// refusalReports lists the command reports once the last of them is in: the
// commands are handled one at a time, so a later one of another kind marks
// the end.
func (f *diagFixture) refusalReports(t *testing.T) []diagreport.Summary {
	t.Helper()
	f.set("config", keba.KeyFailsafeTimeout, "60")
	eventually(t, "the last command", func() bool {
		return slices.Contains(f.bank.Writes(), modbustest.Write{Address: 5018, Value: 60})
	})
	return f.store.List(diagreport.KindCommand)
}

// A refused payload is not kept: the text of any length counts as the same
// refusal of its topic, reported once, and the report holds a cut of it.
func TestRefusalsOfOneTopicAreReportedOnce(t *testing.T) {
	t.Parallel()
	f := startDiag(t, "", 0, nil)
	f.waitReport(t, diagreport.KindStartup, diagreport.CodeOK)
	for i := range 40 {
		f.set("now", keba.KeyChargingCurrent, strings.Repeat("x", 100_000+i))
		f.set("now", keba.KeyChargingCurrent, strconv.Itoa(100+i))
	}
	reports := f.refusalReports(t)
	if len(reports) != 1 {
		t.Fatalf("%d reports, want 1", len(reports))
	}
	r, err := f.store.Get(reports[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range r.Steps[0].Attrs {
		if len(a.Value) > 2*maxSetText {
			t.Errorf("%s has %d bytes", a.Key, len(a.Value))
		}
	}
	if n := len(r.Steps[0].Error.Message); n > 512 {
		t.Errorf("the error has %d bytes", n)
	}
	f.c.diag.mu.Lock()
	defer f.c.diag.mu.Unlock()
	kept := 0
	for k := range f.c.diag.refusedAt {
		kept += len(k)
	}
	if kept > 256 {
		t.Errorf("%d bytes kept for the refusals", kept)
	}
}

// Topics nobody knows count as one, and all refusals together leave room for
// the reports of commands the wallbox did not take.
func TestRefusalReportsLeaveRoom(t *testing.T) {
	t.Parallel()
	f := startDiag(t, "", 0, nil)
	f.waitReport(t, diagreport.KindStartup, diagreport.CodeOK)
	for i := range 30 {
		f.set("now", "no_such_item_"+strconv.Itoa(i)+strings.Repeat("y", 2000), "1")
		f.set("evcc", "no_such_command_"+strconv.Itoa(i), "1")
	}
	if n := len(f.refusalReports(t)); n != 1 {
		t.Errorf("%d reports for unknown topics, want 1", n)
	}
	for _, it := range f.c.deps.Catalog.Items {
		f.set(string(it.Group), it.Key, "{}")
		f.set(string(it.Group), it.Key, "nonsense")
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(f.store.List(diagreport.KindCommand)); n > diagreport.DefaultKeep/2 {
		t.Errorf("%d reports of refusals, want at most %d", n, diagreport.DefaultKeep/2)
	}
}

// A command in a long JSON object is a command like any other.
func TestALongObjectWithAShortValueIsTaken(t *testing.T) {
	t.Parallel()
	f := startDiag(t, "", 0, nil)
	f.waitReport(t, diagreport.KindStartup, diagreport.CodeOK)
	f.set("now", keba.KeyChargingCurrent, `{"val": 10, "src": "`+strings.Repeat("z", 500)+`"}`)
	eventually(t, "the write", func() bool {
		return slices.Contains(f.bank.Writes(), modbustest.Write{Address: 5004, Value: 10000})
	})
}

// The RFID card is in no public report as readable text, in neither of its
// two spellings, and the profile names only the one the bridge publishes.
func TestPublicReportsHideTheRFIDCard(t *testing.T) {
	t.Parallel()
	const uid, hex, decimal = 3570234960, "D4CD7650", "3570234960" // the guide's example, §3.6.1
	f := startDiag(t, "RFID_ENABLE: true\n", 0, func(b *modbustest.Bank) {
		b.SetUint32(keba.RegRFID.Address, uid)
		b.SetUint32(keba.RegCableState.Address, 9) // unmapped: cuts a profile by itself
	})
	eventually(t, "the card", func() bool {
		v, ok := f.broker.val(hass.StateTopic(f.cfg.MQTTTopic, testSerial, "now", keba.KeyRFID))
		return ok && v == hex
	})
	check := func(r *diagreport.Report) {
		t.Helper()
		pub, err := r.JSON(diagreport.Public)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{hex, decimal} {
			if strings.Contains(string(pub), s) || strings.Contains(r.Issue(), s) {
				t.Errorf("public %s report shows the card as %s", r.Kind, s)
			}
		}
		for _, c := range r.Device.Capabilities {
			if c.Key == "1500" && c.Value != hex {
				t.Errorf("the full profile shows %q, want %q", c.Value, hex)
			}
		}
	}
	check(f.waitReport(t, diagreport.KindDevice, diag.CodeValueUnmapped))

	// A card first seen after the report was opened is named too.
	rec := f.store.Begin(diagreport.KindDevice, diagreport.Begin{Subject: diag.Subject})
	rec.SetDevice(f.c.profile(rec))
	rec.Finish(nil)
	list := f.store.List(diagreport.KindDevice)
	r, err := f.store.Get(list[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	check(r)
}
