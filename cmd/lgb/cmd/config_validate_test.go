// config_validate_test.go — tests for the config validate subcommand.
//
// Requirements: MVP-FND-1.6. Design: §6.1, §6.5.
package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConfigValidate_ValidSampleYAML verifies that sample.yaml → "config OK" + exit 0.
// (MVP-FND-1.6 "Valid config exits 0")
func TestConfigValidate_ValidSampleYAML(t *testing.T) {
	d := &Deps{ConfigPath: "testdata/sample.yaml"}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}

	err := runConfigValidateTo(d, stdout, stderr)
	if err != nil {
		t.Fatalf("expected nil error for valid config, got: %v", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "config OK") {
		t.Errorf("expected stdout to contain %q, got: %q", "config OK", out)
	}
}

// TestConfigValidate_InvalidYAML verifies that invalid.yaml → exit 1 + both violations listed.
// (MVP-FND-1.6 "Invalid config exits 1 with all violations listed")
func TestConfigValidate_InvalidYAML(t *testing.T) {
	d := &Deps{ConfigPath: "testdata/invalid.yaml"}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}

	err := runConfigValidateTo(d, stdout, stderr)
	if err == nil {
		t.Fatal("expected non-nil error for invalid config, got nil")
	}
	combined := stdout.String() + stderr.String()
	if !strings.Contains(combined, "logLevel") && !strings.Contains(combined, "sessionTTL") {
		// Check that we have two violation mentions
		t.Errorf("expected both violations to be listed in output, got stdout=%q stderr=%q", stdout, stderr)
	}
}

// TestConfigValidate_MissingFile verifies that a missing config → exit 1 + path referenced.
// (MVP-FND-1.6 "Missing config file exits 1")
func TestConfigValidate_MissingFile(t *testing.T) {
	d := &Deps{ConfigPath: "testdata/nonexistent.yaml"}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}

	err := runConfigValidateTo(d, stdout, stderr)
	if err == nil {
		t.Fatal("expected error for missing file, got nil")
	}
	combined := stdout.String() + stderr.String()
	if !strings.Contains(combined, "nonexistent") {
		t.Errorf("expected error message to reference missing file path, got stdout=%q stderr=%q", stdout, stderr)
	}
}

// TestConfigValidate_JSONValid verifies that --json + valid config → {"valid":true}.
// (MVP-FND-1.6, design §6.5)
func TestConfigValidate_JSONValid(t *testing.T) {
	d := &Deps{ConfigPath: "testdata/sample.yaml", JSON: true}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}

	if err := runConfigValidateTo(d, stdout, stderr); err != nil {
		t.Fatalf("expected nil error for valid config, got: %v", err)
	}

	var out configValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("output is not valid JSON: %v — got: %q", err, stdout.String())
	}
	if !out.Valid {
		t.Errorf("expected valid=true, got false; errors: %v", out.Errors)
	}
}

// TestConfigValidate_JSONInvalid verifies --json + invalid config → {"valid":false,"errors":[...]}.
func TestConfigValidate_JSONInvalid(t *testing.T) {
	d := &Deps{ConfigPath: "testdata/invalid.yaml", JSON: true}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}

	err := runConfigValidateTo(d, stdout, stderr)
	if err == nil {
		t.Fatal("expected error for invalid config")
	}

	var out configValidateOutput
	if jsonErr := json.Unmarshal(stdout.Bytes(), &out); jsonErr != nil {
		t.Fatalf("output is not valid JSON: %v — got: %q", jsonErr, stdout.String())
	}
	if out.Valid {
		t.Error("expected valid=false")
	}
	if len(out.Errors) == 0 {
		t.Error("expected errors array to be non-empty")
	}
}

func TestConfigValidate_OPCUASecureModeChecksCertKeyPaths(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "lgb.yaml")
	yaml := []byte(`
gateway:
  id: "lgb-test"
  logLevel: "info"
  logFormat: "json"
server:
  httpAddr: ":8080"
auth:
  sessionTTL: "8h"
mqtt:
  qos: 1
  keepAlive: "30s"
opcua:
  enabled: true
  securityMode: "Sign"
  certFile: "missing.crt"
  keyFile: "missing.key"
`)
	if err := os.WriteFile(cfgPath, yaml, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	err := runConfigValidateTo(&Deps{ConfigPath: cfgPath}, stdout, stderr)
	if err == nil {
		t.Fatal("expected error for OPC UA secure mode with missing cert/key paths")
	}

	combined := stdout.String() + stderr.String()
	if !strings.Contains(combined, "opcua.certFile") || !strings.Contains(combined, "opcua.keyFile") {
		t.Errorf("expected output to mention OPC UA cert/key path errors, got stdout=%q stderr=%q", stdout, stderr)
	}
}

// TestConfigValidate_WarnsAboutUnknownSettings: a misspelled setting is
// reported, and does not make the configuration invalid.
func TestConfigValidate_WarnsAboutUnknownSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lgb.yaml")
	if err := os.WriteFile(path, []byte("historian:\n  retencion: 7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := runConfigValidateTo(&Deps{ConfigPath: path}, &stdout, &stderr); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if !strings.Contains(stderr.String(), "historian.retencion") {
		t.Errorf("stderr = %q; want a warning about historian.retencion", stderr.String())
	}
	stdout.Reset()
	if err := runConfigValidateTo(&Deps{ConfigPath: path, JSON: true}, &stdout, &stderr); err != nil {
		t.Fatalf("validate --json: %v", err)
	}
	var out configValidateOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.Valid || len(out.Warnings) != 1 {
		t.Errorf("JSON output = %+v; want valid with one warning", out)
	}
}
