//go:build integration

package plc_test

import (
	"context"
	"errors"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/danomagnum/gologix"
	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/plc"
	"github.com/fgjcarlos/lgb/internal/testutil"
)

// cipServerAddr is the well-known EtherNet/IP port used by gologix.Server.Serve().
// Integration tests bind to this port — only one test suite may run at a time.
const cipServerAddr = "127.0.0.1:44818"

var realCIPSim struct {
	once sync.Once
	err  error
}

// startRealCIPSim returns the host of a full gologix CIP server (TCP + router)
// running in-process on the EtherNet/IP port (44818).
//
// All tests share one server, which lives until the test binary exits: gologix
// has no way to stop it, and closing its listeners leaves its accept loops
// spinning on the error. Tests that write a tag must restore it.
//
// All gologix integration tests MUST call this function rather than the
// lightweight TCP stub in testutil.StartPLCSim.
func startRealCIPSim(t testing.TB) string {
	t.Helper()
	realCIPSim.once.Do(func() { realCIPSim.err = serveRealCIPSim() })
	if realCIPSim.err != nil {
		testutil.ServiceUnavailable(t, "CIP simulator on %s: %v", cipServerAddr, realCIPSim.err)
	}
	// gologix.NewClient appends the default EtherNet/IP port, so hand out the host only.
	return "127.0.0.1"
}

func serveRealCIPSim() error {
	// Fail now if something else holds the port; gologix.Serve will rebind it.
	ln, err := net.Listen("tcp", cipServerAddr)
	if err != nil {
		return err
	}
	_ = ln.Close()

	path, err := gologix.ParsePath("1,0")
	if err != nil {
		return err
	}
	router := gologix.NewRouter()
	router.Handle(path.Bytes(), testutil.NewPLCSimProvider())

	// Serve binds 0.0.0.0:44818 (TCP) and 0.0.0.0:2222 (UDP), and returns only on error.
	served := make(chan error, 1)
	go func() { served <- gologix.NewServer(router).Serve() }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case err := <-served:
			return err
		case <-time.After(20 * time.Millisecond):
		}
		c, err := net.DialTimeout("tcp", cipServerAddr, 100*time.Millisecond)
		if err == nil {
			return c.Close()
		}
		if time.Now().After(deadline) {
			return err
		}
	}
}

// simSocketTimeout is also how long Close takes against the simulator, which
// never answers the CIP Forward Close request. A real controller does.
const simSocketTimeout = time.Second

// newIntegrationDriver creates a Driver pointing at the given CIP server address.
func newIntegrationDriver(t *testing.T, addr string) plc.Driver {
	t.Helper()
	cfg := config.PLC{
		Name:          "sim",
		Address:       addr,
		Slot:          0,
		SocketTimeout: simSocketTimeout.String(),
		ScanRate:      "1s",
	}
	return plc.NewDriver(cfg)
}

// ─── T-3.03: gologix integration tests ─────────────────────────────────────

// TestIntegration_ReadTagScalar verifies that ReadTag correctly reads the
// canonical scalar tags from the plcsim: SimBool (bool), SimInt (int16),
// SimFloat (float32).
func TestIntegration_ReadTagScalar(t *testing.T) {
	addr := startRealCIPSim(t)
	d := newIntegrationDriver(t, addr)

	ctx := context.Background()
	if err := d.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer d.Close()

	t.Run("SimBool", func(t *testing.T) {
		var b bool
		if err := d.ReadTag("SimBool", &b); err != nil {
			t.Fatalf("ReadTag SimBool: %v", err)
		}
		if !b {
			t.Errorf("ReadTag SimBool: got %v, want true", b)
		}
	})

	t.Run("SimInt", func(t *testing.T) {
		var i int16
		if err := d.ReadTag("SimInt", &i); err != nil {
			t.Fatalf("ReadTag SimInt: %v", err)
		}
		if i != 42 {
			t.Errorf("ReadTag SimInt: got %d, want 42", i)
		}
	})

	t.Run("SimFloat", func(t *testing.T) {
		var f float32
		if err := d.ReadTag("SimFloat", &f); err != nil {
			t.Fatalf("ReadTag SimFloat: %v", err)
		}
		if f != float32(3.14) {
			t.Errorf("ReadTag SimFloat: got %v, want 3.14", f)
		}
	})
}

// TestIntegration_WriteTag verifies that WriteTag persists a value that can
// then be read back via ReadTag.
func TestIntegration_WriteTag(t *testing.T) {
	addr := startRealCIPSim(t)
	d := newIntegrationDriver(t, addr)

	ctx := context.Background()
	if err := d.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer d.Close()

	// Write a new value; the simulator is shared, so put the old one back.
	defer func() {
		if err := d.WriteTag("SimFloat", float32(3.14)); err != nil {
			t.Errorf("restore SimFloat: %v", err)
		}
	}()
	want := float32(9.9)
	if err := d.WriteTag("SimFloat", want); err != nil {
		t.Fatalf("WriteTag SimFloat: %v", err)
	}

	// Read it back and verify.
	var got float32
	if err := d.ReadTag("SimFloat", &got); err != nil {
		t.Fatalf("ReadTag SimFloat after write: %v", err)
	}
	if got != want {
		t.Errorf("ReadTag SimFloat: got %v, want %v", got, want)
	}
}

