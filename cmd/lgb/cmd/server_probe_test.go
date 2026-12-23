//go:build integration

// server_probe_test.go — integration tests for the gateway plcsim TCP probe.
//
// Run with: make test-integration
//
// Requirements: MVP-FND-9.3. Design: §13.1 (gateway probe).
package cmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/testutil"
)

// serverLogsWithProbe starts the server with the probe pointed at addr, shuts it
// down and returns its logs. The outcome of the probe must not stop the server.
func serverLogsWithProbe(t *testing.T, addr string) string {
	t.Helper()
	cfg := testutil.MinimalConfig(t)
	cfg.PLCSim.Addr = addr
	cfg.Historian.RetentionDays = 0
	cfg.MQTT.GroupID = ""
	logs := &syncBuffer{}
	d := &Deps{
		Config:           cfg,
		Logger:           slog.New(slog.NewTextHandler(logs, nil)),
		UserStoreFactory: seededUserStoreFactory(t),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- runServerTo(ctx, d, io.Discard, io.Discard) }()

	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), `msg="server listening"`) {
		select {
		case err := <-stopped:
			t.Fatalf("server stopped during startup: %v\n%s", err, logs)
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("server not listening after 10s\n%s", logs)
		}
	}
	cancel()
	if err := <-stopped; err != nil {
		t.Errorf("server exited with error: %v", err)
	}
	return logs.String()
}

// TestServerProbe_Reachable verifies that the startup log reports a running
// plcsim. (MVP-FND-9.3)
func TestServerProbe_Reachable(t *testing.T) {
	addr, stop := testutil.StartPLCSim(t)
	defer stop()
	logs := serverLogsWithProbe(t, addr)
	if want := `msg="plcsim reachable" component=startup addr=` + addr; !strings.Contains(logs, want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}
}

// TestServerProbe_Unreachable verifies that a missing plcsim is logged and the
// gateway starts anyway.
func TestServerProbe_Unreachable(t *testing.T) {
	addr := fmt.Sprintf("127.0.0.1:%d", freeTCPPort(t)) // free, so nothing listens
	logs := serverLogsWithProbe(t, addr)
	if want := `msg="plcsim unreachable" component=startup addr=` + addr; !strings.Contains(logs, want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}
}
