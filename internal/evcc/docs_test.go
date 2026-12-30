// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package evcc

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/SukramJ/go-keba2mqtt/internal/config"
	"github.com/SukramJ/go-keba2mqtt/internal/hass"
)

// TestDocsSnippetMatchesTheProfile is the contract the shared profile
// asks for: every topic the evcc.yaml in docs/evcc.md names is one this
// bridge publishes (status) or routes (set), every getter reads `.val`,
// every setter writes a command topic, every command is documented, every
// status key evcc has a getter for is read, and the evcc 0.321 rules for
// a custom charger hold (tos: true with phases1p3p).
func TestDocsSnippetMatchesTheProfile(t *testing.T) {
	t.Parallel()
	md, err := os.ReadFile("../../docs/evcc.md")
	if err != nil {
		t.Fatal(err)
	}
	// A Windows checkout may carry CRLF line endings.
	md = bytes.ReplaceAll(md, []byte("\r\n"), []byte("\n"))
	blocks := regexp.MustCompile("(?s)```yaml\n(.*?)```").FindAllSubmatch(md, -1)
	if len(blocks) != 1 {
		t.Fatalf("docs/evcc.md has %d yaml blocks, want 1", len(blocks))
	}
	var doc struct {
		Chargers []map[string]any `yaml:"chargers"`
	}
	if err := yaml.Unmarshal(blocks[0][1], &doc); err != nil {
		t.Fatalf("snippet is not YAML: %v", err)
	}
	if len(doc.Chargers) != 1 || doc.Chargers[0]["type"] != "custom" {
		t.Fatalf("want one custom charger, got %v", doc.Chargers)
	}

	const serial = "18416854"
	status := map[string]bool{}
	for _, k := range StatusKeys() {
		status[hass.StateTopic("keba", serial, Group, k)] = true
	}
	set := map[string]bool{}
	for _, k := range Commands {
		set[hass.CommandTopic("keba", serial, Group, k)] = true
	}

	var setters, repeated []string
	read := map[string]bool{}
	check := func(field string, src map[string]any) {
		if src["source"] == "watchdog" {
			// evcc's watchdog plugin repeats the setter in `set` every
			// timeout/2. A `reset` value would not be repeated.
			d, err := time.ParseDuration(fmt.Sprint(src["timeout"]))
			if err != nil || d <= 0 {
				t.Errorf("%s: watchdog timeout %v: %v", field, src["timeout"], err)
			}
			if maxAge := config.DefaultFailsafeKeepaliveMaxAge * time.Second; 2*d > maxAge {
				t.Errorf("%s: watchdog timeout %v, want at most half of FAILSAFE_KEEPALIVE_MAX_AGE (%v)", field, d, maxAge)
			}
			if _, ok := src["reset"]; ok {
				t.Errorf("%s: the watchdog must repeat every value, a stop included", field)
			}
			src, _ = src["set"].(map[string]any)
			repeated = append(repeated, field)
		}
		if src["source"] != "mqtt" {
			t.Errorf("%s: source %v, want mqtt", field, src["source"])
		}
		topic, _ := src["topic"].(string)
		switch {
		case status[topic]:
			if src["jq"] != ".val" {
				t.Errorf("%s reads %s without jq: .val", field, topic)
			}
			read[topic[strings.LastIndex(topic, "/")+1:]] = true
		case set[topic]:
			if _, ok := src["jq"]; ok {
				t.Errorf("%s writes %s with a jq filter", field, topic)
			}
			if !strings.HasSuffix(topic, "/"+field) {
				t.Errorf("setter %s writes %s, want the command of the same name", field, topic)
			}
			setters = append(setters, field)
		default:
			t.Errorf("%s: %q is neither a published status nor a routed command topic", field, topic)
		}
	}
	for field, v := range doc.Chargers[0] {
		switch src := v.(type) {
		case map[string]any:
			check(field, src)
		case []any:
			for _, e := range src {
				if m, ok := e.(map[string]any); ok {
					check(field, m)
				}
			}
		}
	}
	charger := doc.Chargers[0]
	if _, ok := charger["phases1p3p"]; ok && charger["tos"] != true {
		t.Errorf("snippet sets phases1p3p without tos: true; evcc refuses to start")
	}
	if src, ok := charger["getphases"].(map[string]any); !ok ||
		src["topic"] != hass.StateTopic("keba", serial, Group, KeyPhases) {
		t.Errorf("getphases must read %s, got %v", KeyPhases, charger["getphases"])
	}
	for _, k := range StatusKeys() {
		// evcc's custom charger has no getter for the current limit.
		if k != KeyMaxCurrent && !read[k] {
			t.Errorf("snippet does not read the published status %q", k)
		}
	}

	// The setter evcc uses when both current setters are there; nothing else
	// renews the failsafe keepalive while the current is steady.
	if !slices.Equal(repeated, []string{CmdMaxCurrentMillis}) {
		t.Errorf("repeated setters %v, want %s", repeated, CmdMaxCurrentMillis)
	}

	slices.Sort(setters)
	want := slices.Clone(Commands)
	slices.Sort(want)
	if !slices.Equal(setters, want) {
		t.Errorf("snippet setters %v, want every command %v", setters, want)
	}
}
