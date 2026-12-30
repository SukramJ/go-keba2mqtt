// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-keba2mqtt Authors.

package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// Env abstracts process environment access so tests can inject a
// hermetic env without touching os.Environ.
type Env interface {
	// LookupEnv mirrors os.LookupEnv.
	LookupEnv(key string) (string, bool)
	// Environ returns all KEY=VALUE pairs the daemon should consider
	// when applying KEBA_* overrides. Implementations may filter.
	Environ() []string
}

// OSEnv is the real-process implementation of [Env].
type OSEnv struct{}

// LookupEnv implements Env.
func (OSEnv) LookupEnv(key string) (string, bool) { return os.LookupEnv(key) }

// Environ implements Env.
func (OSEnv) Environ() []string { return os.Environ() }

// Load reads a config from r, applies KEBA_* overrides from env, fills
// defaults, and validates the result. Returns a fully usable Config or
// the first error encountered (parse errors short-circuit; validation
// errors are aggregated — see [ValidationError]).
func Load(r io.Reader, env Env) (*Config, error) {
	var raw map[string]any
	if err := yaml.NewDecoder(r).Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			raw = map[string]any{} // empty file is allowed; defaults kick in
		} else {
			return nil, fmt.Errorf("config: parse yaml: %w", err)
		}
	}
	if raw == nil {
		raw = map[string]any{}
	}

	raw, err := canonicalKeys(raw)
	if err != nil {
		return nil, err
	}
	var appliedEnv []string
	if env != nil {
		appliedEnv = applyEnvOverrides(raw, env)
	}
	if err := checkRenamedKeys(raw); err != nil {
		return nil, err
	}

	// Round-trip through yaml.v3 so the typed Config sees the merged
	// view (file + env). Marshal cannot fail on a sanitised dict.
	bs, err := yaml.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("config: re-marshal merged config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(bs, &cfg); err != nil {
		// A decode failure here almost always means an KEBA_* env
		// override coerced to a type the target field can't accept
		// (e.g. a non-numeric KEBA_MODBUS_PORT). Name the applied
		// overrides so the operator does not have to guess which one.
		if len(appliedEnv) > 0 {
			return nil, fmt.Errorf("config: decode merged config (env overrides applied: %s): %w",
				strings.Join(appliedEnv, ", "), err)
		}
		return nil, fmt.Errorf("config: decode merged config: %w", err)
	}

	applyDefaults(&cfg, raw)
	if err := Validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// canonicalKeys returns raw with every key in upper case, the spelling of
// the yaml tags: yaml.v3 compares a key with the tag exactly (v3.0.1
// decode.go:921) and drops what does not match without a word. A key given
// in two spellings is refused, because nothing says which value is meant.
func canonicalKeys(raw map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(raw))
	var issues []string
	for k, v := range raw {
		key := strings.ToUpper(k)
		if _, dup := out[key]; dup {
			issues = append(issues, key+" is set more than once (keys differ only in case)")
			continue
		}
		out[key] = v
	}
	if len(issues) > 0 {
		sort.Strings(issues)
		return nil, &ValidationError{Issues: issues}
	}
	return out, nil
}

// checkRenamedKeys refuses a configuration that still sets one of the
// [renamedKeys], in the file or as a KEBA_* env override (both end up in
// raw), naming the new key for each.
func checkRenamedKeys(raw map[string]any) error {
	var issues []string
	for _, k := range renamedKeys {
		if _, ok := raw[k[0]]; ok {
			issues = append(issues, fmt.Sprintf("%s was renamed to %s; rename the key (env: %s%s → %s%s)",
				k[0], k[1], EnvPrefix, k[0], EnvPrefix, k[1]))
		}
	}
	if len(issues) > 0 {
		return &ValidationError{Issues: issues}
	}
	return nil
}

