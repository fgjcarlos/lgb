// Package config provides the typed configuration schema, loader, validator
// and secret redaction for the LGB gateway.
//
// # Secret Convention
//
// Fields tagged with `secret:"true"` contain sensitive values that MUST NOT
// appear in logs. The canonical source for these values is environment
// variables following the pattern LGB_{SECTION_UPPER}_{FIELD_UPPER}:
//
//   - auth.jwtSecret  → LGB_AUTH_JWTSECRET
//   - server.metricsToken → LGB_SERVER_METRICSTOKEN
//   - mqtt.password   → LGB_MQTT_PASSWORD
//   - mqtt.passwordFile → LGB_MQTT_PASSWORDFILE
//
// mqtt.passwordFile names a file whose contents (trailing newline trimmed) are
// used as the broker password; it is mutually exclusive with mqtt.password.
//
// Use (*Config).Redacted() when logging config objects. Per MVP-FND-3.1 and ADR-0002.
//
// Requirements: MVP-FND-2.1–2.6, MVP-FND-3.1, MVP-FND-3.2. Design: §4.1, §5.1–5.4.
package config

import (
	"net/netip"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	errs "github.com/fgjcarlos/lgb/internal/errors"
)

// Re-export sentinels for ergonomic local use (design §8, decision #9).
var (
	ErrConfigInvalid    = errs.ErrConfigInvalid
	ErrConfigMissing    = errs.ErrConfigMissing
	ErrConfigPermission = errs.ErrConfigPermission
)

// Config is the canonical typed view of lgb.yaml.
// It is the single source of truth for all configuration field names and types.
// Per MVP-FND-2.6, callers MUST NOT access koanf internals directly.
type Config struct {
	Gateway   GatewaySection   `koanf:"gateway"`
	Server    ServerSection    `koanf:"server"`
	Auth      AuthSection      `koanf:"auth"`
	MQTT      MQTTSection      `koanf:"mqtt"`
	Historian HistorianSection `koanf:"historian"`
	Backup    BackupSection    `koanf:"backup"`
	OPCUA     OPCUASection     `koanf:"opcua"`
	PLCs      []PLC            `koanf:"plcs"`
	Audit     AuditSection     `koanf:"audit"`

	ChangeOnValue ChangeOnValueSection `koanf:"changeOnValue"`
}

// OPCUASection holds OPC UA server settings.
type OPCUASection struct {
	Enabled      bool   `koanf:"enabled"`
	Host         string `koanf:"host"`
	Port         int    `koanf:"port"`
	SecurityMode string `koanf:"securityMode"`
	CertFile     string `koanf:"certFile"`
	KeyFile      string `koanf:"keyFile"`
	// AllowAnonymous lets clients in without credentials. The loader defaults
	// it to true, so that existing installations keep working.
	AllowAnonymous bool `koanf:"allowAnonymous"`
}

// DefaultAuditMaxSizeMB applies when audit.maxSizeMB is absent or 0.
const DefaultAuditMaxSizeMB = 10

const maxAuditSizeMB = 1024

// AuditSection holds the rotation and retention of the audit trail (#197).
type AuditSection struct {
	// MaxSizeMB is the size at which the audit file is rotated.
	MaxSizeMB int `koanf:"maxSizeMB"`
	// RetentionDays is the minimum time rotated events are kept; 0 keeps them forever.
	RetentionDays int `koanf:"retentionDays"`
}

// GatewaySection holds gateway-level settings.
type GatewaySection struct {
	LogLevel  string `koanf:"logLevel"`
	LogFormat string `koanf:"logFormat"`
	DataDir   string `koanf:"dataDir"`
}

