// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"
	"sukramj.dev/go-mqtt"

	"github.com/SukramJ/go-keba2mqtt/internal/state"
	"github.com/SukramJ/go-keba2mqtt/internal/web"
)

type flakyStarter struct{ failures, calls int }

func (f *flakyStarter) Start(context.Context) error {
	f.calls++
	if f.calls <= f.failures {
		return errors.New("broker not up yet")
	}
	return nil
}

// A broker still booting is retried, not fatal.
func TestStartMQTTRetries(t *testing.T) {
	t.Parallel()
	s := &flakyStarter{failures: 3}
	if err := startMQTT(context.Background(), s, time.Millisecond, 2*time.Millisecond, slog.New(slog.DiscardHandler), nil); err != nil {
		t.Fatal(err)
	}
	if s.calls != 4 {
		t.Fatalf("%d attempts, want 4", s.calls)
	}
}

func TestStartMQTTStopsOnCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := startMQTT(ctx, &flakyStarter{failures: 100}, time.Hour, time.Hour, slog.New(slog.DiscardHandler), nil)
	if !errors.Is(err, context.Canceled) || fatalErr(err) {
		t.Fatalf("err = %v; a cancelled start must not be fatal", err)
	}
}

func TestDeferredTransportBeforeWire(t *testing.T) {
	t.Parallel()
	var d deferredTransport
	if err := d.Publish(context.Background(), "t", nil, 0, false); !errors.Is(err, errTransportNotWired) {
		t.Fatalf("err = %v", err)
	}
}

