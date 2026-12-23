package plc_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/plc"
)

// TestManager_ConnectionCallback: a PLC is reported connected after its first
// scan, and disconnected when the link drops, when it is edited and on Stop.
func TestManager_ConnectionCallback(t *testing.T) {
	t.Parallel()
	mock := &controllableMockDriver{tagValue: 1}
	var mu sync.Mutex
	var events []string
	add := func(e string) {
		mu.Lock()
		defer mu.Unlock()
		if len(events) == 0 || events[len(events)-1] != e { // scans repeat
			events = append(events, e)
		}
	}
	waitFor := func(want ...string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			mu.Lock()
			got := slices.Clone(events)
			mu.Unlock()
			if slices.Equal(got, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("events = %q; want %q", got, want)
			}
			time.Sleep(time.Millisecond)
		}
	}

	cfg := onePLCFloatConfig("5ms")
	mgr := plc.NewManager(cfg, nil, func(config.PLC) plc.Driver { return mock },
		func(plc.TagUpdate) { add("scan") })
	mgr.SetConnectionCallback(func(name string, connected bool) { add(fmt.Sprint(name, " ", connected)) })
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	want := []string{"scan", "plc-a true", "scan"}
	waitFor(want...)

	_ = mock.Close() // the link drops; the manager reconnects
	want = append(want, "plc-a false", "scan", "plc-a true", "scan")
	waitFor(want...)

	edited := onePLCFloatConfig("6ms")
	if err := mgr.Reload(context.Background(), edited); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	want = append(want, "plc-a false", "scan", "plc-a true", "scan")
	waitFor(want...)

	if err := mgr.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitFor(append(want, "plc-a false")...)
}
