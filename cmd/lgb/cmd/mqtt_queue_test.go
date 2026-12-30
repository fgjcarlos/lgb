package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/server"
	"github.com/fgjcarlos/lgb/internal/testutil"
)

func TestServerCmd_MQTTQueue(t *testing.T) {
	// run starts the server far enough to create its stores, then stops it.
	run := func(t *testing.T, dir, groupID string, limit int) error {
		t.Helper()
		cfg := testutil.MinimalConfig(t)
		cfg.Gateway.DataDir = dir
		cfg.Historian.RetentionDays = 0
		cfg.MQTT.GroupID = groupID
		if groupID == "" {
			cfg.MQTT.BrokerURL = ""
		}
		cfg.MQTT.QueueMaxChanges = limit
		d := &Deps{
			Config:               cfg,
			UserStoreFactory:     seededUserStoreFactory(t),
			SparkplugNodeFactory: func(*config.Config) server.SparkplugNode { return &mockCmdSparkplugNode{} },
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{})
	}
	exists := func(dir string) bool {
		_, err := os.Stat(filepath.Join(dir, "outbox.db"))
		return err == nil
	}

	for _, tc := range []struct {
		name, groupID string
		limit         int
		want          bool
	}{
		{"on", "plant-a", 10, true},
		{"off", "plant-a", 0, false},
		{"no MQTT", "", 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := run(t, dir, tc.groupID, tc.limit); err != nil {
				t.Fatal(err)
			}
			if got := exists(dir); got != tc.want {
				t.Errorf("outbox.db exists = %v; want %v", got, tc.want)
			}
		})
	}

	t.Run("open error stops the start", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "outbox.db"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := run(t, dir, "plant-a", 10); err == nil || !strings.Contains(err.Error(), "open mqtt queue") {
			t.Errorf("err = %v; want open mqtt queue", err)
		}
	})
}