// ServerSection holds HTTP server settings.
type ServerSection struct {
	HTTPAddr   string `koanf:"httpAddr"`
	TLSEnabled bool   `koanf:"tlsEnabled"`
	// TLSCertFile and TLSKeyFile are the paths to the TLS certificate and private
	// key files. Both must be non-empty when TLSEnabled is true (R72-1 fail-fast
	// gate). When TLSEnabled is false, these fields are ignored.
	// Set via LGB_SERVER_TLSCERTFILE and LGB_SERVER_TLSKEYFILE or the YAML fields.
	TLSCertFile     string `koanf:"tlsCertFile"`
	TLSKeyFile      string `koanf:"tlsKeyFile"`
	ShutdownTimeout string `koanf:"shutdownTimeout"`
	// AllowedOrigins is the list of origins permitted to upgrade WebSocket
	// connections. When nil or empty the server allows same-origin only
	// (coder/websocket default). Set via LGB_SERVER_ALLOWEDORIGINS
	// (comma-separated) or the server.allowedOrigins YAML field.
	// R71-2: origin enforcement.
	AllowedOrigins []string `koanf:"allowedOrigins"`
	// TrustedProxies lists the CIDRs of reverse proxies whose X-Forwarded-For /
	// Forwarded headers are believed when resolving the client IP for the login
	// rate limit and audit events (#137). Empty (default) trusts nobody: the
	// TCP peer address is used and forwarding headers are ignored. Set via
	// LGB_SERVER_TRUSTEDPROXIES (comma-separated) or server.trustedProxies.
	TrustedProxies []string `koanf:"trustedProxies"`

	// HTTP server timeouts (R75-1). Duration strings following Go time.ParseDuration
	// format (e.g. "5s", "30s"). Empty string uses the compiled-in default.
	// Defaults (applied in loader.go): ReadHeaderTimeout=5s, ReadTimeout=30s,
	// WriteTimeout=60s, IdleTimeout=120s.
	ReadHeaderTimeout string `koanf:"readHeaderTimeout"`
	ReadTimeout       string `koanf:"readTimeout"`
	WriteTimeout      string `koanf:"writeTimeout"`
	IdleTimeout       string `koanf:"idleTimeout"`

	// MetricsToken is the bearer token a Prometheus scraper sends to /metrics.
	// Empty keeps the endpoint closed. Set via LGB_SERVER_METRICSTOKEN.
	MetricsToken string `koanf:"metricsToken" secret:"true"`
}

// AuthSection holds authentication settings.
type AuthSection struct {
	JwtSecret  string `koanf:"jwtSecret"  secret:"true"`
	SessionTTL string `koanf:"sessionTTL"`
}

// MQTTSection holds MQTT broker and Sparkplug B settings.
type MQTTSection struct {
	// BrokerURL selects the transport: tcp:// or mqtt:// are plaintext;
	// mqtts://, ssl://, tls://, tcps://, mqtt+ssl:// and wss:// use TLS.
	BrokerURL string `koanf:"brokerURL"`
	ClientID  string `koanf:"clientID"`
	Username  string `koanf:"username"`
	// Password and PasswordFile are mutually exclusive (issue #73).
	Password     string `koanf:"password"     secret:"true"`
	PasswordFile string `koanf:"passwordFile" secret:"true"`
	// TLS settings require a TLS BrokerURL scheme. TLSCACert is a PEM bundle
	// that replaces the system roots; TLSCertFile and TLSKeyFile form an
	// optional client certificate and must be set together.
	// TLSInsecureSkipVerify disables broker certificate checks (testing only).
	TLSCACert             string `koanf:"tlsCACert"`
	TLSCertFile           string `koanf:"tlsCertFile"`
	TLSKeyFile            string `koanf:"tlsKeyFile"`
	TLSInsecureSkipVerify bool   `koanf:"tlsInsecureSkipVerify"`
	GroupID               string `koanf:"groupID"`
	EdgeNodeID            string `koanf:"edgeNodeID"`
	KeepAlive             string `koanf:"keepAlive"`
	CleanSession          bool   `koanf:"cleanSession"`
	// QueueMaxChanges bounds the tag changes kept on disk while the broker is
	// unreachable (#192); 0 turns the queue off.
	QueueMaxChanges int `koanf:"queueMaxChanges"`
}

