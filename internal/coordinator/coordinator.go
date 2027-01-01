// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

// Package coordinator orchestrates the KEBA P40 → MQTT data flow.
//
// One coordinator owns the paced wallbox, the MQTT state plane, the
// command router and (optionally) the Home Assistant discovery plane.
// Run reads the wallbox's identity, publishes the discovery document,
// then runs the poll scheduler, the write worker, the Modbus watchdog
// and — when enabled — the discovery republisher and the failsafe
// keepalive until its context is cancelled.
//
// All I/O lives in the wired-in collaborators; the coordinator sequences
// calls and turns register values into MQTT status objects.
package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"sukramj.dev/go-hamqtt/discovery"
	"sukramj.dev/go-hamqtt/publisher"
	hagomqtt "sukramj.dev/go-hamqtt/publisher/gomqtt"
	"sukramj.dev/go-mqtt"

	"github.com/SukramJ/go-bridgeui/diagreport"

	"github.com/SukramJ/go-keba2mqtt/internal/config"
	"github.com/SukramJ/go-keba2mqtt/internal/diag"
	"github.com/SukramJ/go-keba2mqtt/internal/evcc"
	"github.com/SukramJ/go-keba2mqtt/internal/hass"
	"github.com/SukramJ/go-keba2mqtt/internal/keba"
	"github.com/SukramJ/go-keba2mqtt/internal/state"
	"github.com/SukramJ/go-keba2mqtt/internal/version"
)

// Device is the subset of [*keba.Device] the coordinator drives.
type Device interface {
	Connect(ctx context.Context) error
	Close() error
	IsConnected() bool
	ReadRegister(ctx context.Context, reg *keba.Register) (uint32, error)
	WriteRegister(ctx context.Context, reg *keba.Register, value uint16) error
	ReadItems(ctx context.Context, items []*keba.Item, firmware uint32) keba.Reading
}

// MQTTPublisher is the publish half of *mqtt.TCPClient.
type MQTTPublisher interface {
	Publish(ctx context.Context, topic string, payload []byte, qos mqtt.QoS, retain bool, opts ...mqtt.PublishOption) error
}

// MQTTSubscriber is the subscribe half of *mqtt.TCPClient.
type MQTTSubscriber interface {
	Subscribe(ctx context.Context, filter string, qos mqtt.QoS, handler mqtt.MessageHandler, opts ...mqtt.SubscribeOption) (mqtt.SubscribeResult, error)
	Unsubscribe(ctx context.Context, filter string) error
}

// Deps bundles the wired-in collaborators.
type Deps struct {
	Cfg     *config.Config
	Catalog *keba.Catalog
	Device  Device
	MQTT    interface {
		MQTTPublisher
		MQTTSubscriber
	}
	Logger *slog.Logger // nil → slog.Default()
	// Now is the clock; nil → time.Now.
	Now func() time.Time
	// Store, when non-nil, caches every published value for the web UI.
	Store *state.Store

	// NewHARuntime builds the Home Assistant plane for one broker
	// connection. Required. A factory, because the runtime remembers what
	// it published per CONNECTION and must not outlive one; and built at
	// the composition root, because its Will() is part of CONNECT.
	NewHARuntime func() *publisher.Runtime
	// StatePlane writes every retained status object. Required.
	StatePlane *publisher.StatePublisher
	// Instance publishes `<name>/info` and serves the maintenance
	// commands. Optional.
	Instance *publisher.Instance
	// BrokerUp is closed once the first connection to the broker stands; the
	// subscriptions wait for it, nothing else does. nil means it stands.
	BrokerUp <-chan struct{}
	// BrokerConnected reports the broker connection for the web UI; nil
	// shows it as up.
	BrokerConnected func() bool
	// BrokerMaxPacketSize reports the broker's advertised Maximum Packet
	// Size, so the discovery document's size is checked before it is
	// published. Optional.
	BrokerMaxPacketSize func() (uint32, bool)
	// PublishSize is the size in bytes of the PUBLISH the client would put
	// on the wire for a topic, payload and wire QoS:
	// mqtt.TCPClient.PublishSize, the client's own encoder on its own
	// protocol version. Optional; nil measures an MQTT 5.0 encoding, which
	// is never smaller than the 3.1.1 one.
	PublishSize func(topic string, payload []byte, qos byte) (int, error)

	// Reports receives the diagnostic reports of the polls, the
	// reconnects and the commands; nil records none.
	Reports *diagreport.Store
	// Startup is the start report main opened; the coordinator adds the
	// wallbox's connection and identity read and finishes it. Optional.
	Startup *diagreport.Recorder
	// Traffic holds the Modbus client's recent events (its Observer), the
	// messages of the reports. Optional.
	Traffic *diag.Traffic
	// ProbeUnits runs the unit-id probe (keba.Device.ProbeUnits). Optional.
	ProbeUnits func(ctx context.Context) []keba.UnitProbe
	// Identifiers are the configuration's identifying values (address,
	// broker, accounts) every report names for its public variant.
	Identifiers []string
	// Firmware, when set, learns the wallbox's firmware once read (the
	// reports' environment). Optional.
	Firmware func(string)
}

