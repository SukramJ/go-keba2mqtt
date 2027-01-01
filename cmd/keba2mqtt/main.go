// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

// Command keba2mqtt is the KEBA KeContact P40 → MQTT bridge daemon.
//
// It loads its configuration from $XDG_CONFIG_HOME/keba2mqtt/config.yaml
// (or --config, or KEBA_* environment variables alone), connects to the
// wallbox over Modbus TCP and to an MQTT broker, publishes the wallbox's
// values as mqtt-smarthome 2.0 status objects with optional Home
// Assistant discovery and the shared evcc profile, and writes commands
// back to the wallbox.
//
// SIGINT/SIGTERM cancel every in-flight transaction before exiting.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/SukramJ/go-bridgeui"
	"github.com/SukramJ/go-bridgeui/diagreport"

	"golang.org/x/sync/errgroup"

	"sukramj.dev/go-hamqtt/discovery"
	"sukramj.dev/go-hamqtt/publisher"
	hagomqtt "sukramj.dev/go-hamqtt/publisher/gomqtt"
	"sukramj.dev/go-modbus"
	"sukramj.dev/go-mqtt"

	"github.com/SukramJ/go-keba2mqtt/internal/config"
	"github.com/SukramJ/go-keba2mqtt/internal/coordinator"
	"github.com/SukramJ/go-keba2mqtt/internal/diag"
	"github.com/SukramJ/go-keba2mqtt/internal/hass"
	"github.com/SukramJ/go-keba2mqtt/internal/keba"
	"github.com/SukramJ/go-keba2mqtt/internal/state"
	"github.com/SukramJ/go-keba2mqtt/internal/version"
	"github.com/SukramJ/go-keba2mqtt/internal/web"
)

const clientIDBase = "keba2mqtt-"

func main() {
	configPath := flag.String("config", "",
		"explicit config.yaml path (defaults to the standard search order)")
	showVersion := flag.Bool("version", false, "print build info and exit")
	healthcheck := flag.Bool("healthcheck", false,
		"probe the local web UI health endpoint and exit 0 (healthy) or 1; container HEALTHCHECK hook")
	flag.Parse()

	if *showVersion {
		fmt.Println(version.String())
		return
	}
	if *healthcheck {
		os.Exit(runHealthcheck(*configPath))
	}

	// One level variable behind the one handler, so DEBUG and the
	// `maintenance/set/loglevel` command move the level actually logged at.
	// It governs the console only: the capture keeps every debug record
	// for the diagnostic reports, whatever the level. The redactor masks
	// attributes keyed like secrets and every known secret value (the
	// passwords) — on the console and in the reports alike.
	level := &slog.LevelVar{}
	redactor := diagreport.NewRedactor()
	redactor.AddSecretKey(diag.SecretKeys...)
	console := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level, ReplaceAttr: redactAttr(redactor)})
	capture := diagreport.NewCapture(console, diagreport.CaptureOptions{Redactor: redactor})
	logger := slog.New(capture)
	slog.SetDefault(logger)
	logger.Info("keba2mqtt.boot", slog.String("build", version.String()))

	// A SIGTERM cancels, and so does the maintenance `restart` inside run.
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, *configPath, logger, level, capture)
	cancel()
	if fatalErr(err) {
		logger.Error("keba2mqtt.fatal", slog.String("err", err.Error()))
		os.Exit(1)
	}
}

// fatalErr reports whether err is a genuine failure rather than the
// normal outcome of a cancelled run context — a SIGTERM during start-up
// must not make systemd record a clean stop as a failure.
func fatalErr(err error) bool {
	return err != nil && !errors.Is(err, context.Canceled)
}

