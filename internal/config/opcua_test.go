package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fgjcarlos/lgb/internal/config"
)

func TestValidate_OPCUAAllowAnonymousNeedsSignAndEncrypt(t *testing.T) {
	// Validate only checks that the certificate and key files can be read.
	placeholder := filepath.Join(t.TempDir(), "placeholder")
	if err := os.WriteFile(placeholder, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode               string
		enabled, anonymous bool
		violation          bool
	}{
		{mode: "None", enabled: true, violation: true},
		{mode: "Sign", enabled: true, violation: true},
		{mode: "SignAndEncrypt", enabled: true},
		{mode: "None", enabled: true, anonymous: true},
		{mode: "None"}, // only when OPC UA is enabled
	} {
		cfg := validConfig(t)
		cfg.OPCUA = config.OPCUASection{
			Enabled: tc.enabled, SecurityMode: tc.mode, AllowAnonymous: tc.anonymous,
			CertFile: placeholder, KeyFile: placeholder,
		}
		err := cfg.Validate()
		if !tc.violation {
			if err != nil {
				t.Errorf("%+v: %v", tc, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "opcua.allowAnonymous") || !strings.Contains(err.Error(), "opcua.securityMode") {
			t.Errorf("%+v: error = %v, want one naming both settings", tc, err)
		}
	}
}

func TestLoad_OPCUAAllowAnonymousDefaultsToTrue(t *testing.T) {
	for yaml, want := range map[string]bool{
		"opcua:\n  enabled: true\n":         true,
		"opcua:\n  allowAnonymous: false\n": false,
	} {
		path := filepath.Join(t.TempDir(), "lgb.yaml")
		if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.OPCUA.AllowAnonymous != want {
			t.Errorf("%q: AllowAnonymous = %v, want %v", yaml, cfg.OPCUA.AllowAnonymous, want)
		}
	}
}