// LoadFile is a convenience wrapper around [Load] that opens path
// itself.
func LoadFile(path string, env Env) (*Config, error) {
	f, err := os.Open(path) //nolint:gosec // operator-supplied config path
	if err != nil {
		return nil, fmt.Errorf("config: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	return Load(f, env)
}

// Locate walks the standard search order (CWD → XDG/APPDATA →
// ~/.config) and returns the first config.yaml that exists. Returns
// (path, true) on hit, ("", false) when no candidate was found.
func Locate(env Env) (string, bool) {
	if env == nil {
		env = OSEnv{}
	}
	candidates := []string{}

	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(cwd, ConfigFile))
	}

	switch runtime.GOOS {
	case "windows":
		if v, ok := env.LookupEnv("APPDATA"); ok && v != "" {
			candidates = append(candidates, filepath.Join(v, AppDirName, ConfigFile))
		}
	default:
		if v, ok := env.LookupEnv("XDG_CONFIG_HOME"); ok && v != "" {
			candidates = append(candidates, filepath.Join(v, AppDirName, ConfigFile))
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".config", AppDirName, ConfigFile))
	}

	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, true
		}
	}
	return "", false
}

// stringYAMLKeys is the set of YAML keys whose [Config] field is a
// plain string, built once via reflection over the struct's yaml tags.
// The env overlay must never run the numeric/bool coercion ladder on
// these keys: a password of "007" would otherwise become "7", "True"
// would become "true", and a numeric-looking MQTT_TOPIC would silently
// change the topic layout.
var stringYAMLKeys = sync.OnceValue(func() map[string]struct{} {
	keys := make(map[string]struct{})
	t := reflect.TypeFor[Config]()
	for f := range t.Fields() {
		tag, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if tag == "" || tag == "-" || f.Type.Kind() != reflect.String {
			continue
		}
		keys[tag] = struct{}{}
	}
	return keys
})

// listYAMLKeys is the set of YAML keys whose [Config] field is a list of
// strings. The env overlay splits their values on commas.
var listYAMLKeys = sync.OnceValue(func() map[string]struct{} {
	keys := make(map[string]struct{})
	t := reflect.TypeFor[Config]()
	for f := range t.Fields() {
		if f.Type == reflect.TypeFor[[]string]() {
			tag, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			keys[tag] = struct{}{}
		}
	}
	return keys
})

// applyEnvOverrides walks every KEBA_<KEY>=value pair in env and sets
// raw[KEY] = coerced(value). The raw map is mutated in place. It
// returns the sorted list of KEBA_* env-var names (with prefix) that
// were actually applied, so [Load] can name the culprit when the
// merged config subsequently fails to decode.
//
// Values destined for string-typed Config fields (credentials, topics,
// device name, ...) are stored verbatim, list fields (WEB_ALLOWED_HOSTS,
// ...) split on commas. All other keys go through the
// coercion ladder:
//
//  1. "true"/"false" (case-insensitive, surrounding whitespace ignored) → bool
//  2. parseable as int → int
//  3. parseable as float → float64
//  4. fallback → string
func applyEnvOverrides(raw map[string]any, env Env) []string {
	var applied []string
	for _, kv := range env.Environ() {
		before, after, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		key, val := before, after
		if !strings.HasPrefix(key, EnvPrefix) {
			continue
		}
		cfgKey := strings.ToUpper(key[len(EnvPrefix):])
		if cfgKey == "" {
			continue
		}
		applied = append(applied, key)
		if _, isString := stringYAMLKeys()[cfgKey]; isString {
			raw[cfgKey] = val // string field: keep the raw value untouched
			continue
		}
		if _, isList := listYAMLKeys()[cfgKey]; isList {
			raw[cfgKey] = strings.Split(val, ",") // applyDefaults trims the entries
			continue
		}
		raw[cfgKey] = coerceEnvValue(val)
	}
	sort.Strings(applied)
	return applied
}

// coerceEnvValue applies the bool → int → float → string ladder.
// Exported only via applyEnvOverrides; tested via Load.
//
// The input is trimmed once, up front, before any parse attempt —
// not just for the bool comparison — so an operator-supplied value
// like `KEBA_MODBUS_PORT=" 502"` (stray whitespace from a shell
// export, a systemd EnvironmentFile, ...) still parses as the int 502
// instead of falling through to the string branch, which would only
// surface much later as a cryptic YAML decode error that never
// mentions the offending KEBA_* key.
func coerceEnvValue(s string) any {
	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "true":
		return true
	case "false":
		return false
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return int(i)
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f
	}
	return s
}
