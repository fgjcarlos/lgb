package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/testutil"
)

func TestAuditConfig_DefaultsAndEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lgb.yaml")
	if err := os.WriteFile(path, []byte("gateway:\n  logLevel: info\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Audit != (config.AuditSection{MaxSizeMB: 10, RetentionDays: 365}) {
		t.Errorf("defaults = %+v", cfg.Audit)
	}

	t.Setenv("LGB_AUDIT_MAXSIZEMB", "25")
	t.Setenv("LGB_AUDIT_RETENTIONDAYS", "0")
	if cfg, err = config.Load(path); err != nil {
		t.Fatal(err)
	}
	if cfg.Audit != (config.AuditSection{MaxSizeMB: 25}) {
		t.Errorf("from env = %+v", cfg.Audit)
	}
}

func TestAuditConfig_Validate(t *testing.T) {
	for _, tc := range []struct {
		size, days int
		bad        string
	}{
		{0, 0, ""}, // 0 MB is an unset section: the default applies
		{1, 1, ""},
		{1024, config.MaxRetentionDays, ""},
		{-1, 0, "audit.maxSizeMB"},
		{1025, 0, "audit.maxSizeMB"},
		{10, -1, "audit.retentionDays"},
		{10, config.MaxRetentionDays + 1, "audit.retentionDays"},
	} {
		cfg := testutil.MinimalConfig(t)
		cfg.Audit = config.AuditSection{MaxSizeMB: tc.size, RetentionDays: tc.days}
		err := cfg.Validate()
		if tc.bad == "" {
			if err != nil {
				t.Errorf("%d/%d: %v", tc.size, tc.days, err)
			}
		} else if !errors.Is(err, config.ErrConfigInvalid) || !strings.Contains(err.Error(), tc.bad) {
			t.Errorf("%d/%d: err = %v; want %s", tc.size, tc.days, err, tc.bad)
		}
	}
}
