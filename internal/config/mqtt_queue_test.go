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

func TestMQTTQueueMaxChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lgb.yaml")
	if err := os.WriteFile(path, []byte("gateway:\n  logLevel: info\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	load := func() int {
		t.Helper()
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.MQTT.QueueMaxChanges
	}
	if got := load(); got != 1000000 {
		t.Errorf("default = %d; want 1000000", got)
	}
	t.Setenv("LGB_MQTT_QUEUEMAXCHANGES", "0")
	if got := load(); got != 0 {
		t.Errorf("from env = %d; want 0", got)
	}

	cfg := testutil.MinimalConfig(t)
	cfg.MQTT.QueueMaxChanges = -1
	if err := cfg.Validate(); !errors.Is(err, config.ErrConfigInvalid) || !strings.Contains(err.Error(), "mqtt.queueMaxChanges") {
		t.Errorf("-1: err = %v; want mqtt.queueMaxChanges", err)
	}
}