// The healthcheck is a no-op (healthy) without a web UI, and unhealthy
// when the UI should answer but does not.
func TestHealthcheck(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	cfg := filepath.Join(dir, "c.yaml")
	write := func(s string) {
		if err := os.WriteFile(cfg, []byte("MODBUS_IP: 127.0.0.1\nMQTT_SERVER: localhost\n"+s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("WEB_ENABLE: false\n")
	if code := runHealthcheck(cfg); code != 0 {
		t.Fatalf("web off: exit %d", code)
	}
	write("WEB_ENABLE: true\nWEB_BIND: 127.0.0.1:1\n")
	if code := runHealthcheck(cfg); code != 1 {
		t.Fatalf("nothing listening: exit %d", code)
	}
}

// healthBackend answers the health route and nothing else.
type healthBackend struct{ web.Backend }

func (healthBackend) Health() state.Health { return state.Health{Status: "ok"} }

// The healthcheck asks the page from the bridge's own address, which
// WEB_ALLOWED_PEERS need not list.
func TestHealthcheckWithAllowedPeers(t *testing.T) {
	ts := httptest.NewUnstartedServer(nil)
	defer ts.Close()
	file := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(file, []byte("MODBUS_IP: 127.0.0.1\nMQTT_SERVER: localhost\nWEB_ENABLE: true\nWEB_BIND: "+
		strings.Replace(ts.Listener.Addr().String(), "127.0.0.1", "0.0.0.0", 1)+"\nWEB_ALLOWED_PEERS: [192.0.2.1]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(file, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = web.New(webConfig(cfg), healthBackend{}).Handler()
	ts.Start()
	if code := runHealthcheck(file); code != 0 {
		t.Errorf("exit %d, want 0", code)
	}

	cfg.WebBind = "192.168.1.5:8080"
	if own := netip.MustParsePrefix("192.168.1.5/32"); !slices.Contains(webPeers(cfg), own) {
		t.Errorf("peers %v lack the address in WEB_BIND, where the healthcheck asks from", webPeers(cfg))
	}
	cfg.WebAllowedPeers = nil
	if got := webPeers(cfg); got != nil {
		t.Errorf("peers without WEB_ALLOWED_PEERS = %v, want none, which means every address", got)
	}
}

// The report of a start that a refused configuration ended quotes the refused
// value; its public variant names neither the broker nor the account.
func TestFailedStartReportNamesNoBroker(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KEBA_DATA_DIR", dir)
	file := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(file, []byte("MODBUS_IP: 192.0.2.7\nMQTT_SERVER: nas-keller\nMQTT_LOGIN: ottilie\n"+
		"HASS_BIRTH_TOPIC: nas-keller/ottilie/#\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	capture := diagreport.NewCapture(slog.DiscardHandler, diagreport.CaptureOptions{Redactor: diagreport.NewRedactor()})
	if err := run(t.Context(), file, slog.New(capture), &slog.LevelVar{}, capture); err == nil {
		t.Fatal("the configuration was accepted")
	}

	store, err := diagreport.Open(diagreport.Options{Dir: filepath.Join(dir, "diagreports"), Capture: capture})
	if err != nil {
		t.Fatal(err)
	}
	list := store.List(diagreport.KindStartup)
	if len(list) != 1 {
		t.Fatalf("%d start reports, want 1", len(list))
	}
	r, err := store.Get(list[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	full, err := r.JSON(diagreport.Full)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"nas-keller", "ottilie"} {
		if !strings.Contains(string(full), name) {
			t.Errorf("the full report lacks %q, so this test shows nothing", name)
		}
		if strings.Contains(r.Issue(), name) {
			t.Errorf("the issue text names %q", name)
		}
	}
}

// TestThePacketSizeHooksReadTheClient pins the two hooks main hands the
// coordinator: the broker maximum is unknown before a connect, and the
// document is measured by the client's own encoder on its own protocol
// version — a 3.1.1 PUBLISH carries no property block, so it is one byte
// smaller than the 5.0 one.
func TestThePacketSizeHooksReadTheClient(t *testing.T) {
	t.Parallel()
	v5 := mqtt.NewTCPClient(mqtt.TCPConfig{BrokerURL: "tcp://127.0.0.1:1", ClientID: "x"})
	v311 := mqtt.NewTCPClient(mqtt.TCPConfig{BrokerURL: "tcp://127.0.0.1:1", ClientID: "x", ProtocolVersion: mqtt.ProtocolV311})
	if _, known := brokerMaxPacketSize(v5)(); known {
		t.Error("an unconnected client reported a known broker maximum")
	}
	const topic = "homeassistant/device/keba_18416854/config"
	payload := make([]byte, 100)
	n5, err := clientPublishSize(v5)(topic, payload, 0)
	if err != nil {
		t.Fatal(err)
	}
	n311, err := clientPublishSize(v311)(topic, payload, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n311 != n5-1 {
		t.Errorf("3.1.1 measured %d, 5.0 %d; want the client's own encoding (one byte apart)", n311, n5)
	}
}

// fakeConnector connects at once and never drops: enough for a Lifecycle to
// run its OnConnect callbacks through the real hook path.
type fakeConnector struct{}

func (fakeConnector) Connect(context.Context) error    { return nil }
func (fakeConnector) Disconnect(context.Context) error { return nil }

// ackTimeoutPublisher fails every publish as a broker that stopped
// acknowledging, which the breaker counts.
type ackTimeoutPublisher struct{}

func (ackTimeoutPublisher) Publish(context.Context, string, []byte, mqtt.QoS, bool, ...mqtt.PublishOption) error {
	return mqtt.ErrAckTimeout
}

// TestAConnectClosesTheBreaker: a circuit opened before the (re)connect is
// closed by the connect itself, through Lifecycle.OnConnect — the hook main
// registers with resetBreakerOnConnect.
func TestAConnectClosesTheBreaker(t *testing.T) {
	t.Parallel()
	breaker := mqtt.NewBreaker(ackTimeoutPublisher{}, mqtt.BreakerConfig{FailureThreshold: 1})
	_ = breaker.Publish(t.Context(), "t", nil, mqtt.QoS1, false)
	if breaker.State() != mqtt.BreakerOpen {
		t.Fatalf("the breaker is %v after a counted failure, want open", breaker.State())
	}
	lc := mqtt.NewLifecycle(mqtt.LifecycleConfig{Logger: slog.New(slog.DiscardHandler)}, fakeConnector{})
	resetBreakerOnConnect(lc, breaker)
	if err := lc.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lc.Stop(context.Background()) })
	if breaker.State() != mqtt.BreakerClosed {
		t.Errorf("after a connect the breaker is %v, want closed: the reconnect's publishes would "+
			"fail fast with ErrCircuitOpen", breaker.State())
	}
}