// StateQoS is the delivery guarantee of every state publish (mqtt-smarthome
// §4: QoS 0). Stated, because publisher.QoS's zero value means "unset",
// which resolves to QoS 1.
const StateQoS = publisher.QoSAtMostOnce

// CommandQoS is the command subscription's QoS: a command dropped in
// transit is a button press that did nothing, with nothing to explain it.
const CommandQoS = publisher.QoSAtLeastOnce

// DiscoveryQoS is the QoS of the retained discovery document and of the
// bridge availability marker.
const DiscoveryQoS = publisher.QoSAtMostOnce

// HARuntimeConfig is the publisher.Config the Home Assistant plane runs
// on, in one place for the composition root and the tests.
func HARuntimeConfig(cfg *config.Config, logger *slog.Logger) publisher.Config {
	return publisher.Config{
		Prefix: cfg.HASSBaseTopic,
		// HASS_BIRTH_TOPIC; empty means go-hamqtt's homeassistant/status.
		// The coordinator subscribes Runtime.BirthTopic(), the resolved value.
		BirthTopic: cfg.HASSBirthTopic,
		// mqtt-smarthome 2.0: the Last Will writes 0 on `<name>/connected`.
		Layout: hass.NewLayout(cfg.MQTTTopic),
		QoS:    DiscoveryQoS,
		// A new bridge has no per-entity configs to supersede. Retract
		// only what the broker actually holds, so a fresh install sends
		// no retraction at all.
		SupersedeObserved: true,
		// A bad component costs that one entity, not the whole document.
		Contain: &discovery.ContainOptions{},
		Logger:  logger,
	}
}

// Coordinator is the wallbox → MQTT data-flow root.
type Coordinator struct {
	deps      Deps
	startedAt time.Time
	log       *slog.Logger

	// ident is the wallbox identity, set once by the first static read
	// and read from every goroutine.
	ident atomic.Pointer[identity]

	// mu guards the value caches and the command state below.
	mu sync.Mutex
	// values is the last decoded value per item key; raw the last raw
	// value per read register address.
	values map[string]any
	raw    map[uint16]uint32
	// written is the last raw value the wallbox acknowledged per item key.
	written map[string]uint16
	// unsettled marks the items whose next command is written whatever the
	// wallbox reported last: a write without an answer, a stop on its way, or
	// a current whose keepalive ended (the failsafe may have changed it).
	//
	// The value numbers the mark, so that the answer to an earlier write does
	// not clear one set meanwhile; see unsettle.
	unsettled   map[string]uint64
	unsettleSeq uint64
	// evccEnabled / evccCurrent are evcc's charger state: whether
	// charging is enabled, and the current (A) it should run at when it
	// is. Each is nil until evcc first says; see evccTarget. A current set
	// directly moves evccEnabled too; see accept.
	evccEnabled *bool
	evccCurrent *float64
	// currentCmd is the raw value the last command wanted in register 5004,
	// for the failsafe keepalive. Nil until something commands a current,
	// so also after a restart: it is kept in memory only.
	currentCmd *uint16
	// lastCommand is when the last command was accepted, whatever it was
	// for: the sign of life FAILSAFE_KEEPALIVE_MAX_AGE counts from.
	lastCommand time.Time
	// unmappedSeen logs an unmapped enum code once, not every poll.
	unmappedSeen map[string]struct{}

	// stopOwed is set while the last commanded current is a stop that could
	// not be written; see makeUpStop.
	stopOwed bool
	// early is a stop that arrived before the identity was known.
	early *earlyStop

	writes        *writeQueue
	writeWorkerUp atomic.Bool

	haRuntime  atomic.Pointer[publisher.Runtime]
	commands   *publisher.CommandRouter
	hassStatus string
	// bundle and bundleTopic belong to the discovery loop.
	bundle      *discovery.Bundle
	bundleTopic string
	// discoveryGen counts the broker connections and the documents built;
	// discoverySent is the generation the document last went out for.
	discoveryGen  atomic.Uint64
	discoverySent atomic.Uint64
	// birthSeen asks the discovery loop to send the document again.
	birthSeen atomic.Bool
	discWake  chan struct{}

	// answering is set while the wallbox answers: since a register was
	// read on this connection, until a whole poll of the `now` group
	// brings nothing. An open socket alone says little: a wallbox that hangs
	// or boots accepts connections too.
	answering atomic.Bool
	// confirmed is set once the wallbox on this connection has named the
	// serial number the topics are keyed on. Nothing is written before.
	confirmed atomic.Bool
	// linkMu is held for reading from the look at confirmed until the write is
	// answered. No new connection is made meanwhile: a write that waits for its
	// turn would otherwise go to whatever wallbox answers there.
	linkMu sync.RWMutex
	// linkGen counts the connections, so that what was read on an earlier
	// one is not taken for the wallbox's state on this one.
	linkGen atomic.Uint64
	// repoll makes every group due at once.
	repoll chan struct{}
	// reporting counts the reports being finished in the background.
	reporting sync.WaitGroup

	// diag is the coordinator's part of the diagnostic reports (diag.go).
	diag diagState
}