// run is the testable entry point.
//
// It keeps diagnostic reports: one for the start, whose steps are the
// config, the broker and — finished by the coordinator — the wallbox's
// connection and identity read, and those the coordinator cuts later.
//
// The web page comes first and nothing waits for the broker: without it the
// page shows the wallbox and names what is missing.
func run(ctx context.Context, configPath string, logger *slog.Logger, level *slog.LevelVar, capture *diagreport.Capture) (err error) {
	var cfgRef atomic.Pointer[config.Config]
	var firmware atomic.Value
	firmware.Store("")
	// heads carries each kept report's head to `<name>/maintenance/report`
	// once the broker is up, without holding up the operation.
	heads := diagreport.NewHeads()
	heads.Logger = logger
	reports := openReports(logger, capture, &cfgRef, func() string { s, _ := firmware.Load().(string); return s }, heads.Offer)
	startup := reports.Begin(diagreport.KindStartup, diagreport.Begin{Trigger: "start", Global: true})
	defer func() { startup.Finish(err) }()

	// What the reports must leave out, before anything can log it; the
	// computer's names before the first path is logged, and a refused
	// configuration's too, because the error quotes its values.
	startup.Identify("config", diag.MachineIdentifiers()...)
	leaveOut := func(cfg *config.Config) {
		capture.Redactor().AddSecret(diag.Secrets(cfg)...)
		startup.Identify("config", diag.Identifiers(cfg)...)
	}
	step := startup.Step(diag.StepConfig)
	cfg, err := loadConfig(configPath, logger)
	if refused, ok := errors.AsType[*config.ValidationError](err); ok && refused.Config != nil {
		leaveOut(refused.Config)
	}
	step.End(err)
	if err != nil {
		return err
	}
	cfgRef.Store(cfg)
	leaveOut(cfg)
	if cfg.Debug {
		level.Set(slog.LevelDebug)
	}
	// TLS is opt-in via MQTT_TLS. Built at start-up so an unusable
	// MQTT_TLS_CA stops the daemon with the file named instead of failing
	// every handshake in the reconnect loop. Verification is only off when
	// the operator explicitly set MQTT_TLS_INSECURE.
	step = startup.Step(diag.StepMQTTTLS)
	tlsConfig, err := cfg.MQTTTLSConfig()
	step.End(err)
	if err != nil {
		return err
	}
	if cfg.MQTTTLS && cfg.MQTTTLSInsecure {
		logger.Warn("keba2mqtt.mqtt_tls_insecure",
			slog.String("effect", "broker certificate NOT verified; anyone on the path can impersonate the broker"),
			slog.String("action", "set MQTT_TLS_CA to your broker's CA instead"))
	}
	for _, key := range cfg.IgnoredTLSKeys() {
		logger.Warn("keba2mqtt.config_key_ignored",
			slog.String("key", key),
			slog.String("reason", "has no effect while MQTT_TLS is false"))
	}
	if layout := hass.NewLayout(cfg.MQTTTopic); !layout.Conformant() {
		logger.Warn("keba2mqtt.mqtt_topic_multi_level",
			slog.String("mqtt_topic", cfg.MQTTTopic),
			slog.String("effect", "runs outside mqtt-smarthome 2.0 §3; invisible to a +/info scan"))
	}

	// cancel is also the maintenance `restart` path: the same graceful
	// shutdown a SIGTERM takes, and the supervisor starts the process again.
	// A container and Kubernetes are detected; systemd says so with
	// KEBA_SUPERVISED=1 (script/install.sh).
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// --- wallbox ---
	//
	// The client's records name the wallbox, so its reports find them; its
	// observer keeps the recent requests (heads only, never register
	// values) for the reports' messages.
	wallboxLog := logger.With(slog.String("subject", diag.Subject))
	traffic := diag.NewTraffic(func(ev modbus.Event) {
		if ev.Kind != modbus.EventRequest {
			wallboxLog.Debug(diag.EventModbusObserved, slog.String("event", ev.Kind.String()), slog.Duration("duration", ev.Duration),
				slog.Any("err", ev.Err))
		}
	})
	device := keba.NewDevice(modbus.New(modbus.Config{
		Host:     cfg.ModbusIP,
		Port:     cfg.ModbusPort,
		UnitID:   cfg.ModbusUnitID,
		Timeout:  cfg.ModbusTimeoutDuration(),
		Logger:   wallboxLog,
		Observer: traffic.Observe,
	}), keba.WithIntervals(cfg.ModbusReadIntervalDuration(), cfg.ModbusWriteIntervalDuration()))
	// The unit-id probe dials a client of its own per candidate, through
	// the device's gate and with the bridge's own connection closed
	// meanwhile (keba.Device.ProbeUnits).
	probeUnits := func(ctx context.Context) []keba.UnitProbe {
		dial := func(unit byte) keba.Transport {
			return modbus.New(modbus.Config{
				Host: cfg.ModbusIP, Port: cfg.ModbusPort, UnitID: unit,
				Timeout: cfg.ModbusTimeoutDuration(), Logger: wallboxLog, Observer: traffic.Observe,
			})
		}
		return device.ProbeUnits(ctx, dial, keba.RegSerialNumber, diag.ProbeCandidates(cfg.ModbusUnitID))
	}
	catalog := keba.NewCatalog(cfg.RFIDEnable)

	// --- Home Assistant plane ---
	//
	// Built BEFORE the MQTT client, because the Last Will is part of
	// CONNECT and the will is this runtime's statement: Will() returns the
	// topic and payload AnnounceOnline/AnnounceOffline write, the
	// `<name>/connected` every entity reads its bridge availability from.
	// A factory, because the runtime's memory is per connection; the
	// coordinator builds a fresh one on every (re)connect.
	haLink := &deferredTransport{}
	haConfig := coordinator.HARuntimeConfig(cfg, logger)
	newHARuntime := func() *publisher.Runtime { return publisher.New(haLink, haConfig) }
	bootRuntime := newHARuntime()
	defer bootRuntime.Close()
	will, err := bootRuntime.Will()
	if err != nil {
		return fmt.Errorf("keba2mqtt: mqtt will: %w", err)
	}

	// --- mqtt ---
	mqttClient := mqtt.NewTCPClient(mqtt.TCPConfig{
		BrokerURL:  cfg.MQTTBrokerURL(),
		ClientID:   clientIDBase + strings.ReplaceAll(cfg.MQTTTopic, "/", "-"),
		Username:   cfg.MQTTLogin,
		Password:   cfg.MQTTPassword,
		KeepAlive:  60 * time.Second,
		CleanStart: true,
		Will: &mqtt.Will{
			Topic:   will.Topic,
			Payload: will.Payload,
			QoS:     mqtt.QoS(will.QoS),
			Retain:  will.Retain,
		},
		TLSConfig: tlsConfig,
		Logger:    logger,
	})
	mqttLifecycle := mqtt.NewLifecycle(mqtt.DefaultLifecycle(), mqttClient)
	// Publishes fail fast while the broker is degraded; subscribes go
	// around the breaker.
	breaker := mqtt.NewBreaker(mqttClient, mqtt.BreakerConfig{
		OnStateChange: func(from, to mqtt.BreakerState) {
			logger.Warn("keba2mqtt.mqtt_breaker_state",
				slog.String("from", from.String()), slog.String("to", to.String()))
		},
	})
	resetBreakerOnConnect(mqttLifecycle, breaker)
	haLink.wire(hagomqtt.Split(breaker, mqttClient))

	// --- state plane: {"val","ts","lc"} status objects, retained, QoS 0 ---
	statePlane := publisher.StateFor(bootRuntime, publisher.StateConfig{
		QoS:            coordinator.StateQoS,
		PulseQoS:       coordinator.StateQoS,
		Encoding:       discovery.StatusObjectEncoding,
		CommandFilters: []string{hass.CommandFilter(cfg.MQTTTopic)},
		Logger:         logger,
	})

	// --- `<name>/info` and the maintenance topics ---
	// `maintenance/set/report` cuts the wallbox's device report; the
	// profile reader is the coordinator's, set below before MQTT starts.
	deviceReports := &bridgeui.DeviceReports{Store: reports, Logger: logger}
	instance := publisher.NewInstance(haLink, publisher.InstanceConfig{
		Layout:              hass.NewLayout(cfg.MQTTTopic),
		Name:                hass.OriginName,
		Version:             version.Version,
		Extra:               instanceInfo(cfg),
		MaintenanceDisabled: !cfg.MQTTMaintenance,
		SetLogLevel:         publisher.LevelVarSetter(level),
		Supervised:          publisher.DetectSupervised(config.EnvPrefix + "SUPERVISED"),
		Shutdown:            cancel,
		StatsInterval:       publisher.StatsInterval(cfg.MQTTStatsInterval),
		Commands:            map[string]publisher.MaintenanceHandler{"report": reportCommand(ctx, deviceReports)},
		Logger:              logger,
	})

	var store *state.Store
	if cfg.WebEnable {
		store = state.New()
	}

	brokerUp := make(chan struct{})
	c := coordinator.New(coordinator.Deps{ //nolint:contextcheck // the reports take the context of Run
		Cfg:             cfg,
		Catalog:         catalog,
		Device:          device,
		MQTT:            mqtt.SplitClient(breaker, mqttClient),
		Logger:          logger,
		Store:           store,
		NewHARuntime:    newHARuntime,
		StatePlane:      statePlane,
		Instance:        instance,
		BrokerUp:        brokerUp,
		BrokerConnected: mqttClient.IsConnected,
		// The broker's advertised limit, and what the document costs
		// against it: the PUBLISH this client would send, measured by its
		// own encoder.
		BrokerMaxPacketSize: brokerMaxPacketSize(mqttClient),
		PublishSize:         clientPublishSize(mqttClient),
		Reports:             reports,
		Startup:             startup,
		Traffic:             traffic,
		ProbeUnits:          probeUnits,
		Identifiers:         diag.Identifiers(cfg),
		Firmware:            func(fw string) { firmware.Store(fw) },
	})

	deviceReports.Onboarding = c.Onboarding()
	// Registered before Start so the first connect announces too.
	mqttLifecycle.OnConnect(c.PublishOnline)
	g, gctx := errgroup.WithContext(ctx)
	if cfg.WebEnable {
		webCfg := webConfig(cfg)
		webCfg.Logger, webCfg.Reports, webCfg.Onboarding = logger, reports, c.Onboarding()
		webSrv := web.New(webCfg, c)
		g.Go(func() error { return webSrv.Run(gctx) })
	}
	// The broker's first refusal ends the start report (the retries go
	// on): a broker that never answers leaves a report that says why.
	step = startup.Step(diag.StepMQTT)
	g.Go(func() error {
		err := startMQTT(gctx, mqttLifecycle, time.Second, 30*time.Second, logger, func(err error) {
			step.End(err)
			startup.Finish(err)
		})
		step.End(err)
		if err != nil {
			return fmt.Errorf("keba2mqtt: mqtt start: %w", err)
		}
		close(brokerUp)
		go func() { _ = instance.RunStats(gctx) }()
		if instance.Maintenance() {
			go func() {
				_ = heads.Run(gctx, func(pctx context.Context, body []byte) error {
					return instance.PublishMaintenance(pctx, body, "report")
				})
			}()
		}
		return nil
	})
	g.Go(func() error { return c.Run(gctx) })
	err = g.Wait()

	// Bounded, so a hung broker cannot block shutdown. A clean DISCONNECT
	// suppresses the will, so say 0 ourselves first — past an open breaker,
	// which would keep back just this message.
	stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer stopCancel()
	if mqttClient.IsConnected() {
		breaker.Reset()
		c.PublishOffline(stopCtx)
	}
	_ = mqttLifecycle.Stop(stopCtx)
	waitFor(stopCtx, deviceReports.Wait)
	return err
}

