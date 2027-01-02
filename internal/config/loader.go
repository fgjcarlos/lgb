// loader.go — koanf-backed configuration loader.
//
// Provider stack (merge order, later wins):
//  1. confmap defaults       — compiled-in defaults for every field
//  2. file + yaml.Parser()   — user-edited YAML at the --config path
//  3. env (prefix LGB_, _)   — secret + override env vars
//
// CLI overrides (--data-dir, --log-level, --log-format) are applied by
// cmd/lgb/cmd/root.go after Load returns, by mutating *Config fields directly.
//
// Secret convention: fields tagged `secret:"true"` on Config get their runtime
// values from environment variables following LGB_{SECTION_UPPER}_{FIELD_UPPER}.
// See ADR-0002 and MVP-FND-3.1.
package config

import (
	"fmt"
	"os"
	"reflect"
	"strings"

	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

// defaults contains compiled-in default values for every field.
// These are applied first so later providers can selectively override.
var defaults = map[string]interface{}{
	"gateway.logLevel":         "info",
	"gateway.logFormat":        "text",
	"server.httpAddr":          ":8080",
	"server.tlsEnabled":        false,
	"server.shutdownTimeout":   "10s",
	"server.readHeaderTimeout": "5s",
	"server.readTimeout":       "30s",
	"server.writeTimeout":      "60s",
	"server.idleTimeout":       "120s",
	"auth.sessionTTL":          "8h",
	"historian.retentionDays":  90,
	"backup.interval":          "24h",
	"audit.maxSizeMB":          DefaultAuditMaxSizeMB,
	"audit.retentionDays":      365,
	"opcua.allowAnonymous":     true,
	// MQTT/Sparkplug defaults (SPK-CFG-2.1).
	"mqtt.keepAlive":    "30s",
	"mqtt.cleanSession": true,
	// Changes kept on disk during a broker outage (#192).
	"mqtt.queueMaxChanges": 1000000,
	// Change-on-value per consumer (#60): historian keeps one sample per scan.
	"changeOnValue.sparkplug": true,
	"changeOnValue.realtime":  true,
	"changeOnValue.historian": false,
}

// envKeyMap maps uppercase env var suffixes (after stripping LGB_) to
// canonical koanf dot-notation keys (preserving camelCase).
// Generated once from Config struct tags at package init.
var envKeyMap map[string]string

func init() {
	envKeyMap = buildEnvKeyMap(reflect.TypeOf(Config{}), "")
}

// envLookup returns the canonical koanf key for an env-var suffix, or ""
// if no match is found. Looks up the suffix literally first, then tries
// removing underscores one at a time so that env-var names with extra
// separators (e.g. JWT_SECRET spelled out in README/openspec/docs) match
// the canonical key built from camelCase struct tags (e.g. JWTSECRET).
// Fix for #65.
func envLookup(suffix string) string {
	if canonical, ok := envKeyMap[suffix]; ok {
		return canonical
	}
	// Try removing underscores one at a time until a match is found.
	// Bound the loop to len(suffix) iterations — worst case every underscore
	// is removed and we end up with the empty key (which won't match).
	for i := 0; i < len(suffix); i++ {
		if suffix[i] != '_' {
			continue
		}
		candidate := suffix[:i] + suffix[i+1:]
		if canonical, ok := envKeyMap[candidate]; ok {
			return canonical
		}
		// If removing this underscore still doesn't match, recurse one level
		// deeper — but only one level, to keep the bound O(N^2) in the worst
		// case rather than exponential.
		for j := i + 1; j < len(candidate); j++ {
			if candidate[j] != '_' {
				continue
			}
			if canonical, ok := envKeyMap[candidate[:j]+candidate[j+1:]]; ok {
				return canonical
			}
		}
	}
	return ""
}

// buildEnvKeyMap recursively inspects struct tags to build the
// uppercase-env → camelCase-koanf mapping.
func buildEnvKeyMap(t reflect.Type, prefix string) map[string]string {
	m := make(map[string]string)
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		koanfKey := f.Tag.Get("koanf")
		if koanfKey == "" || koanfKey == "-" {
			continue
		}
		fullKey := koanfKey
		if prefix != "" {
			fullKey = prefix + "." + koanfKey
		}
		envSuffix := strings.ToUpper(strings.ReplaceAll(fullKey, ".", "_"))
		m[envSuffix] = fullKey

		// Recurse into nested structs (not slices).
		ft := f.Type
		if ft.Kind() == reflect.Struct {
			for k, v := range buildEnvKeyMap(ft, fullKey) {
				m[k] = v
			}
		}
	}
	return m
}