// identity is what the first static read learned.
type identity struct {
	serial      string
	firmware    string
	firmwareRaw uint32
	productCode uint32
	model       string
	hwRevision  string
}

// New constructs a Coordinator. It does not touch the network.
func New(d Deps) *Coordinator {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.NewHARuntime == nil {
		panic("coordinator: Deps.NewHARuntime is required")
	}
	if d.StatePlane == nil {
		panic("coordinator: Deps.StatePlane is required")
	}
	rt := d.NewHARuntime()
	if rt == nil {
		panic("coordinator: Deps.NewHARuntime returned nil")
	}
	c := &Coordinator{
		deps:      d,
		startedAt: d.Now(),
		// Everything the coordinator logs is about the one wallbox; the
		// subject lets the diagnostic reports find these records.
		log:        d.Logger.With(slog.String("subject", diag.Subject)),
		values:     map[string]any{},
		raw:        map[uint16]uint32{},
		written:    map[string]uint16{},
		unsettled:  map[string]uint64{},
		writes:     newWriteQueue(32),
		discWake:   make(chan struct{}, 1),
		repoll:     make(chan struct{}, 1),
		hassStatus: rt.BirthTopic(),
	}
	c.discoveryGen.Store(1)
	c.initDiag(&d)
	c.haRuntime.Store(rt)
	// The router subscribes and dispatches, never publishes, so it goes
	// straight to the client rather than through a publish breaker.
	c.commands = publisher.NewCommandRouter(hagomqtt.Split(d.MQTT, d.MQTT), publisher.CommandConfig{
		QoS: CommandQoS,
		// Every write goes through one paced device anyway.
		Workers: 1,
		// A retained command is the broker replaying a past one on
		// (re)subscribe, not a live request.
		DeliverRetained: false,
		// The handlers only queue, so there is nothing to wait for long.
		StopDrain: time.Second,
		Logger:    d.Logger,
	})
	return c
}

// Run executes the daemon loop until ctx is cancelled:
//
//  1. subscribe the Home Assistant birth topic and the command plane, beside
//     everything else, so that neither waits for the other;
//  2. connect the wallbox (retried with backoff — at boot an unreachable
//     wallbox and one still booting look the same);
//  3. read the static group for the serial every topic is keyed on;
//  4. run the poll scheduler, the write worker, the watchdog, the failsafe
//     keepalive and the discovery loop, which first waits
//     HASS_BIRTH_GRACETIME so that a Home Assistant starting alongside sees
//     the document.
//
// It returns [ErrWallboxReplaced] when another wallbox answers.
func (c *Coordinator) Run(ctx context.Context) error {
	cfg := c.deps.Cfg
	c.log.Info("coordinator.starting",
		slog.String("modbus", cfg.ModbusIP),
		slog.String("mqtt", cfg.MQTTServer),
		slog.Bool("hass", cfg.HASSEnable),
		slog.Bool("evcc", cfg.EVCCEnable))

	if err := c.routeCommands(); err != nil {
		return err
	}
	defer func() { _ = c.deps.Device.Close() }()
	g, runCtx := errgroup.WithContext(ctx)
	c.diag.runCtx.Store(&runCtx)
	if cfg.HASSEnable {
		g.Go(func() error {
			c.waitForBroker(runCtx)
			_ = c.retryWithBackoff(runCtx, "coordinator.subscribe_retry", func(ctx context.Context) error {
				_, err := c.deps.MQTT.Subscribe(ctx, c.hassStatus, mqtt.QoS1, c.onBirth)
				return err
			}, slog.String("filter", c.hassStatus))
			return nil
		})
	}
	g.Go(func() error {
		c.waitForBroker(runCtx)
		_ = c.retryWithBackoff(runCtx, "coordinator.subscribe_retry", c.commands.Start,
			slog.String("filter", hass.CommandFilter(cfg.MQTTTopic)))
		return nil
	})
	g.Go(func() error { return c.serve(runCtx, g) })
	err := g.Wait()

	// Stop the command plane before `connected` goes to 0: a command
	// accepted after this daemon announced itself gone would be executed
	// by nobody.
	stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer stopCancel()
	if serr := c.commands.Stop(stopCtx); serr != nil {
		c.log.Warn("coordinator.command_stop_failed", slog.String("err", serr.Error()))
	}
	c.waitReports(stopCtx)

	if err != nil && ctx.Err() == nil {
		return err
	}
	c.log.Info("coordinator.stopped")
	return nil
}