// countingClient wraps a real *gologix.Client and counts the CIP read calls
// the driver issues, so tests can assert round-trips per scan.
type countingClient struct {
	*gologix.Client
	connects, reads, lists int
}

func (c *countingClient) Connect() error {
	c.connects++
	return c.Client.Connect()
}

func (c *countingClient) Read(tag string, data any) error {
	c.reads++
	return c.Client.Read(tag, data)
}

func (c *countingClient) ReadList(names []string, types []any, elements []int) ([]any, error) {
	c.lists++
	return c.Client.ReadList(names, types, elements)
}

// newCountingDriver connects a driver backed by a countingClient to addr,
// configured like NewDriver (AutoConnect off, backplane path 1,0).
func newCountingDriver(t testing.TB, addr string) (plc.Driver, *countingClient) {
	t.Helper()
	c := gologix.NewClient(addr)
	c.AutoConnect = false
	c.SocketTimeout = simSocketTimeout
	path, err := gologix.ParsePath("1,0")
	if err != nil {
		t.Fatalf("ParsePath: %v", err)
	}
	c.Controller.Path = path
	cc := &countingClient{Client: c}
	d := plc.NewDriverWithClient(config.PLC{Name: "sim", Address: addr}, cc, plc.WithMaxAttempts(1))
	if err := d.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, cc
}

// TestIntegration_ReadMulti verifies that ReadMulti reads SimBool, SimInt, and
// SimFloat with a single CIP Multi-Service request and no per-tag reads.
func TestIntegration_ReadMulti(t *testing.T) {
	addr := startRealCIPSim(t)
	d, cc := newCountingDriver(t, addr)

	var b bool
	var i int16
	var f float32

	tags := []string{"SimBool", "SimInt", "SimFloat"}
	dests := []any{&b, &i, &f}

	readErrs, err := d.ReadMulti(tags, dests)
	if err != nil {
		t.Fatalf("ReadMulti: %v", err)
	}
	for k, e := range readErrs {
		if e != nil {
			t.Errorf("ReadMulti %s: %v", tags[k], e)
		}
	}

	if !b {
		t.Errorf("ReadMulti SimBool: got %v, want true", b)
	}
	if i != 42 {
		t.Errorf("ReadMulti SimInt: got %d, want 42", i)
	}
	if f != float32(3.14) {
		t.Errorf("ReadMulti SimFloat: got %v, want 3.14", f)
	}
	if cc.lists != 1 || cc.reads != 0 {
		t.Errorf("CIP calls: ReadList=%d Read=%d; want 1, 0", cc.lists, cc.reads)
	}
}

// A missing tag inside a batch is not exercised here: the gologix sim server
// aborts the whole connection on an unknown tag in a Multi-Service request,
// whereas a real controller answers with a per-service status. The per-tag
// fallback is covered by the unit tests in gologix_batch_test.go.

// BenchmarkIntegration_ReadMulti compares one scan of 30 scalar tags read
// through the batched ReadMulti against one ReadTag round-trip per tag.
//
//	go test -tags integration -run '^$' -bench ReadMulti ./internal/plc/
func BenchmarkIntegration_ReadMulti(b *testing.B) {
	addr := startRealCIPSim(b)
	d, _ := newCountingDriver(b, addr)

	var tags []string
	var dests []any
	for k := 0; k < 10; k++ {
		tags = append(tags, "SimBool", "SimInt", "SimFloat")
		dests = append(dests, new(bool), new(int16), new(float32))
	}

	b.Run("batched", func(b *testing.B) {
		for n := 0; n < b.N; n++ {
			if _, err := d.ReadMulti(tags, dests); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("per-tag", func(b *testing.B) {
		for n := 0; n < b.N; n++ {
			for k, tag := range tags {
				if err := d.ReadTag(tag, dests[k]); err != nil {
					b.Fatal(err)
				}
			}
		}
	})
}

// TestIntegration_ConnectRetry verifies that Connect retries a refused
// connection and gives up after MaxAttempts.
func TestIntegration_ConnectRetry(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close() // nothing listens here any more

	c := gologix.NewClient("127.0.0.1")
	c.AutoConnect = false
	c.Controller.Port = uint(port)
	cc := &countingClient{Client: c}
	d := plc.NewDriverWithClient(config.PLC{Name: "sim-retry", Address: "127.0.0.1"}, cc,
		plc.WithRetryInitial(10*time.Millisecond),
		plc.WithRetryMax(30*time.Millisecond),
		plc.WithMaxAttempts(3),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = d.Connect(ctx)
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("Connect: err = %v; want connection refused", err)
	}
	if cc.connects != 3 {
		t.Errorf("connection attempts = %d; want 3", cc.connects)
	}
}

// TestIntegration_ConcurrentReads verifies that 10 goroutines can call ReadTag
// concurrently without data races (enforced by -race flag).
func TestIntegration_ConcurrentReads(t *testing.T) {
	addr := startRealCIPSim(t)
	d := newIntegrationDriver(t, addr)

	ctx := context.Background()
	if err := d.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer d.Close()

	const goroutines = 10
	var wg sync.WaitGroup
	readErrs := make([]error, goroutines)

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			var b bool
			readErrs[idx] = d.ReadTag("SimBool", &b)
		}()
	}
	wg.Wait()

	for i, err := range readErrs {
		if err != nil {
			t.Errorf("goroutine[%d] ReadTag error: %v", i, err)
		}
	}
}