// MaxRetentionDays bounds every historian retention setting (100 years);
// larger values overflow time.Duration when converted to a cutoff (#85).
const MaxRetentionDays = 36500

// HistorianSection holds historian/SQLite settings.
type HistorianSection struct {
	// RetentionDays is the global default; PLC and tag retentionDays override it (#85).
	RetentionDays int `koanf:"retentionDays"`
}

// BackupSection holds backup/restic settings.
type BackupSection struct {
	Repos    []BackupRepo `koanf:"repos"`
	Interval string       `koanf:"interval"`
}

// BackupRepo holds a single restic repository configuration.
type BackupRepo struct {
	URL       string          `koanf:"url"`
	Password  string          `koanf:"password" secret:"true"`
	Retention RetentionPolicy `koanf:"retention"`
}

// RetentionPolicy maps to `restic forget --keep-* [--prune]`, applied after each
// backup of the repo. All-zero keep values disable it.
type RetentionPolicy struct {
	KeepHourly  int  `koanf:"keepHourly"`
	KeepDaily   int  `koanf:"keepDaily"`
	KeepWeekly  int  `koanf:"keepWeekly"`
	KeepMonthly int  `koanf:"keepMonthly"`
	Prune       bool `koanf:"prune"`
}

// PLC holds CIP/gologix PLC settings.
type PLC struct {
	Name          string   `koanf:"name"`
	Address       string   `koanf:"address"`
	Slot          int      `koanf:"slot"`
	SocketTimeout string   `koanf:"socketTimeout"`
	ScanRate      string   `koanf:"scanRate"`
	Path          string   `koanf:"path"`
	Tags          []TagDef `koanf:"tags"`
	// RetentionDays is the historian retention default for this PLC's tags;
	// 0 inherits historian.retentionDays (#85).
	RetentionDays int `koanf:"retentionDays"`
}

// TagDef maps a PLC tag to a Sparkplug B metric.
type TagDef struct {
	Name         string   `koanf:"name"`
	Type         string   `koanf:"type"`
	Writable     bool     `koanf:"writable"`            // PCS-CFG-5.1 — engineering master switch for writes
	DCMDEnabled  bool     `koanf:"dcmd_enabled"`        // PCS-CFG-5.2 — per-tag DCMD opt-in; false by default
	OPCUAEnabled bool     `koanf:"opcua_write_enabled"` // PCS-CFG-5.3 — per-tag OPC UA opt-in; false by default
	Deadband     Deadband `koanf:"deadband"`            // change-on-value deadband (#60); zero = any change
	// RetentionDays overrides the PLC and global historian retention for this
	// tag; 0 inherits (#85).
	RetentionDays int `koanf:"retentionDays"`
}

// Deadband is the optional change-on-value deadband of a numeric tag (#60).
// An update reaches a COV-enabled consumer only when it differs from the last
// value delivered to that consumer by more than max(Absolute,
// Percent/100 * |last|). Zero values disable the corresponding check.
type Deadband struct {
	Absolute float64 `koanf:"absolute"`
	Percent  float64 `koanf:"percent"`
}

// ChangeOnValueSection enables change-on-value filtering per consumer (#60).
// Each enabled consumer keeps its own filter, so one consumer never affects
// what another receives.
//
// The optional <consumer>Heartbeat (#122) is a Go duration: when set, that
// consumer also receives an unchanged value if nothing was delivered for the
// tag within the interval. Empty (the default) disables it.
type ChangeOnValueSection struct {
	Sparkplug bool `koanf:"sparkplug"` // DDATA only on change; default true
	Realtime  bool `koanf:"realtime"`  // WebSocket tag feed only on change; default true
	Historian bool `koanf:"historian"` // historian samples only on change; default false

	SparkplugHeartbeat string `koanf:"sparkplugHeartbeat"`
	RealtimeHeartbeat  string `koanf:"realtimeHeartbeat"`
	HistorianHeartbeat string `koanf:"historianHeartbeat"`
}