// waitForBroker waits for the first connection, so that the subscriptions
// follow it at once instead of after a grown pause.
func (c *Coordinator) waitForBroker(ctx context.Context) {
	if c.deps.BrokerUp == nil {
		return
	}
	select {
	case <-ctx.Done():
	case <-c.deps.BrokerUp:
	}
}

// serve brings the wallbox up and then starts the loops in g.
func (c *Coordinator) serve(ctx context.Context, g *errgroup.Group) error {
	cfg := c.deps.Cfg
	// The first connect and identity read are the start report's last
	// steps; it ends with the first failure of either, or once the
	// identity is known.
	connect := func(ctx context.Context) error {
		err := c.startupStep(diag.StepConnect, func() error { return c.deps.Device.Connect(ctx) })
		if err != nil && ctx.Err() == nil {
			c.finishStartup(err)
		}
		return err
	}
	if err := c.retryWithBackoff(ctx, "coordinator.modbus_connect_retry", connect); err != nil {
		c.finishStartup(err)
		return err
	}
	if err := c.waitForStatic(ctx); err != nil {
		c.finishStartup(err)
		return err
	}
	c.finishStartup(nil)
	if id := c.ident.Load(); id != nil {
		if prod := keba.DecodeProduct(id.productCode); !prod.Valid || prod.Family != 4 {
			// A product the bridge does not know: its profile is the
			// device-support report (device-unsupported).
			c.unmappedReport("unknown-model")
		}
	}
	if err := c.checkCommandDisjoint(); err != nil {
		return err
	}
	c.confirmed.Store(true)
	c.answering.Store(true)
	c.updateUpstream(ctx)
	c.clearSwitchedOff(ctx)

	g.Go(func() error { return c.pollLoop(ctx) })
	g.Go(func() error { return c.writeWorker(ctx) })
	g.Go(func() error { return c.modbusWatchdog(ctx) })
	if cfg.HASSEnable {
		g.Go(func() error { return c.discoveryLoop(ctx) })
	}
	if cfg.FailsafeKeepalive > 0 {
		g.Go(func() error { return c.keepalive(ctx) })
	}
	c.replayEarlyStop(ctx)
	return nil
}

// clearSwitchedOff clears the retained topics of options that are off: the
// number of the RFID card last used is personal data, and evcc would go on
// reading the profile's last status as live.
func (c *Coordinator) clearSwitchedOff(ctx context.Context) {
	cfg, serial := c.deps.Cfg, c.ident.Load().serial
	var topics []string
	if !cfg.RFIDEnable {
		topics = append(topics, hass.StateTopic(cfg.MQTTTopic, serial, string(keba.GroupNow), keba.KeyRFID))
	}
	if !cfg.EVCCEnable {
		for _, k := range evcc.StatusKeys() {
			topics = append(topics, hass.StateTopic(cfg.MQTTTopic, serial, evcc.Group, k))
		}
	}
	// What does not get through is made up by the next Republish.
	if err := c.deps.StatePlane.Evict(ctx, topics...); err != nil {
		c.log.Warn("coordinator.evict_failed", slog.String("err", err.Error()))
	}
}

