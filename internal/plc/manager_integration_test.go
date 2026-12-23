//go:build integration

package plc_test

import (
	"context"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/plc"
)

// ─── T-3.04: Manager integration tests ──────────────────────────────────────
//
// These tests require a real CIP server. startRealCIPSim (defined in
// gologix_integration_test.go) binds port 44818 — only one test binary may
// run these tests at a time.

// waitConnected waits until the manager holds a connected driver for name.
func waitConnected(t *testing.T, mgr *plc.Manager, name string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if d, ok := mgr.Driver(name); ok && d.Connected() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("PLC %q did not connect within 5s", name)
}

// stopInTime fails when Stop hangs. Closing the driver takes up to
// simSocketTimeout, so allow for that plus a scan in progress.
func stopInTime(t *testing.T, mgr *plc.Manager) {
	t.Helper()
	const limit = 4 * simSocketTimeout
	done := make(chan error, 1)
	go func() { done <- mgr.Stop() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(limit):
		t.Fatalf("Stop() did not return within %v — goroutine leak suspected", limit)
	}
}

// TestIntegration_ManagerStartStop verifies that Manager.Start connects to the
// plcsim and Manager.Stop returns without hanging.
func TestIntegration_ManagerStartStop(t *testing.T) {
	addr := startRealCIPSim(t)

	cfg := &config.Config{
		PLCs: []config.PLC{
			{
				Name:          "sim",
				Address:       addr,
				Slot:          0,
				SocketTimeout: simSocketTimeout.String(),
				ScanRate:      "200ms",
			},
		},
	}

	mgr := plc.NewManager(cfg, nil, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	waitConnected(t, mgr, "sim")
	stopInTime(t, mgr)
}

// TestIntegration_ManagerReload verifies that Reload with a new PLC name
// removes the old driver and adds the new one.
//
// Note: gologix.Server.Serve() binds port 44818, so both "old" and "new"
// config entries point at the same simulated PLC for this test. The important
// assertions are about Manager state, not physical PLC separation.
func TestIntegration_ManagerReload(t *testing.T) {
	addr := startRealCIPSim(t)

	cfgA := &config.Config{
		PLCs: []config.PLC{
			{
				Name:          "plc-a",
				Address:       addr,
				Slot:          0,
				SocketTimeout: simSocketTimeout.String(),
				ScanRate:      "200ms",
			},
		},
	}

	mgr := plc.NewManager(cfgA, nil, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitConnected(t, mgr, "plc-a")

	// Reload: replace plc-a with plc-a-new (same physical sim for simplicity).
	cfgB := &config.Config{
		PLCs: []config.PLC{
			{
				Name:          "plc-a-new",
				Address:       addr,
				Slot:          0,
				SocketTimeout: simSocketTimeout.String(),
				ScanRate:      "200ms",
			},
		},
	}

	if err := mgr.Reload(ctx, cfgB); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	// The old driver is gone; the new one is registered and connects.
	if _, stillThere := mgr.Driver("plc-a"); stillThere {
		t.Error("old plc-a driver still present after Reload")
	}
	waitConnected(t, mgr, "plc-a-new")
	stopInTime(t, mgr)
}

// TestIntegration_ManagerPLCRemoval verifies that when a PLC is removed via
// Reload, its goroutine stops while the remaining PLC continues.
func TestIntegration_ManagerPLCRemoval(t *testing.T) {
	addr := startRealCIPSim(t)

	cfg := &config.Config{
		PLCs: []config.PLC{
			{
				Name:          "plc-a",
				Address:       addr,
				Slot:          0,
				SocketTimeout: simSocketTimeout.String(),
				ScanRate:      "200ms",
			},
			{
				Name:          "plc-b",
				Address:       addr,
				Slot:          0,
				SocketTimeout: simSocketTimeout.String(),
				ScanRate:      "200ms",
			},
		},
	}

	mgr := plc.NewManager(cfg, nil, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitConnected(t, mgr, "plc-a")
	waitConnected(t, mgr, "plc-b")
	keptDriver, _ := mgr.Driver("plc-a")

	// Reload with only plc-a (remove plc-b).
	cfgNoB := &config.Config{
		PLCs: []config.PLC{
			{
				Name:          "plc-a",
				Address:       addr,
				Slot:          0,
				SocketTimeout: simSocketTimeout.String(),
				ScanRate:      "200ms",
			},
		},
	}

	if err := mgr.Reload(ctx, cfgNoB); err != nil {
		t.Fatalf("Reload (remove plc-b): %v", err)
	}

	if _, ok := mgr.Driver("plc-b"); ok {
		t.Error("plc-b driver still present after Reload that removed it")
	}
	// plc-a keeps running on the same connection.
	if d, ok := mgr.Driver("plc-a"); !ok || d != keptDriver || !d.Connected() {
		t.Error("plc-a was dropped or restarted by a Reload that did not change it")
	}
	stopInTime(t, mgr)
}