// HeartbeatInterval parses a validated changeOnValue heartbeat; empty (disabled)
// or invalid yields 0.
func HeartbeatInterval(s string) time.Duration {
	d, _ := time.ParseDuration(s)
	return max(d, 0)
}

// minMetricsTokenLen rules out guessable tokens: /metrics has no rate limit.
const minMetricsTokenLen = 16

// Validate checks the loaded config against schema constraints.
//
// It uses errors.Join so ALL violations are reported at once (MVP-FND-2.3).
// Each violation wraps ErrConfigInvalid so errors.Is works on the result.
func (c *Config) Validate() error {
	var violations []error

	// gateway.logLevel must be one of debug|info|warn|error.
	switch c.Gateway.LogLevel {
	case "debug", "info", "warn", "error":
		// valid
	default:
		violations = append(violations, errorf("gateway.logLevel: %q is not one of debug|info|warn|error: %w", c.Gateway.LogLevel, ErrConfigInvalid))
	}

	// gateway.logFormat must be one of text|json.
	switch c.Gateway.LogFormat {
	case "text", "json":
		// valid
	default:
		violations = append(violations, errorf("gateway.logFormat: %q is not one of text|json: %w", c.Gateway.LogFormat, ErrConfigInvalid))
	}

	// server.httpAddr must be non-empty.
	if c.Server.HTTPAddr == "" {
		violations = append(violations, errorf("server.httpAddr: must not be empty: %w", ErrConfigInvalid))
	}

	// server: TLS fail-fast gate (R72-1) — when TLSEnabled, both cert+key must be set.
	if c.Server.TLSEnabled {
		if c.Server.TLSCertFile == "" {
			violations = append(violations, errorf("server.tlsCertFile: must not be empty when server.tlsEnabled is true: %w", ErrConfigInvalid))
		}
		if c.Server.TLSKeyFile == "" {
			violations = append(violations, errorf("server.tlsKeyFile: must not be empty when server.tlsEnabled is true: %w", ErrConfigInvalid))
		}
	}

	// server.allowedOrigins: each entry must be a non-empty string (R71-2).
	for i, origin := range c.Server.AllowedOrigins {
		if origin == "" {
			violations = append(violations, errorf("server.allowedOrigins[%d]: entry must not be empty: %w", i, ErrConfigInvalid))
		}
	}

	// server.trustedProxies: each entry must be a CIDR (#137).
	for i, cidr := range c.Server.TrustedProxies {
		if _, err := netip.ParsePrefix(cidr); err != nil {
			violations = append(violations, errorf("server.trustedProxies[%d]: %q is not a valid CIDR (e.g. 10.0.0.0/8): %w", i, cidr, ErrConfigInvalid))
		}
	}

	if c.OPCUA.Enabled {
		switch c.OPCUA.SecurityMode {
		case "None":
			// Explicit opt-in to an insecure endpoint.
		case "Sign", "SignAndEncrypt":
			if c.OPCUA.CertFile == "" {
				violations = append(violations, errorf("opcua.certFile: must not be empty when opcua.securityMode is %q: %w", c.OPCUA.SecurityMode, ErrConfigInvalid))
			} else if err := requireReadableFile(c.OPCUA.CertFile); err != nil {
				violations = append(violations, errorf("opcua.certFile: %s: %w", err, ErrConfigInvalid))
			}
			if c.OPCUA.KeyFile == "" {
				violations = append(violations, errorf("opcua.keyFile: must not be empty when opcua.securityMode is %q: %w", c.OPCUA.SecurityMode, ErrConfigInvalid))
			} else if err := requireReadableFile(c.OPCUA.KeyFile); err != nil {
				violations = append(violations, errorf("opcua.keyFile: %s: %w", err, ErrConfigInvalid))
			}
		default:
			violations = append(violations, errorf("opcua.securityMode: %q is not one of None|Sign|SignAndEncrypt: %w", c.OPCUA.SecurityMode, ErrConfigInvalid))
		}
		// Passwords are only accepted encrypted, so anything less would lock everyone out.
		if !c.OPCUA.AllowAnonymous && c.OPCUA.SecurityMode != "SignAndEncrypt" {
			violations = append(violations, errorf("opcua.allowAnonymous: false requires opcua.securityMode SignAndEncrypt, got %q: %w", c.OPCUA.SecurityMode, ErrConfigInvalid))
		}
	}

	if n := len(c.Server.MetricsToken); n > 0 && n < minMetricsTokenLen {
		violations = append(violations, errorf("server.metricsToken: must have at least %d characters, got %d: %w", minMetricsTokenLen, n, ErrConfigInvalid))
	}

	// server timeout fields: when non-empty, must parse as positive Go durations (R75-1).
	for _, td := range []struct{ name, val string }{
		{"ReadHeaderTimeout", c.Server.ReadHeaderTimeout},
		{"ReadTimeout", c.Server.ReadTimeout},
		{"WriteTimeout", c.Server.WriteTimeout},
		{"IdleTimeout", c.Server.IdleTimeout},
	} {
		if td.val != "" {
			if d, err := time.ParseDuration(td.val); err != nil {
				violations = append(violations, errorf("server.%s: %q is not a valid Go duration: %w", td.name, td.val, ErrConfigInvalid))
			} else if d <= 0 {
				violations = append(violations, errorf("server.%s: must be positive, got %q: %w", td.name, td.val, ErrConfigInvalid))
			}
		}
	}

	// auth.sessionTTL must be a valid Go duration string when non-empty.
	if c.Auth.SessionTTL != "" {
		if _, err := time.ParseDuration(c.Auth.SessionTTL); err != nil {
			violations = append(violations, errorf("auth.sessionTTL: %q is not a valid Go duration: %w", c.Auth.SessionTTL, ErrConfigInvalid))
		}
	}

	// historian.retentionDays must be positive when non-zero.
	if c.Historian.RetentionDays < 0 {
		violations = append(violations, errorf("historian.retentionDays: must be a positive integer, got %d: %w", c.Historian.RetentionDays, ErrConfigInvalid))
	} else if c.Historian.RetentionDays > MaxRetentionDays {
		violations = append(violations, errorf("historian.retentionDays: must be at most %d, got %d: %w", MaxRetentionDays, c.Historian.RetentionDays, ErrConfigInvalid))
	}

	// 0 is what a config built without Load has: it means the default size.
	if n := c.Audit.MaxSizeMB; n < 0 || n > maxAuditSizeMB {
		violations = append(violations, errorf("audit.maxSizeMB: must be between 1 and %d, got %d: %w", maxAuditSizeMB, n, ErrConfigInvalid))
	}
	if n := c.Audit.RetentionDays; n < 0 || n > MaxRetentionDays {
		violations = append(violations, errorf("audit.retentionDays: must be between 0 and %d, got %d: %w", MaxRetentionDays, n, ErrConfigInvalid))
	}

	// backup.interval must be a valid positive duration when repos are configured.
	if c.Backup.Interval != "" {
		if d, err := time.ParseDuration(c.Backup.Interval); err != nil {
			violations = append(violations, errorf("backup.interval: %q is not a valid Go duration: %w", c.Backup.Interval, ErrConfigInvalid))
		} else if d <= 0 {
			violations = append(violations, errorf("backup.interval: must be positive, got %q: %w", c.Backup.Interval, ErrConfigInvalid))
		}
	}

	// changeOnValue.<consumer>Heartbeat must be a positive duration when set (#122).
	for _, hb := range []struct{ field, val string }{
		{"sparkplugHeartbeat", c.ChangeOnValue.SparkplugHeartbeat},
		{"realtimeHeartbeat", c.ChangeOnValue.RealtimeHeartbeat},
		{"historianHeartbeat", c.ChangeOnValue.HistorianHeartbeat},
	} {
		if hb.val == "" {
			continue
		}
		if d, err := time.ParseDuration(hb.val); err != nil {
			violations = append(violations, errorf("changeOnValue.%s: %q is not a valid Go duration: %w", hb.field, hb.val, ErrConfigInvalid))
		} else if d <= 0 {
			violations = append(violations, errorf("changeOnValue.%s: must be positive, got %q: %w", hb.field, hb.val, ErrConfigInvalid))
		}
	}

	// backup.repos entries must have non-empty URL.
	for i, repo := range c.Backup.Repos {
		if repo.URL == "" {
			violations = append(violations, errorf("backup.repos[%d].url: must not be empty: %w", i, ErrConfigInvalid))
		}
		r := repo.Retention
		anyKeep := false
		for _, k := range []struct {
			name string
			n    int
		}{{"keepHourly", r.KeepHourly}, {"keepDaily", r.KeepDaily}, {"keepWeekly", r.KeepWeekly}, {"keepMonthly", r.KeepMonthly}} {
			if k.n < 0 {
				violations = append(violations, errorf("backup.repos[%d].retention.%s: must not be negative, got %d: %w", i, k.name, k.n, ErrConfigInvalid))
			}
			anyKeep = anyKeep || k.n > 0
		}
		if r.Prune && !anyKeep {
			violations = append(violations, errorf("backup.repos[%d].retention.prune: requires at least one keep* value greater than zero: %w", i, ErrConfigInvalid))
		}
	}

	// Validate each PLC entry (PLC-CFG-1.2 through PLC-CFG-1.6).
	// ValidatePLC holds the per-entry rules; we re-prefix each constituent
	// violation with the slice index so messages remain plcs[i].field: ...
	for i, plc := range c.PLCs {
		violations = append(violations, prefixPLCViolations(i, ValidatePLC(plc))...)
	}

	// MQTT/Sparkplug validation (SPK-CFG-2.2 through SPK-CFG-2.4).
	if c.MQTT.KeepAlive != "" {
		if d, err := time.ParseDuration(c.MQTT.KeepAlive); err != nil {
			violations = append(violations, errorf("mqtt.keepAlive: %q is not a valid Go duration: %w", c.MQTT.KeepAlive, ErrConfigInvalid))
		} else if d <= 0 {
			violations = append(violations, errorf("mqtt.keepAlive: must be positive, got %q: %w", c.MQTT.KeepAlive, ErrConfigInvalid))
		}
	}
	if c.MQTT.BrokerURL != "" {
		if c.MQTT.GroupID == "" {
			violations = append(violations, errorf("mqtt.groupID: must not be empty when mqtt.brokerURL is set: %w", ErrConfigInvalid))
		}
		if c.MQTT.EdgeNodeID == "" {
			violations = append(violations, errorf("mqtt.edgeNodeID: must not be empty when mqtt.brokerURL is set: %w", ErrConfigInvalid))
		}
	}
	if n := c.MQTT.QueueMaxChanges; n < 0 {
		violations = append(violations, errorf("mqtt.queueMaxChanges: must be 0 (no queue) or more, got %d: %w", n, ErrConfigInvalid))
	}
	violations = append(violations, validateMQTTSecurity(c.MQTT)...)

	return errs.Join(violations...)
}