// Load reads the YAML at path, overlays LGB_* env vars, applies defaults,
// and returns a fully populated *Config.
//
// On failure it returns an error wrapping one of:
//   - ErrConfigMissing    — file not found
//   - ErrConfigPermission — file not readable
//
// Note: Load does NOT call Validate, so that lgb config validate can inspect a
// config with violations. lgb server validates it before starting (#168).
func Load(path string) (*Config, error) {
	k := koanf.New(".")

	// Layer 1: compiled-in defaults via confmap provider.
	if err := k.Load(confmap.Provider(defaults, "."), nil); err != nil {
		return nil, fmt.Errorf("config: loading defaults: %w", err)
	}

	// Layer 2: YAML file.
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, fmt.Errorf("config: file not found %q: %w", path, ErrConfigMissing)
	}
	fp := file.Provider(path)
	if err := k.Load(fp, yaml.Parser()); err != nil {
		// Distinguish permission errors from parse errors.
		if os.IsPermission(err) {
			return nil, fmt.Errorf("config: reading %q: %w", path, ErrConfigPermission)
		}
		return nil, fmt.Errorf("config: parsing %q: %w", path, err)
	}

	// Layer 3: env vars with LGB_ prefix.
	// The callback maps LGB_{SUFFIX} to the canonical camelCase koanf key
	// using the pre-built envKeyMap (generated from struct tags at init).
	// e.g. LGB_GATEWAY_LOGLEVEL → gateway.logLevel (preserving camelCase).
	envProvider := env.Provider("LGB_", ".", func(s string) string {
		// s is the full env-var name (e.g. LGB_AUTH_JWT_SECRET). Strip the
		// LGB_ prefix and look up the canonical koanf key. The doc-oficial
		// spelling LGB_AUTH_JWT_SECRET has an extra underscore inside the
		// camelCase word jwtSecret, so envLookup also tries removing
		// underscores one at a time before falling through (#65).
		suffix := strings.TrimPrefix(s, "LGB_")
		if canonical := envLookup(suffix); canonical != "" {
			return canonical
		}
		// Fallback: lowercase with dots (handles unknown/future fields).
		parts := strings.SplitN(suffix, "_", 2)
		if len(parts) != 2 {
			return strings.ToLower(suffix)
		}
		return strings.ToLower(parts[0]) + "." + strings.ToLower(parts[1])
	})
	if err := k.Load(envProvider, nil); err != nil {
		return nil, fmt.Errorf("config: loading env vars: %w", err)
	}

	// Unmarshal into typed struct.
	var cfg Config
	if err := k.Unmarshal("", &cfg); err != nil {
		return nil, fmt.Errorf("config: unmarshalling: %w", err)
	}

	// LGB_SERVER_ALLOWEDORIGINS — koanf env provider delivers this as a single
	// string because env vars are untyped. We comma-split it manually and assign
	// to cfg.Server.AllowedOrigins so callers get a proper []string. (R71-2)
	if raw := os.Getenv("LGB_SERVER_ALLOWEDORIGINS"); raw != "" {
		cfg.Server.AllowedOrigins = splitEnvList(raw)
	}
	// LGB_SERVER_TRUSTEDPROXIES — same comma-split treatment (#137).
	if raw := os.Getenv("LGB_SERVER_TRUSTEDPROXIES"); raw != "" {
		cfg.Server.TrustedProxies = splitEnvList(raw)
	}

	// Apply per-PLC defaults for fields that koanf confmap cannot set on slice elements.
	// Per design §7 and tasks risk note: koanf confmap defaults do not propagate into
	// slice entries, so we apply them post-unmarshal.
	applyPLCDefaults(&cfg)

	return &cfg, nil
}

// applyPLCDefaults sets the defaults of optional PLC fields that were left
// empty. koanf cannot seed the elements of a slice (PLC-CFG-1.1).
func applyPLCDefaults(cfg *Config) {
	for i := range cfg.PLCs {
		if cfg.PLCs[i].SocketTimeout == "" {
			cfg.PLCs[i].SocketTimeout = "5s"
		}
		if cfg.PLCs[i].ScanRate == "" {
			cfg.PLCs[i].ScanRate = "1s"
		}
	}
}

// splitEnvList comma-splits a list-valued env var, dropping blank entries.
func splitEnvList(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}