// waitReports waits for the reports being finished, until ctx ends.
func (c *Coordinator) waitReports(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		c.reporting.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// routeCommands routes `<name>/set/+/+/+` (device items and the evcc
// profile) plus the maintenance commands through the library's command
// router.
func (c *Coordinator) routeCommands() error {
	filter := hass.CommandFilter(c.deps.Cfg.MQTTTopic)
	if err := c.commands.HandleSet(filter, c.onSet); err != nil {
		return fmt.Errorf("coordinator: route %s: %w", filter, err)
	}
	if c.deps.Instance != nil {
		if err := c.deps.Instance.Register(c.commands); err != nil {
			return fmt.Errorf("coordinator: route maintenance: %w", err)
		}
	}
	return nil
}

// checkCommandDisjoint refuses a boot in which anything this daemon
// publishes would land inside its own command subscription and be
// echoed back as a command.
func (c *Coordinator) checkCommandDisjoint() error {
	root := c.deps.Cfg.MQTTTopic
	id := c.ident.Load()
	layout := hass.NewLayout(root)
	topics := make([]string, 0, 4+len(c.deps.Catalog.Items)+len(evcc.StatusKeys()))
	topics = append(topics, hass.ConnectedTopic(root), hass.OnlineTopic(root, id.serial), layout.Info(), layout.Maintenance("stats"))
	for _, it := range c.deps.Catalog.Items {
		topics = append(topics, hass.StateTopic(root, id.serial, string(it.Group), it.Key))
	}
	for _, k := range evcc.StatusKeys() {
		topics = append(topics, hass.StateTopic(root, id.serial, evcc.Group, k))
	}
	if err := c.commands.CheckDisjoint(topics...); err != nil {
		return fmt.Errorf("coordinator: command routes overlap what this daemon publishes: %w", err)
	}
	return nil
}

// startupBackoff / startupMaxBackoff bound retryWithBackoff. Vars so
// tests can shorten them.
var (
	startupBackoff    = time.Second
	startupMaxBackoff = 30 * time.Second
)

// retryWithBackoff runs fn until it succeeds or ctx is cancelled,
// backing off 1 s → 30 s and logging each failure under event.
func (c *Coordinator) retryWithBackoff(ctx context.Context, event string, fn func(context.Context) error, attrs ...slog.Attr) error {
	backoff := startupBackoff
	for {
		err := fn(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.log.LogAttrs(ctx, slog.LevelWarn, event, slices.Concat(attrs, []slog.Attr{
			slog.String("err", err.Error()),
			slog.Duration("retry_in", backoff),
		})...)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, startupMaxBackoff)
	}
}

// staticRetry is the wait between failed static reads. A var so tests
// can shorten it.
var staticRetry = 10 * time.Second

// identityTries is how many static reads may miss the firmware or the
// product code before the bridge goes on without them. The firmware decides
// the energy scale, so one lost answer must not settle it; a wallbox that
// never answers for the register is served all the same.
const identityTries = 3

// waitForStatic blocks until the static group yields a serial number. A
// connection lost meanwhile is made again: the watchdog runs only later.
func (c *Coordinator) waitForStatic(ctx context.Context) error {
	for try := 1; ; try++ {
		err := c.startupStep(diag.StepStatic, func() error { return c.initFromStatic(ctx, try >= identityTries) })
		if err == nil {
			return nil
		}
		if ctx.Err() == nil && !c.diag.startupDone.Load() {
			c.startupProbe(ctx, err)
			c.finishStartup(err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.log.Warn("coordinator.static_init_retry", slog.String("err", err.Error()))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(staticRetry):
		}
		if !c.deps.Device.IsConnected() {
			if err := c.deps.Device.Connect(ctx); err != nil && ctx.Err() == nil {
				c.log.Warn("coordinator.modbus_reconnect_failed", slog.String("err", err.Error()))
			}
		}
	}
}

// initFromStatic does one static read and records the identity. Unless
// partial is set, one without firmware or product code is an error.
func (c *Coordinator) initFromStatic(ctx context.Context, partial bool) error {
	r := c.deps.Device.ReadItems(ctx, c.deps.Catalog.ByGroup(keba.GroupStatic), 0)
	serialRaw, ok := r.Raw[keba.RegSerialNumber.Address]
	if !ok || serialRaw == 0 {
		if err := r.Err(); err != nil {
			return err
		}
		return errors.New("coordinator: static read returned no serial number")
	}
	id := (&identity{serial: fmt.Sprint(serialRaw)}).updated(r)
	if id.firmwareRaw == 0 || id.productCode == 0 {
		if !partial {
			return errors.Join(errors.New("coordinator: static read returned no firmware or product code"), r.Err())
		}
		c.log.Warn("coordinator.identity_incomplete", slog.Uint64("firmware", uint64(id.firmwareRaw)),
			slog.Uint64("product_code", uint64(id.productCode)))
	}
	c.setIdentity(id)
	c.apply(ctx, keba.GroupStatic, r)
	return nil
}

// updated is the identity with what a static reading says about it; a
// register the reading lacks keeps its value. The serial is not touched.
func (id *identity) updated(r keba.Reading) *identity {
	n := *id
	if v := r.Raw[keba.RegFirmware.Address]; v != 0 {
		n.firmwareRaw = v
		n.firmware, _ = r.Values[keba.KeyFirmware].(string)
	}
	if v := r.Raw[keba.RegProduct.Address]; v != 0 {
		n.productCode = v
		n.model, _ = r.Values[keba.KeyModel].(string)
	}
	if hw, ok := r.Raw[keba.RegHWRevision.Address]; ok {
		n.hwRevision = fmt.Sprint(hw)
	}
	return &n
}

// setIdentity records what the wallbox said it is.
func (c *Coordinator) setIdentity(id *identity) {
	c.ident.Store(id)
	if c.deps.Firmware != nil {
		c.deps.Firmware(id.firmware)
	}
	if c.deps.Store != nil {
		c.deps.Store.SetStatic(id.serial, id.firmware, id.model, c.deps.Now())
	}
	c.log.Info("coordinator.static_initialised",
		slog.String("serial", id.serial),
		slog.String("firmware", id.firmware),
		slog.String("model", id.model))
	if id.firmwareRaw != 0 && id.firmwareRaw < keba.FirmwareEnergyFixed {
		c.log.Info("coordinator.energy_scale_wh",
			slog.String("firmware", id.firmware),
			slog.String("note", "firmware below 1.2.1 reports energy in Wh; corrected"))
	}
}

// ErrWallboxReplaced ends Run: another wallbox answers at the address. Every
// topic and the Home Assistant device are keyed on the serial number, so the
// bridge starts anew (the service manager does that) instead of publishing
// and commanding one wallbox under the name of another.
var ErrWallboxReplaced = errors.New("coordinator: another wallbox answers at MODBUS_IP")

func (c *Coordinator) checkSerial(raw uint32) error {
	if id := c.ident.Load(); fmt.Sprint(raw) != id.serial {
		return fmt.Errorf("%w: serial number %d, was %s", ErrWallboxReplaced, raw, id.serial)
	}
	return nil
}

// confirmWallbox reads the serial number once per connection: a cable or an
// address may lead to another wallbox now.
func (c *Coordinator) confirmWallbox(ctx context.Context) error {
	if c.confirmed.Load() {
		return nil
	}
	gen := c.linkGen.Load()
	raw, err := c.deps.Device.ReadRegister(ctx, keba.RegSerialNumber)
	if err != nil {
		return err
	}
	if err := c.checkSerial(raw); err != nil {
		return err
	}
	c.confirmed.Store(c.linkGen.Load() == gen)
	return nil
}

// followIdentity compares a static reading with the identity: a firmware
// update changes the energy scale and the discovery document.
func (c *Coordinator) followIdentity(r keba.Reading) error {
	if raw, ok := r.Raw[keba.RegSerialNumber.Address]; ok && raw != 0 {
		if err := c.checkSerial(raw); err != nil {
			return err
		}
	}
	old := c.ident.Load()
	if id := old.updated(r); *id != *old {
		c.setIdentity(id)
		c.discoveryGen.Add(1)
		c.wakeDiscovery()
	}
	return nil
}

// --- Home Assistant discovery --------------------------------------------

// ha returns the Home Assistant plane of the current broker connection.
func (c *Coordinator) ha() *publisher.Runtime { return c.haRuntime.Load() }

// deviceInfo is the identity as the hass package wants it.
func (c *Coordinator) deviceInfo() hass.DeviceInfo {
	id := c.ident.Load()
	return hass.DeviceInfo{
		Serial:      id.serial,
		Firmware:    id.firmware,
		ProductCode: id.productCode,
		HWRevision:  id.hwRevision,
		Name:        c.deps.Cfg.DeviceName,
	}
}

// buildBundle renders the device document once the serial is known. A
// document that does not render or contain is withheld whole and logged;
// the failure is deterministic, so the discovery loop does not retry it.
func (c *Coordinator) buildBundle() {
	c.bundle = nil
	b, err := hass.RenderBundle(c.deps.Cfg.MQTTTopic, c.deps.Cfg.Language, c.deviceInfo(), c.deps.Catalog, hass.Origin(version.Version))
	if err != nil {
		c.log.Error("coordinator.discovery_bundle_render", slog.String("err", err.Error()))
		return
	}
	contained := discovery.Contain(b, discovery.ContainOptions{})
	if err := contained.Err(); err != nil {
		c.log.Error("coordinator.discovery_bundle_invalid", slog.String("err", err.Error()))
		return
	}
	for _, key := range slices.Sorted(maps.Keys(contained.Withheld)) {
		c.log.Error("coordinator.discovery_component_withheld", slog.String("component", key))
	}
	c.bundle = b
	c.bundleTopic = hass.BundleConfigTopic(c.deps.Cfg.HASSBaseTopic, c.deviceInfo())
	c.log.Info("coordinator.discovery_bundle_built",
		slog.String("topic", c.bundleTopic),
		slog.Int("components", len(b.Components)))
}

// publishDiscovery writes the retained device document. A reconnect during
// the publish leaves it unsent, so the loop sends it again.
func (c *Coordinator) publishDiscovery(ctx context.Context) {
	if c.bundle == nil {
		return
	}
	gen := c.discoveryGen.Load()
	if !c.bundleFitsBroker() {
		c.discoverySent.Store(gen)
		return
	}
	written, err := c.ha().PublishBundle(ctx, c.bundle)
	if err != nil {
		c.log.Warn("coordinator.discovery_publish", slog.String("topic", c.bundleTopic), slog.String("err", err.Error()))
		return
	}
	c.discoverySent.Store(gen)
	c.log.Info("coordinator.discovery_sent",
		slog.Int("entities", len(c.bundle.Components)),
		slog.Bool("written", written))
}

// bundleFitsBroker checks the document against the broker's advertised
// Maximum Packet Size before publishing it; an unknown limit is not a
// small one.
func (c *Coordinator) bundleFitsBroker() bool {
	if c.deps.BrokerMaxPacketSize == nil {
		return true
	}
	maxPacket, known := c.deps.BrokerMaxPacketSize()
	if !known || maxPacket == 0 {
		return true
	}
	payload, err := json.Marshal(c.bundle)
	if err != nil {
		c.log.Error("coordinator.discovery_bundle_marshal", slog.String("err", err.Error()))
		return false
	}
	size, err := c.bundlePacketSize(payload)
	if err != nil {
		// The encoder refused the packet the runtime is about to send, so
		// the PUBLISH would fail the same way.
		c.log.Error("coordinator.discovery_bundle_unmeasurable",
			slog.String("topic", c.bundleTopic), slog.String("err", err.Error()))
		return false
	}
	if size <= uint64(maxPacket) {
		return true
	}
	c.log.Error("coordinator.discovery_bundle_too_large",
		slog.String("topic", c.bundleTopic),
		slog.Uint64("bytes", size),
		slog.Uint64("broker_maximum", uint64(maxPacket)))
	return false
}

// v5Measure is an MQTT 5.0 client that is never connected: it exists only
// for its PublishSize, go-mqtt's own encoder run into a byte counter, which
// needs no connection. It measures the document when [Deps.PublishSize] is
// not wired; MQTT 5.0 because it is the larger of the two encodings.
var v5Measure = mqtt.NewTCPClient(mqtt.TCPConfig{Logger: slog.New(slog.DiscardHandler)})

// discoveryWireQoS is [DiscoveryQoS] on the wire, the level the document is
// published and so measured at.
var discoveryWireQoS = func() byte {
	b, ok := DiscoveryQoS.Wire()
	if !ok {
		panic("coordinator: DiscoveryQoS is not a wire level")
	}
	return b
}()

// bundlePacketSize is the size of the PUBLISH the discovery document
// becomes, measured by go-mqtt's encoder rather than estimated, so the
// preflight and the refusal go-mqtt raises inside the PUBLISH
// (mqtt.ErrPacketTooLarge) are the same arithmetic.
func (c *Coordinator) bundlePacketSize(payload []byte) (uint64, error) {
	var (
		n   int
		err error
	)
	if c.deps.PublishSize != nil {
		n, err = c.deps.PublishSize(c.bundleTopic, payload, discoveryWireQoS)
	} else {
		n, err = v5Measure.PublishSize(c.bundleTopic, payload, mqtt.QoS(discoveryWireQoS))
	}
	if err != nil {
		return 0, err
	}
	return uint64(n), nil //nolint:gosec // a size is never negative
}

// onBirth handles Home Assistant's birth message: re-send the document, in
// case the broker no longer holds the retained copy, because somebody
// cleared it. (A broker that restarted without its store drops the link,
// and the reconnect sends the document.)
func (c *Coordinator) onBirth(msg *mqtt.Message) {
	if msg.Topic != c.hassStatus || string(msg.Payload) != publisher.BirthPayload {
		return
	}
	c.log.Info("coordinator.hass_birth_seen")
	c.birthSeen.Store(true)
	c.wakeDiscovery()
}

// discoveryTick is how often an unsent document is tried again.
const discoveryTick = 5 * time.Second

// discoveryLoop waits HASS_BIRTH_GRACETIME, so that a Home Assistant
// starting alongside sees the document, and then keeps the document on the
// broker: again after a birth, a reconnect, a failed publish, and when the
// wallbox's identity has changed.
func (c *Coordinator) discoveryLoop(ctx context.Context) error {
	grace := c.deps.Cfg.HASSBirthGracetimeDuration()
	c.log.Info("coordinator.hass_birth_wait", slog.Duration("for", grace))
	select {
	case <-ctx.Done():
		return nil
	case <-time.After(grace):
	}
	var built *identity
	for {
		if id := c.ident.Load(); id != built {
			built = id
			c.buildBundle()
		}
		if c.birthSeen.Swap(false) {
			// Republish sends what PublishBundle would leave out as
			// unchanged on this connection.
			if n, err := c.ha().Republish(ctx); err != nil {
				c.log.Warn("coordinator.discovery_republish", slog.Int("sent", n), slog.String("err", err.Error()))
			}
		}
		if c.discoverySent.Load() != c.discoveryGen.Load() {
			c.publishDiscovery(ctx)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-c.discWake:
		case <-time.After(discoveryTick):
		}
	}
}

// wakeDiscovery signals the discovery loop; it never blocks.
func (c *Coordinator) wakeDiscovery() {
	select {
	case c.discWake <- struct{}{}:
	default:
	}
}

// --- availability ----------------------------------------------------------

// PublishOnline (re)announces this daemon on a broker connection. Wired
// to the MQTT lifecycle's OnConnect hook, so it runs on every connect:
//
//   - a fresh Home Assistant plane (its memory is per connection) and
//     the discovery document re-sent;
//   - `<name>/connected` at 2 (wallbox reachable) or 1;
//   - `<name>/info`;
//   - the wallbox's `online` item, then every cached status object, so a
//     broker that lost its retained store is complete again.
func (c *Coordinator) PublishOnline(ctx context.Context) {
	fresh := c.deps.NewHARuntime()
	if fresh != nil {
		if old := c.haRuntime.Swap(fresh); old != nil {
			old.Close()
		}
	}
	c.discoveryGen.Add(1)
	c.wakeDiscovery()
	up := c.wallboxUp()
	var err error
	if up {
		_, err = c.ha().SetConnected(ctx, discovery.ConnectedOperational)
	} else {
		err = c.ha().AnnounceOnline(ctx)
	}
	if err != nil {
		c.log.Warn("coordinator.online_failed", slog.String("err", err.Error()))
	}
	if c.deps.Instance != nil {
		if err := c.deps.Instance.AnnounceInfo(ctx); err != nil {
			c.log.Log(ctx, c.publishLevel(), "coordinator.info_failed", slog.String("err", err.Error()))
		}
	}
	c.publishDeviceOnline(ctx, up)
	if _, err := c.deps.StatePlane.Republish(ctx); err != nil {
		c.log.Log(ctx, c.publishLevel(), "coordinator.state_republish_failed", slog.String("err", err.Error()))
	}
}

// PublishOffline marks this daemon unavailable on a clean shutdown; the
// Last Will only fires on an ungraceful disconnect.
func (c *Coordinator) PublishOffline(ctx context.Context) {
	if err := c.ha().AnnounceOffline(ctx); err != nil {
		c.log.Warn("coordinator.offline_failed", slog.String("err", err.Error()))
	}
}

// wallboxUp reports whether the wallbox answers and may be commanded.
func (c *Coordinator) wallboxUp() bool {
	return c.ident.Load() != nil && c.answering.Load() && c.deps.Device.IsConnected()
}

// updateUpstream reports the wallbox's reachability on `<name>/connected`
// (2/1) and on its `online` item. Both are no-ops when nothing changed.
func (c *Coordinator) updateUpstream(ctx context.Context) {
	up := c.wallboxUp()
	level := discovery.ConnectedBroker
	if up {
		level = discovery.ConnectedOperational
	}
	if _, err := c.ha().SetConnected(ctx, level); err != nil {
		c.log.Log(ctx, c.publishLevel(), "coordinator.connected_failed", slog.Int("level", level), slog.String("err", err.Error()))
	}
	c.publishDeviceOnline(ctx, up)
}

func (c *Coordinator) publishDeviceOnline(ctx context.Context, up bool) {
	id := c.ident.Load()
	if id == nil {
		return
	}
	t := hass.OnlineTopic(c.deps.Cfg.MQTTTopic, id.serial)
	if _, err := c.deps.StatePlane.PublishStatus(ctx, t, publisher.Observation{Value: up, At: c.deps.Now()}); err != nil {
		c.log.Log(ctx, c.publishLevel(), "coordinator.publish_failed", slog.String("topic", t), slog.String("err", err.Error()))
	}
}

// watchdogTick is the Modbus watchdog period. A var so tests can shorten it.
var watchdogTick = 5 * time.Second

// modbusWatchdog reconnects the wallbox when the transport reports a
// closed socket (it poisons the connection on any I/O error). It returns
// only when ctx ends, or when another wallbox answers.
func (c *Coordinator) modbusWatchdog(ctx context.Context) error {
	failed := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(watchdogTick):
		}
		if !c.deps.Device.IsConnected() {
			c.answering.Store(false)
			c.linkMu.Lock()
			c.confirmed.Store(false)
			c.linkMu.Unlock()
			c.updateUpstream(ctx)
			done := c.diag.attempts.Attempt(diag.Attempt{Step: diag.StepConnect, Quiet: true})
			err := c.deps.Device.Connect(ctx)
			if ctx.Err() != nil {
				return nil //nolint:nilerr // the stop is no failure
			}
			done(err)
			if err != nil {
				// One line for an outage, not two every few seconds.
				level := slog.LevelWarn
				if failed {
					level = slog.LevelDebug
				}
				failed = true
				c.log.Log(ctx, level, "coordinator.modbus_reconnect_failed", slog.String("err", err.Error()))
				continue
			}
			failed = false
			c.log.Info("coordinator.modbus_reconnected")
			c.forgetReported()
		}
		if c.confirmed.Load() {
			continue
		}
		switch err := c.confirmWallbox(ctx); {
		case errors.Is(err, ErrWallboxReplaced):
			c.log.Error("coordinator.wallbox_replaced", slog.String("err", err.Error()))
			return err
		case err != nil:
			c.log.Debug("coordinator.wallbox_silent", slog.String("err", err.Error()))
		default:
			select {
			case c.repoll <- struct{}{}:
			default:
			}
		}
	}
}

// forgetReported drops what the wallbox reported and took on the connection
// before: one that restarted may hold other values, and a command must not be
// left out as unchanged because of them.
func (c *Coordinator) forgetReported() {
	c.linkGen.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.raw)
	clear(c.written)
}

// publishLevel is the level a refused publish is logged at. While the broker
// is away every one is refused; the connection's own log says so once, and a
// reconnect sends them all.
func (c *Coordinator) publishLevel() slog.Level {
	if c.deps.BrokerConnected != nil && !c.deps.BrokerConnected() {
		return slog.LevelDebug
	}
	return slog.LevelWarn
}