// validateMQTTSecurity checks credential and TLS settings (issue #73).
func validateMQTTSecurity(m MQTTSection) []error {
	var violations []error
	if m.PasswordFile != "" {
		if m.Password != "" {
			violations = append(violations, errorf("mqtt.passwordFile: mutually exclusive with mqtt.password: %w", ErrConfigInvalid))
		}
		if err := requireReadableFile(m.PasswordFile); err != nil {
			violations = append(violations, errorf("mqtt.passwordFile: not readable: %v: %w", err, ErrConfigInvalid))
		}
	}
	files := []struct{ key, path string }{
		{"mqtt.tlsCACert", m.TLSCACert},
		{"mqtt.tlsCertFile", m.TLSCertFile},
		{"mqtt.tlsKeyFile", m.TLSKeyFile},
	}
	for _, f := range files {
		if f.path == "" {
			continue
		}
		if err := requireReadableFile(f.path); err != nil {
			violations = append(violations, errorf("%s: not readable: %v: %w", f.key, err, ErrConfigInvalid))
		}
	}
	if m.TLSCertFile != "" && m.TLSKeyFile == "" {
		violations = append(violations, errorf("mqtt.tlsKeyFile: required when mqtt.tlsCertFile is set: %w", ErrConfigInvalid))
	}
	if m.TLSKeyFile != "" && m.TLSCertFile == "" {
		violations = append(violations, errorf("mqtt.tlsCertFile: required when mqtt.tlsKeyFile is set: %w", ErrConfigInvalid))
	}
	tlsSet := m.TLSCACert != "" || m.TLSCertFile != "" || m.TLSKeyFile != "" || m.TLSInsecureSkipVerify
	if tlsSet && m.BrokerURL != "" && !isTLSBrokerURL(m.BrokerURL) {
		// Only the scheme is echoed, never the URL: it may embed user:pass.
		got := "no scheme"
		if scheme, _, ok := strings.Cut(m.BrokerURL, "://"); ok && isSchemeToken(scheme) {
			got = strconv.Quote(scheme + "://")
		}
		violations = append(violations, errorf("mqtt.brokerURL: TLS settings require a TLS scheme (mqtts://, ssl://, ...), got %s: %w", got, ErrConfigInvalid))
	}
	return violations
}

