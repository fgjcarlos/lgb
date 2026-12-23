package plc_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/plc"
)

// linkFakeClient behaves like gologix on a broken link: the first operation
// that fails drops the session, and later ones report "not connected".
type linkFakeClient struct {
	mu        sync.Mutex
	linkDown  bool
	connected bool

	busy     atomic.Bool
	overlaps atomic.Int32
}

// enter records calls that overlap: gologix is not safe for concurrent use.
func (f *linkFakeClient) enter() func() {
	if !f.busy.CompareAndSwap(false, true) {
		f.overlaps.Add(1)
		return func() {}
	}
	time.Sleep(50 * time.Microsecond)
	return func() { f.busy.Store(false) }
}

func (f *linkFakeClient) setLinkDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.linkDown = down
}

func (f *linkFakeClient) Connect() error {
	defer f.enter()()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.linkDown {
		return errors.New("cannot connect to controller")
	}
	f.connected = true
	return nil
}

func (f *linkFakeClient) Disconnect() error {
	defer f.enter()()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connected = false
	return nil
}

func (f *linkFakeClient) op() error {
	defer f.enter()()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.connected {
		return errors.New("not connected and AutoConnect not enabled")
	}
	if f.linkDown {
		f.connected = false
		return errors.New("error receiving data resulting in forced disconnect: EOF")
	}
	return nil
}

func (f *linkFakeClient) Read(string, any) error  { return f.op() }
func (f *linkFakeClient) Write(string, any) error { return f.op() }
func (f *linkFakeClient) ReadList(_ []string, types []any, _ []int) ([]any, error) {
	if err := f.op(); err != nil {
		return nil, err
	}
	return types, nil // the zero values it was given
}
func (f *linkFakeClient) Connected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected
}

func linkManager(t *testing.T, client *linkFakeClient, cfg *config.Config) (*plc.Manager, context.Context) {
	t.Helper()
	mgr := plc.NewManager(cfg, nil, func(c config.PLC) plc.Driver {
		return plc.NewDriverWithClient(c, client, plc.WithMaxAttempts(1))
	}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = mgr.Stop()
	})
	return mgr, ctx
}

// TestManager_ReconnectsAfterLinkLoss: when the PLC link drops, the status must
// say so, and scans must succeed again once the PLC is back.
func TestManager_ReconnectsAfterLinkLoss(t *testing.T) {
	t.Parallel()
	client := &linkFakeClient{}
	mgr, _ := linkManager(t, client, onePLCFloatConfig("10ms"))
	waitStatus(t, mgr, func(s plc.Status) bool { return s.ReadCount > 2 })

	client.setLinkDown(true)
	waitStatus(t, mgr, func(s plc.Status) bool {
		return s.State == plc.StateDisconnected && s.ConnectErrorCount > 0
	})

	client.setLinkDown(false)
	back := waitStatus(t, mgr, func(s plc.Status) bool { return s.State == plc.StateConnected })
	waitStatus(t, mgr, func(s plc.Status) bool {
		return s.ReadCount > back.ReadCount+3 && s.ReadErrorCount == back.ReadErrorCount
	})
}

// TestReload_WorkerOutlivesCallerContext: the HTTP API reloads with a request
// context, which is cancelled as soon as the handler returns.
func TestReload_WorkerOutlivesCallerContext(t *testing.T) {
	t.Parallel()
	mgr, _ := linkManager(t, &linkFakeClient{}, &config.Config{})

	reqCtx, cancel := context.WithCancel(context.Background())
	if err := mgr.Reload(reqCtx, onePLCFloatConfig("10ms")); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	cancel()
	waitStatus(t, mgr, func(s plc.Status) bool { return s.ScanCount > 3 })
}

// TestReload_BeforeStart must not hang, and Start launches the new set.
func TestReload_BeforeStart(t *testing.T) {
	t.Parallel()
	client := &linkFakeClient{}
	mgr := plc.NewManager(onePLCFloatConfig("1h"), nil, func(c config.PLC) plc.Driver {
		return plc.NewDriverWithClient(c, client)
	}, nil)
	if err := mgr.Reload(context.Background(), onePLCFloatConfig("10ms")); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if client.Connected() {
		t.Fatal("Reload before Start launched a worker")
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Stop() })
	waitStatus(t, mgr, func(s plc.Status) bool { return s.ScanCount > 1 })
}

// TestGologixDriver_SerializesClientCalls: writes from the API must not overlap
// the scan loop inside the gologix client.
func TestGologixDriver_SerializesClientCalls(t *testing.T) {
	t.Parallel()
	client := &linkFakeClient{}
	mgr, _ := linkManager(t, client, onePLCFloatConfig("1ms"))
	waitStatus(t, mgr, func(s plc.Status) bool { return s.State == plc.StateConnected })

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if err := mgr.WriteTag("plc-a", "T", float32(j)); err != nil {
					t.Errorf("WriteTag: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if n := client.overlaps.Load(); n != 0 {
		t.Fatalf("%d client calls overlapped", n)
	}
}