// waitFor waits for wait to return, until ctx ends.
func waitFor(ctx context.Context, wait func()) {
	done := make(chan struct{})
	go func() {
		wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// webConfig is the web server's part of the configuration.
func webConfig(cfg *config.Config) web.Config {
	return web.Config{
		Bind:           cfg.WebBind,
		User:           cfg.WebUser,
		Password:       cfg.WebPassword,
		AllowedHosts:   cfg.WebAllowedHosts,
		TrustedProxies: cfg.WebTrustedProxyPrefixes(),
		AllowedPeers:   webPeers(cfg),
		Language:       cfg.Language,
	}
}

// webPeers are the addresses that may open the page: WEB_ALLOWED_PEERS and,
// when that is set, the bridge's own, because --healthcheck asks the page
// from there: loopback, and the address in WEB_BIND.
func webPeers(cfg *config.Config) []netip.Prefix {
	peers := cfg.WebAllowedPeerPrefixes()
	if len(peers) == 0 {
		return nil
	}
	peers = append(peers, netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"))
	if bind, err := netip.ParseAddrPort(cfg.WebBind); err == nil && !bind.Addr().IsUnspecified() {
		addr := bind.Addr().Unmap().WithZone("")
		peers = append(peers, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return peers
}

// instanceInfo is this project's own `<name>/info` fields.
func instanceInfo(cfg *config.Config) map[string]any {
	return map[string]any{
		"modbus":       net.JoinHostPort(cfg.ModbusIP, strconv.Itoa(cfg.ModbusPort)),
		"ha_discovery": cfg.HASSEnable,
		"evcc":         cfg.EVCCEnable,
	}
}

// mqttStarter is the subset of [*mqtt.Lifecycle] startMQTT drives.
type mqttStarter interface {
	Start(ctx context.Context) error
}

// startMQTT retries the first broker connect with bounded backoff: a
// broker still booting alongside this daemon (power-outage recovery) is
// not a configuration error. Lifecycle.Start makes one attempt and only
// reconnects after a first success.
//
// firstFailure, when set, sees the first failed attempt.
func startMQTT(ctx context.Context, lc mqttStarter, backoff, maxBackoff time.Duration, logger *slog.Logger, firstFailure func(error)) error {
	for {
		err := lc.Start(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if firstFailure != nil {
			firstFailure(err)
			firstFailure = nil
		}
		logger.Warn("keba2mqtt.mqtt_start_retry",
			slog.String("err", err.Error()),
			slog.Duration("retry_in", backoff))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, maxBackoff)
	}
}

// runHealthcheck implements the container HEALTHCHECK hook: exit 0 when
// healthy or when there is no signal (web UI off, config unreadable),
// exit 1 when the daemon should be serving but does not answer.
func runHealthcheck(configPath string) int {
	cfg, err := loadConfig(configPath, slog.New(slog.DiscardHandler))
	if err != nil || !cfg.WebEnable {
		return 0
	}
	host, port, err := net.SplitHostPort(cfg.WebBind)
	if err != nil {
		return 0
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://"+net.JoinHostPort(host, port)+"/api/health", http.NoBody)
	if err != nil {
		return 1
	}
	if cfg.WebUser != "" && cfg.WebPassword != "" {
		req.SetBasicAuth(cfg.WebUser, cfg.WebPassword)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		return 0
	}
	return 1
}

// loadConfig finds and parses the config. Without a file the config is
// built from KEBA_* environment variables and defaults alone — the Home
// Assistant add-on and env-only `docker run` ship no file.
func loadConfig(explicit string, logger *slog.Logger) (*config.Config, error) {
	env := config.OSEnv{}
	path := explicit
	if path == "" {
		if located, ok := config.Locate(env); ok {
			path = located
		}
	}
	if path == "" {
		cfg, err := config.Load(strings.NewReader(""), env)
		if err != nil {
			return nil, err
		}
		logger.Info("keba2mqtt.config_loaded", slog.String("path", "(environment only)"))
		return cfg, nil
	}
	logger.Info("keba2mqtt.config_loaded", slog.String("path", path))
	return config.LoadFile(path, env)
}

var errTransportNotWired = errors.New("keba2mqtt: transport used before the client was wired")

// deferredTransport is a [publisher.Transport] whose client is supplied
// after construction: the will has to be read from the runtime before
// the MQTT client that carries it exists.
type deferredTransport struct {
	mu sync.RWMutex
	tr publisher.Transport
}

func (d *deferredTransport) wire(tr publisher.Transport) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tr = tr
}

func (d *deferredTransport) target() (publisher.Transport, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.tr == nil {
		return nil, errTransportNotWired
	}
	return d.tr, nil
}

// Publish implements [publisher.Transport].
func (d *deferredTransport) Publish(ctx context.Context, topic string, payload []byte, qos byte, retain bool) error {
	tr, err := d.target()
	if err != nil {
		return err
	}
	return tr.Publish(ctx, topic, payload, qos, retain)
}

// Subscribe implements [publisher.Transport].
func (d *deferredTransport) Subscribe(ctx context.Context, filter string, qos byte, h publisher.Handler) error {
	tr, err := d.target()
	if err != nil {
		return err
	}
	return tr.Subscribe(ctx, filter, qos, h)
}

// Unsubscribe implements [publisher.Transport].
func (d *deferredTransport) Unsubscribe(ctx context.Context, filter string) error {
	tr, err := d.target()
	if err != nil {
		return err
	}
	return tr.Unsubscribe(ctx, filter)
}

// brokerMaxPacketSize is the coordinator's BrokerMaxPacketSize hook over
// client: the Maximum Packet Size the broker advertised in its CONNACK, and
// whether a connect has happened yet.
func brokerMaxPacketSize(client *mqtt.TCPClient) func() (uint32, bool) {
	return func() (uint32, bool) {
		res, ok := client.ConnectResult()
		if !ok {
			return 0, false
		}
		return res.MaximumPacketSize, true
	}
}

// clientPublishSize is the coordinator's PublishSize hook over client: the
// size of the PUBLISH client would send, measured by its own encoder on its
// own protocol version (mqtt.TCPClient.PublishSize).
func clientPublishSize(client *mqtt.TCPClient) func(topic string, payload []byte, qos byte) (int, error) {
	return func(topic string, payload []byte, qos byte) (int, error) {
		return client.PublishSize(topic, payload, mqtt.QoS(qos))
	}
}

// resetBreakerOnConnect closes the publish circuit breaker on every
// successful (re)connect, as go-mqtt v1.9.0's Breaker documentation
// recommends ("Call Breaker.Reset from Lifecycle.OnConnect to close it after
// a reconnect"): a connection drop fails every QoS 1/2 publish in flight
// with ErrConnectionLost at once, each counts, and with FailureThreshold or
// more in flight the circuit is open when the link is back — so the
// publishes of the reconnect would fail fast with ErrCircuitOpen until a
// recovery probe happened to succeed. Registered before every other
// OnConnect callback (they run in registration order), so the
// announcements of the reconnect already go through a closed circuit.
func resetBreakerOnConnect(lc *mqtt.Lifecycle, b *mqtt.Breaker) {
	lc.OnConnect(func(context.Context) { b.Reset() })
}

// reportCommand is `<name>/maintenance/set/report`: the bridge serves one
// wallbox, so any payload cuts its device report, in the background under
// the daemon's ctx — the handler's own ends when it returns — one at a
// time.
func reportCommand(ctx context.Context, reports *bridgeui.DeviceReports) publisher.MaintenanceHandler {
	return func(context.Context, publisher.SetValue) { reports.Request(ctx, diag.Subject) }
}

// openReports opens the diagnostic report store in diag.Dir. A directory that
// cannot be used costs a warning: the reports stay in memory until it can.
func openReports(logger *slog.Logger, capture *diagreport.Capture, cfg *atomic.Pointer[config.Config], firmware func() string, onReport func(diagreport.Summary)) *diagreport.Store {
	reports, err := diagreport.Open(diagreport.Options{
		Dir:         diag.Dir(os.Getenv),
		Bridge:      diag.Bridge(),
		Capture:     capture,
		Catalog:     diag.Catalog(),
		Classifiers: []diagreport.Classifier{diag.Classify},
		Describe:    diag.Describe,
		Environment: diag.Environment(cfg.Load, firmware),
		OnReport:    onReport,
		Logger:      logger,
	})
	if err != nil {
		// Open logs what is wrong with the directory and goes on without it.
		panic("diagreport: " + err.Error())
	}
	return reports
}

// redactAttr masks a log attribute keyed like a secret and every known
// secret value in a string attribute, for the console.
func redactAttr(r *diagreport.Redactor) func([]string, slog.Attr) slog.Attr {
	return func(_ []string, a slog.Attr) slog.Attr {
		if r.SecretKey(a.Key) {
			return slog.String(a.Key, diagreport.Redacted)
		}
		if a.Value.Kind() == slog.KindString {
			if s := a.Value.String(); s != "" {
				if red := r.Text(s); red != s {
					return slog.String(a.Key, red)
				}
			}
		}
		return a
	}
}