// isSchemeToken reports whether s is a valid URL scheme (RFC 3986 §3.1), so
// that userinfo before a later "://" is never mistaken for one.
func isSchemeToken(s string) bool {
	for i, r := range s {
		letter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		later := (r >= '0' && r <= '9') || r == '+' || r == '-' || r == '.'
		if !letter && (i == 0 || !later) {
			return false
		}
	}
	return s != ""
}

// isTLSBrokerURL mirrors mqtt.IsTLSScheme; config must not import the client.
func isTLSBrokerURL(brokerURL string) bool {
	scheme, _, ok := strings.Cut(brokerURL, "://")
	if !ok {
		return false
	}
	switch strings.ToLower(scheme) {
	case "ssl", "tls", "mqtts", "mqtt+ssl", "tcps", "wss":
		return true
	}
	return false
}

func requireReadableFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return errorf("%q is a directory", path)
	}
	return nil
}

var sparkplugScalarTypes = map[string]bool{
	"Boolean": true, "Int8": true, "Int16": true, "Int32": true, "Int64": true,
	"UInt8": true, "UInt16": true, "UInt32": true, "UInt64": true,
	"Float": true, "Double": true, "String": true,
}

var numericTagTypes = map[string]bool{
	"Int8": true, "Int16": true, "Int32": true, "Int64": true,
	"UInt8": true, "UInt16": true, "UInt32": true, "UInt64": true,
	"Float": true, "Double": true,
}

func validSparkplugType(t string) bool {
	return sparkplugScalarTypes[t]
}

// Redacted returns a deep copy of the config where every field tagged
// `secret:"true"` is replaced with the literal "[redacted]".
//
// Use this method whenever logging or displaying the config to prevent secret
// leakage (MVP-FND-3.2, design §5.4).
func (c *Config) Redacted() *Config {
	copy := *c
	redactStructFields(reflect.ValueOf(&copy))
	return &copy
}

// redactStructFields recursively replaces string fields tagged `secret:"true"`
// with "[redacted]" using reflection.
func redactStructFields(v reflect.Value) {
	// Dereference pointers.
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}

	switch v.Kind() {
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			field := v.Field(i)
			ft := t.Field(i)
			if ft.Tag.Get("secret") == "true" && field.Kind() == reflect.String && field.CanSet() {
				field.SetString("[redacted]")
			} else {
				redactStructFields(field)
			}
		}
	case reflect.Slice:
		if v.IsNil() {
			return
		}
		// The struct copy shares its slices with the original: redact a clone.
		clone := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		reflect.Copy(clone, v)
		v.Set(clone)
		for i := 0; i < v.Len(); i++ {
			redactStructFields(v.Index(i))
		}
	}
}
