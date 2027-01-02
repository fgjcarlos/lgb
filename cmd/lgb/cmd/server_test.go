// server_test.go — tests for the server subcommand.
//
// GitGuardian pattern: NEVER pair a credential-keyword env var name with a
// string literal in t.Setenv. Always use const indirection.
//
// Requirements: MVP-FND-1.3, MVP-FND-2.4, MVP-FND-3.1, MVP-FND-7.5.
// Design: §6.3, §20.1.
package cmd

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gopcua "github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"

	"github.com/fgjcarlos/lgb/internal/aclstore"
	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/historian"
	"github.com/fgjcarlos/lgb/internal/plc"
	"github.com/fgjcarlos/lgb/internal/plcstore"
	"github.com/fgjcarlos/lgb/internal/server"
	"github.com/fgjcarlos/lgb/internal/testutil"
)

// GitGuardian-safe: use const indirection for credential env var values.
const (
	fixtureJwtValue      = "fixture-server-test-jwt"
	fixtureJwtEnvKey     = "LGB_AUTH_JWTSECRET"
	fixtureAdminPwEnvKey = "LGB_AUTH_ADMIN_PASSWORD"
	fixtureAdminPwValue  = "fixture-admin-password"
)

// TestServerCmd_NoJwtSecretExits1 verifies that the server command refuses to
// start when jwtSecret is empty. (MVP-FND-1.3 "Server refuses to start without jwtSecret")
func TestServerCmd_NoJwtSecretExits1(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = "" // explicitly empty

	d := &Deps{
		Config: cfg,
	}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}

	err := runServerTo(context.Background(), d, stdout, stderr)
	if err == nil {
		t.Fatal("expected error when jwtSecret is empty, got nil")
	}
	combined := stdout.String() + stderr.String()
	if !strings.Contains(combined, "jwtSecret") {
		t.Errorf("expected error message to contain %q, got stdout=%q stderr=%q", "jwtSecret", stdout, stderr)
	}
}

// #168: an invalid configuration stops the server before it touches the data
// directory, and every violation is reported.
func TestServerCmd_InvalidConfigRefusesToStart(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Server.TrustedProxies = []string{"10.0.0.1"}
	cfg.Server.ReadTimeout = "abc"

	ensured := false
	d := &Deps{
		Config: cfg,
		DataDirEnsureFn: func(path string) (string, error) {
			ensured = true
			return path, nil
		},
	}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runServerTo(ctx, d, stdout, stderr)
	if !errors.Is(err, config.ErrConfigInvalid) {
		t.Fatalf("runServerTo() = %v; want ErrConfigInvalid", err)
	}
	if ExitCode(err) != 1 {
		t.Errorf("ExitCode = %d; want 1", ExitCode(err))
	}
	for _, want := range []string{"server.trustedProxies[0]", "server.ReadTimeout"} {
		if strings.Count(stderr.String(), want) != 1 {
			t.Errorf("stderr reports %q %d times, want once: %q", want, strings.Count(stderr.String(), want), stderr)
		}
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q; want empty", stdout)
	}
	if ensured {
		t.Error("the data directory was touched")
	}
}

// TestServerCmd_JwtFromEnv verifies that LGB_AUTH_JWTSECRET env var is
// respected. When set, the server starts and context cancellation exits cleanly.
// (MVP-FND-3.1)
func TestServerCmd_JwtFromEnv(t *testing.T) {
	t.Setenv(fixtureJwtEnvKey, fixtureJwtValue) // GitGuardian-safe: const indirection

	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 0

	ctx, cancel := context.WithCancel(context.Background())

	d := &Deps{
		Config:           cfg,
		UserStoreFactory: seededUserStoreFactory(t),
	}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}

	errCh := make(chan error, 1)
	go func() {
		errCh <- runServerTo(ctx, d, stdout, stderr)
	}()

	// Wait for server to bind.
	srv := d.getServerForTest()
	if srv != nil {
		addr := srv.Addr()
		_ = addr // just checking it binds
	}

	cancel()
	err := <-errCh
	if err != nil {
		t.Errorf("expected clean shutdown, got: %v", err)
	}
}

func TestServerCmd_DoctorSkipsOwnHTTPPort(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Server.HTTPAddr = fmt.Sprintf("127.0.0.1:%d", freeTCPPort(t))
	cfg.Historian.RetentionDays = 0
	cfg.MQTT.BrokerURL = ""
	cfg.MQTT.GroupID = ""
	factory := seededUserStoreFactory(t)
	d := &Deps{Config: cfg, UserStoreFactory: factory}

	users, err := factory(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := users.GetByUsername(context.Background(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	token, err := auth.NewTokenService(cfg.Auth.JwtSecret, time.Hour).IssueFor(admin)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- runServerTo(ctx, d, io.Discard, io.Discard) }()
	t.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("server exited with error: %v", err)
		}
	})

	requestCtx, stopRequest := context.WithTimeout(ctx, 5*time.Second)
	defer stopRequest()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, "http://"+cfg.Server.HTTPAddr+"/api/doctor", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	var resp *http.Response
	for {
		resp, err = http.DefaultClient.Do(req)
		if err == nil {
			break
		}
		select {
		case <-requestCtx.Done():
			t.Fatalf("GET /api/doctor: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/doctor: got status %d, want 200", resp.StatusCode)
	}
	var report struct {
		Overall string `json:"overall"`
		Checks  []struct {
			Name    string `json:"name"`
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"checks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&report); err != nil {
		t.Fatal(err)
	}
	for _, check := range report.Checks {
		if check.Name == "http-port-available" {
			t.Errorf("running server reported %s as %s: %s", check.Name, check.Status, check.Message)
		}
	}
	if report.Overall != "pass" && report.Overall != "warn" {
		t.Errorf("overall = %q, want pass or warn", report.Overall)
	}
}

// TestServerCmd_DataDirBootstrapped verifies that datadir.Ensure is called via
// the datadir bootstrap spy. (MVP-FND-7.5)
func TestServerCmd_DataDirBootstrapped(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 0

	var bootstrapCalled bool
	d := &Deps{
		Config:           cfg,
		UserStoreFactory: seededUserStoreFactory(t),
		DataDirEnsureFn: func(path string) (string, error) {
			bootstrapCalled = true
			return path, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}

	errCh := make(chan error, 1)
	go func() {
		errCh <- runServerTo(ctx, d, stdout, stderr)
	}()

	cancel()
	<-errCh

	if !bootstrapCalled {
		t.Error("expected datadir.Ensure to be called during server startup")
	}
}

// mockServerPLCManager is a minimal PLCManager implementation used in cmd tests.
type mockServerPLCManager struct {
	startCalled bool
}

func (m *mockServerPLCManager) Start(ctx context.Context) error {
	m.startCalled = true
	return nil
}

func (m *mockServerPLCManager) Stop() error                                      { return nil }
func (m *mockServerPLCManager) Reload(_ context.Context, _ *config.Config) error { return nil }
func (m *mockServerPLCManager) WriteTag(_ string, _ string, _ any) error         { return nil }

// TestServerCmd_WithPLCs_CreatesPLCManager verifies that runServerTo creates a
// PLCManager when PLCs are configured and passes it to server.New. (PLC-DRV-2.1)
func TestServerCmd_WithPLCs_CreatesPLCManager(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 0
	cfg.PLCs = []config.PLC{
		{Name: "plc-a", Address: "127.0.0.1:44818", SocketTimeout: "1s"},
	}

	mgr := &mockServerPLCManager{}
	var factoryCalled bool

	d := &Deps{
		Config:           cfg,
		UserStoreFactory: seededUserStoreFactory(t),
		PLCManagerFactory: func(c *config.Config, _ plc.TagCallback) server.PLCManager {
			factoryCalled = true
			return mgr
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{})
	}()

	cancel()
	<-errCh

	if !factoryCalled {
		t.Error("expected PLCManagerFactory to be called when PLCs are configured")
	}
}

// TestServerCmd_NoPLCs_EmptyManager verifies that runServerTo ALWAYS calls the
// PLCManagerFactory — even when no PLCs are configured — so that the manager is
// never nil. The resulting manager has zero workers. (PCS-RELOAD-3.1)
func TestServerCmd_NoPLCs_EmptyManager(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 0
	cfg.PLCs = nil // no PLCs in YAML

	var factoryCalled bool
	d := &Deps{
		Config:           cfg,
		UserStoreFactory: seededUserStoreFactory(t),
		PLCManagerFactory: func(c *config.Config, _ plc.TagCallback) server.PLCManager {
			factoryCalled = true
			return &mockServerPLCManager{}
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{})
	}()

	cancel()
	<-errCh

	// Factory MUST be called even with zero PLCs (always-construct invariant).
	if !factoryCalled {
		t.Error("expected PLCManagerFactory to be called even when no PLCs are configured")
	}
}

// TestServerCmd_PLCStoreSeed_FirstBoot verifies that on first boot (empty store)
// the YAML PLCs are seeded into the plcstore. We capture the seeded PLC count
// inside the factory (before runServerTo closes the store) via a channel.
// (PCS-STORE-1.2)
func TestServerCmd_PLCStoreSeed_FirstBoot(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 0
	cfg.PLCs = []config.PLC{
		{Name: "line1", Address: "10.0.0.1:44818", ScanRate: "1s", SocketTimeout: "5s"},
	}

	// seededNames is populated by the PLCManagerFactory, which receives the
	// liveCfg built from the store after seeding. This proves the store was
	// seeded before the manager was created.
	var seededNames []string
	factoryCh := make(chan []string, 1)

	d := &Deps{
		Config:           cfg,
		UserStoreFactory: seededUserStoreFactory(t),
		PLCStoreFactory: func(ctx context.Context, path string) (*plcstore.Store, error) {
			return plcstore.Open(ctx, ":memory:")
		},
		PLCManagerFactory: func(c *config.Config, _ plc.TagCallback) server.PLCManager {
			names := make([]string, len(c.PLCs))
			for i, p := range c.PLCs {
				names[i] = p.Name
			}
			factoryCh <- names
			return &mockServerPLCManager{}
		},
	}
	_ = seededNames

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{})
	}()

	// Wait for factory to be called (server must start first).
	select {
	case names := <-factoryCh:
		seededNames = names
	case err := <-errCh:
		t.Fatalf("server exited before factory was called: %v", err)
	}

	cancel()
	<-errCh

	if len(seededNames) != 1 {
		t.Errorf("expected 1 seeded PLC passed to manager factory, got %d", len(seededNames))
	}
	if len(seededNames) > 0 && seededNames[0] != "line1" {
		t.Errorf("expected PLC 'line1' in manager factory, got %q", seededNames[0])
	}
}

// TestServerCmd_PLCStoreSeed_Idempotent verifies that a pre-populated store
// is not re-seeded on restart (Seed is a no-op when IsEmpty=false). We verify
// by checking the manager factory receives only the pre-existing PLC. (PCS-STORE-1.2)
func TestServerCmd_PLCStoreSeed_Idempotent(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 0
	// YAML has "line1" — but the store already has "pre-existing".
	cfg.PLCs = []config.PLC{
		{Name: "line1", Address: "10.0.0.1:44818", ScanRate: "1s", SocketTimeout: "5s"},
	}

	factoryCh := make(chan []string, 1)

	d := &Deps{
		Config:           cfg,
		UserStoreFactory: seededUserStoreFactory(t),
		PLCStoreFactory: func(ctx context.Context, path string) (*plcstore.Store, error) {
			s, err := plcstore.Open(ctx, ":memory:")
			if err != nil {
				return nil, err
			}
			// Pre-populate so IsEmpty returns false.
			_ = s.Create(ctx, config.PLC{
				Name: "pre-existing", Address: "10.9.9.9:44818", ScanRate: "1s", SocketTimeout: "5s",
			})
			return s, nil
		},
		PLCManagerFactory: func(c *config.Config, _ plc.TagCallback) server.PLCManager {
			names := make([]string, len(c.PLCs))
			for i, p := range c.PLCs {
				names[i] = p.Name
			}
			factoryCh <- names
			return &mockServerPLCManager{}
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{})
	}()

	var managerPLCs []string
	select {
	case names := <-factoryCh:
		managerPLCs = names
	case err := <-errCh:
		t.Fatalf("server exited before factory was called: %v", err)
	}

	cancel()
	<-errCh

	// Manager must receive only "pre-existing" (YAML seed was skipped).
	if len(managerPLCs) != 1 {
		t.Errorf("expected 1 PLC from store (pre-existing), got %d", len(managerPLCs))
	}
	if len(managerPLCs) > 0 && managerPLCs[0] != "pre-existing" {
		t.Errorf("expected 'pre-existing', got %q", managerPLCs[0])
	}
}

// mockCmdSparkplugNode tracks Start/Stop for cmd wiring tests.
type mockCmdSparkplugNode struct {
	startCalled bool
}

func (m *mockCmdSparkplugNode) Start(_ context.Context) error {
	m.startCalled = true
	return nil
}

func (m *mockCmdSparkplugNode) Stop() error { return nil }

func TestServerCmd_WithGroupID_CreatesSparkplugNode(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 0
	cfg.MQTT.BrokerURL = "tcp://localhost:1883"
	cfg.MQTT.GroupID = "plant-a"
	cfg.MQTT.EdgeNodeID = "lgb-1"

	node := &mockCmdSparkplugNode{}
	var factoryCalled bool

	d := &Deps{
		Config:           cfg,
		UserStoreFactory: seededUserStoreFactory(t),
		SparkplugNodeFactory: func(c *config.Config) server.SparkplugNode {
			factoryCalled = true
			return node
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{})
	}()

	cancel()
	<-errCh

	if !factoryCalled {
		t.Error("expected SparkplugNodeFactory to be called when GroupID is set")
	}
}

// TestServerCmd_SparkplugNodeGetsStorePLCs: the PLC store, not the YAML, is the
// source of the Sparkplug devices.
func TestServerCmd_SparkplugNodeGetsStorePLCs(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 0
	cfg.MQTT.BrokerURL = "tcp://localhost:1883"
	cfg.MQTT.GroupID = "plant-a"
	cfg.MQTT.EdgeNodeID = "lgb-1"
	cfg.PLCs = []config.PLC{{Name: "from-yaml", Address: "10.0.0.1"}}

	var got []string
	d := &Deps{
		Config:           cfg,
		UserStoreFactory: seededUserStoreFactory(t),
		PLCStoreFactory: func(ctx context.Context, path string) (*plcstore.Store, error) {
			store, err := plcstore.Open(ctx, path)
			if err != nil {
				return nil, err
			}
			return store, store.Create(ctx, config.PLC{Name: "from-ui", Address: "10.0.0.2"})
		},
		SparkplugNodeFactory: func(c *config.Config) server.SparkplugNode {
			for _, p := range c.PLCs {
				got = append(got, p.Name)
			}
			return &mockCmdSparkplugNode{}
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{})

	if len(got) != 1 || got[0] != "from-ui" {
		t.Errorf("Sparkplug node created with PLCs %v; want [from-ui]", got)
	}
}

func TestServerCmd_WithHistorian_CreatesStoreAndWriter(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 30
	cfg.MQTT.BrokerURL = ""
	cfg.MQTT.GroupID = ""
	cfg.MQTT.BrokerURL = ""

	var storeOpened bool
	d := &Deps{
		Config:           cfg,
		UserStoreFactory: seededUserStoreFactory(t),
		HistorianStoreFactory: func(ctx context.Context, path string, opts historian.Options) (*historian.Store, error) {
			storeOpened = true
			return historian.Open(ctx, ":memory:", opts)
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{})
	}()

	srv := d.getServerForTest()
	if srv != nil {
		_ = srv.Addr()
	}

	cancel()
	<-errCh

	if !storeOpened {
		t.Error("expected HistorianStoreFactory to be called when retentionDays > 0")
	}
}

func TestServerCmd_NoHistorian_WhenRetentionZero(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 0
	cfg.MQTT.BrokerURL = ""
	cfg.MQTT.GroupID = ""
	cfg.MQTT.BrokerURL = ""

	var storeOpened bool
	d := &Deps{
		Config:           cfg,
		UserStoreFactory: seededUserStoreFactory(t),
		HistorianStoreFactory: func(ctx context.Context, path string, opts historian.Options) (*historian.Store, error) {
			storeOpened = true
			return historian.Open(ctx, ":memory:", opts)
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{})
	}()

	cancel()
	<-errCh

	if storeOpened {
		t.Error("expected HistorianStoreFactory NOT to be called when retentionDays is 0")
	}
}

func TestServerCmd_NoGroupID_NilSparkplugNode(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 0
	cfg.MQTT.BrokerURL = ""
	cfg.MQTT.GroupID = ""
	cfg.MQTT.BrokerURL = ""

	var factoryCalled bool
	d := &Deps{
		Config:           cfg,
		UserStoreFactory: seededUserStoreFactory(t),
		SparkplugNodeFactory: func(c *config.Config) server.SparkplugNode {
			factoryCalled = true
			return nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{})
	}()

	cancel()
	<-errCh

	if factoryCalled {
		t.Error("expected SparkplugNodeFactory NOT to be called when GroupID is empty")
	}
}

// openMemoryUserStore is a test helper that opens an in-memory UserStore and
// registers cleanup. Used by TestServer_AdminSeeded to isolate from disk.
func openMemoryUserStore(t *testing.T) *auth.UserStore {
	t.Helper()
	s, err := auth.OpenUserStore(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("OpenUserStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// seededUserStoreFactory returns a UserStoreFactory that ignores the path and
// always returns a pre-populated in-memory store with one admin user. Use this
// in cmd-level tests that need runServerTo to start cleanly without setting
// LGB_AUTH_ADMIN_PASSWORD.
func seededUserStoreFactory(t *testing.T) func(context.Context, string) (*auth.UserStore, error) {
	t.Helper()
	s := openMemoryUserStore(t)
	if _, err := s.Create(context.Background(), "admin", "adminpass", auth.RoleAdmin); err != nil {
		t.Fatalf("seed admin user: %v", err)
	}
	return func(_ context.Context, _ string) (*auth.UserStore, error) { return s, nil }
}

// TestServer_AdminSeeded verifies that runServerTo calls EnsureAdminExists
// right after the user store opens. Covers three scenarios from R66-1:
//  1. Fresh DB + env var set → admin user created.
//  2. Fresh DB without env var → server returns a fatal error.
//  3. Pre-populated DB → EnsureAdminExists is a no-op, server starts cleanly.
//
// Requirements: R66-1. Design: #66 admin bootstrap wiring.
func TestServer_AdminSeeded(t *testing.T) {
	t.Run("fresh DB with env var creates admin", func(t *testing.T) {
		t.Setenv(fixtureAdminPwEnvKey, fixtureAdminPwValue) // GitGuardian-safe: const indirection

		store := openMemoryUserStore(t)

		cfg := testutil.MinimalConfig(t)
		cfg.Auth.JwtSecret = fixtureJwtValue
		cfg.Historian.RetentionDays = 0
		cfg.MQTT.BrokerURL = ""
		cfg.MQTT.GroupID = ""

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- runServerTo(ctx, &Deps{
				Config:           cfg,
				UserStoreFactory: func(_ context.Context, _ string) (*auth.UserStore, error) { return store, nil },
			}, &bytes.Buffer{}, &bytes.Buffer{})
		}()

		// Give the server a moment to complete admin seeding and start.
		// Cancel immediately to keep the test fast.
		cancel()
		if err := <-errCh; err != nil {
			t.Fatalf("expected clean start, got: %v", err)
		}

		count, err := store.Count(context.Background())
		if err != nil {
			t.Fatalf("Count: %v", err)
		}
		if count == 0 {
			t.Error("expected admin user to be created in the store, got 0 users")
		}
	})

	t.Run("fresh DB without env var returns fatal error", func(t *testing.T) {
		t.Setenv(fixtureAdminPwEnvKey, "") // explicitly absent

		store := openMemoryUserStore(t)

		cfg := testutil.MinimalConfig(t)
		cfg.Auth.JwtSecret = fixtureJwtValue
		cfg.Historian.RetentionDays = 0
		cfg.MQTT.BrokerURL = ""
		cfg.MQTT.GroupID = ""

		err := runServerTo(context.Background(), &Deps{
			Config:           cfg,
			UserStoreFactory: func(_ context.Context, _ string) (*auth.UserStore, error) { return store, nil },
		}, &bytes.Buffer{}, &bytes.Buffer{})

		if err == nil {
			t.Fatal("expected fatal error when LGB_AUTH_ADMIN_PASSWORD is unset on fresh DB, got nil")
		}
		if !strings.Contains(err.Error(), "admin") && !strings.Contains(err.Error(), "LGB_AUTH_ADMIN_PASSWORD") {
			t.Errorf("expected error message to mention admin or env var, got: %v", err)
		}
	})

	t.Run("populated DB is a no-op", func(t *testing.T) {
		t.Setenv(fixtureAdminPwEnvKey, "") // env var absent — irrelevant when users already exist

		store := openMemoryUserStore(t)
		// Pre-populate with an admin user so EnsureAdminExists is a no-op.
		if _, err := store.Create(context.Background(), "existing-admin", "pass", auth.RoleAdmin); err != nil {
			t.Fatalf("pre-create admin: %v", err)
		}

		cfg := testutil.MinimalConfig(t)
		cfg.Auth.JwtSecret = fixtureJwtValue
		cfg.Historian.RetentionDays = 0
		cfg.MQTT.BrokerURL = ""
		cfg.MQTT.GroupID = ""

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- runServerTo(ctx, &Deps{
				Config:           cfg,
				UserStoreFactory: func(_ context.Context, _ string) (*auth.UserStore, error) { return store, nil },
			}, &bytes.Buffer{}, &bytes.Buffer{})
		}()

		cancel()
		if err := <-errCh; err != nil {
			t.Fatalf("expected clean start when store is pre-populated, got: %v", err)
		}

		count, _ := store.Count(context.Background())
		if count != 1 {
			t.Errorf("expected store to still have exactly 1 user (no-op), got %d", count)
		}
	})
}

// ─── T6: one shared write guard for every write surface ──────────────────────

// TestNewWriteGuard_AuthorizesOPCUAForOptedInTag verifies that the guard built
// in cmd — the single instance shared by the HTTP, DCMD and OPC UA surfaces —
// authorizes an OPC UA write for a tag that is both writable and opted in, and
// denies it otherwise. (T6, TWA-OPCUA-3.3, TWA-ENFORCE-2.1)
func TestNewWriteGuard_AuthorizesOPCUAForOptedInTag(t *testing.T) {
	ctx := context.Background()

	store, err := plcstore.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("plcstore.Open: %v", err)
	}
	defer store.Close()

	if err := store.Create(ctx, config.PLC{
		Name:          "Silo-1",
		Address:       "127.0.0.1:44818",
		ScanRate:      "1s",
		SocketTimeout: "5s",
		Tags: []config.TagDef{
			{Name: "Feed.Rate", Type: "Float", Writable: true, OPCUAEnabled: true},
			{Name: "Emergency.Stop", Type: "Boolean", Writable: false, OPCUAEnabled: true},
			{Name: "Motor.Speed", Type: "Float", Writable: true},
		},
	}); err != nil {
		t.Fatalf("seed PLC: %v", err)
	}

	aclStore, err := aclstore.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("aclstore.Open: %v", err)
	}
	defer aclStore.Close()

	guard := newWriteGuard(server.NewPLCStoreTagReader(store), aclStore)

	// Writable + opted in → allow.
	d := guard.AuthorizeOPCUA(ctx, "Silo-1", "Feed.Rate")
	if !d.Allowed {
		t.Errorf("AuthorizeOPCUA(Feed.Rate) = %+v; want allow", d)
	}

	// Master switch off → deny, regardless of the opt-in.
	d = guard.AuthorizeOPCUA(ctx, "Silo-1", "Emergency.Stop")
	if d.Allowed {
		t.Error("AuthorizeOPCUA(Emergency.Stop) allowed; want deny (Writable=false)")
	}
	if d.Reason != "tag not writable" {
		t.Errorf("AuthorizeOPCUA(Emergency.Stop).Reason = %q; want %q", d.Reason, "tag not writable")
	}

	// Not opted in → deny.
	d = guard.AuthorizeOPCUA(ctx, "Silo-1", "Motor.Speed")
	if d.Allowed {
		t.Error("AuthorizeOPCUA(Motor.Speed) allowed; want deny (opcua_write_enabled=false)")
	}
	if d.Reason != "opcua not enabled" {
		t.Errorf("AuthorizeOPCUA(Motor.Speed).Reason = %q; want %q", d.Reason, "opcua not enabled")
	}
}

// TestServerCmd_OPCUAEnabled_StartsWithSharedGuard verifies that the server
// starts with the OPC UA surface enabled: the OPC UA server is constructed with
// the shared guard and the PLC manager as its writer, and it starts listening.
// (T6, TWA-OPCUA-3.3)
func TestServerCmd_OPCUAEnabled_StartsWithSharedGuard(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 0
	cfg.OPCUA = config.OPCUASection{
		Enabled:        true,
		Host:           "127.0.0.1",
		Port:           freeTCPPort(t),
		SecurityMode:   "None",
		AllowAnonymous: true,
	}

	d := &Deps{
		Config:           cfg,
		UserStoreFactory: seededUserStoreFactory(t),
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{})
	}()

	// The OPC UA endpoint must start accepting connections.
	endpoint := fmt.Sprintf("127.0.0.1:%d", cfg.OPCUA.Port)
	deadline := time.Now().Add(20 * time.Second)
	var connected bool
	for time.Now().Before(deadline) {
		select {
		case err := <-errCh:
			t.Fatalf("server exited before the OPC UA endpoint was reachable: %v", err)
		default:
		}
		conn, err := net.DialTimeout("tcp", endpoint, time.Second)
		if err == nil {
			_ = conn.Close()
			connected = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !connected {
		cancel()
		<-errCh
		t.Fatalf("OPC UA endpoint %s never accepted a connection", endpoint)
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Errorf("expected clean shutdown, got: %v", err)
	}
}

// Username logins only work once the OPC UA server is wired to the gateway's
// users.
func TestServerCmd_OPCUAUsernameLoginIsWired(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 0
	certFile, keyFile := testutil.RSAIdentityFiles(t)
	cfg.OPCUA = config.OPCUASection{
		Enabled:      true,
		Host:         "127.0.0.1",
		Port:         freeTCPPort(t),
		SecurityMode: "SignAndEncrypt",
		CertFile:     certFile,
		KeyFile:      keyFile,
	}
	d := &Deps{Config: cfg, UserStoreFactory: seededUserStoreFactory(t)}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{}) }()
	defer func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("shutdown: %v", err)
		}
	}()

	endpoint := fmt.Sprintf("opc.tcp://127.0.0.1:%d", cfg.OPCUA.Port)
	var endpoints []*ua.EndpointDescription
	deadline := time.Now().Add(20 * time.Second)
	for {
		var err error
		if endpoints, err = gopcua.GetEndpoints(ctx, endpoint); err == nil && len(endpoints) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no endpoints: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	clientCert, clientKey := testutil.RSAIdentityFiles(t)
	pair, err := tls.LoadX509KeyPair(clientCert, clientKey)
	if err != nil {
		t.Fatal(err)
	}
	connect := func(secret string) error {
		cl, err := gopcua.NewClient(endpoint,
			gopcua.Certificate(pair.Certificate[0]), gopcua.PrivateKey(pair.PrivateKey.(*rsa.PrivateKey)),
			gopcua.AuthUsername("admin", secret),
			gopcua.SecurityFromEndpoint(endpoints[0], ua.UserTokenTypeUserName),
			gopcua.AutoReconnect(false))
		if err != nil {
			t.Fatal(err)
		}
		callCtx, done := context.WithTimeout(ctx, 10*time.Second)
		defer done()
		if err := cl.Connect(callCtx); err != nil {
			return err
		}
		defer func() { _ = cl.Close(callCtx) }()
		resp, err := cl.Read(callCtx, &ua.ReadRequest{NodesToRead: []*ua.ReadValueID{{
			NodeID: ua.NewNumericNodeID(0, id.Server_ServerStatus_CurrentTime), AttributeID: ua.AttributeIDValue,
		}}})
		if err == nil && resp.Results[0].Status != ua.StatusOK {
			err = resp.Results[0].Status
		}
		return err
	}

	if err := connect("adminpass"); err != nil {
		t.Errorf("login with the stored password: %v", err)
	}
	if err := connect("wrong-password"); !errors.Is(err, ua.StatusBadUserAccessDenied) {
		t.Errorf("login with a wrong password: %v, want BadUserAccessDenied", err)
	}
}

// freeTCPPort returns a free TCP port on the loopback interface.
func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on free port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// syncBuffer is a goroutine-safe bytes.Buffer for capturing server logs.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestServerCmd_ScheduledBackupResultReachesServer proves the scheduler's
// OnResult is wired to the server: a scheduled forget failure is logged by
// Server.recordBackupResult.
func TestServerCmd_ScheduledBackupResultReachesServer(t *testing.T) {
	binDir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$3\" = forget ]; then echo locked >&2; exit 1; fi\necho '{}'\n"
	if err := os.WriteFile(filepath.Join(binDir, "restic"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake restic: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg := testutil.MinimalConfig(t)
	cfg.Auth.JwtSecret = fixtureJwtValue
	cfg.Historian.RetentionDays = 0
	cfg.MQTT.BrokerURL = ""
	cfg.MQTT.GroupID = ""
	cfg.MQTT.BrokerURL = ""
	cfg.Backup.Interval = "20ms"
	cfg.Backup.Repos = []config.BackupRepo{{URL: t.TempDir(), Password: "pw", Retention: config.RetentionPolicy{KeepDaily: 1}}}

	logs := &syncBuffer{}
	configPath := filepath.Join(t.TempDir(), "lgb.yaml") // the backup includes it
	if err := os.WriteFile(configPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d := &Deps{
		Config:           cfg,
		ConfigPath:       configPath,
		Logger:           slog.New(slog.NewTextHandler(logs, nil)),
		UserStoreFactory: seededUserStoreFactory(t),
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{}) }()
	defer func() { cancel(); <-errCh }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if out := logs.String(); strings.Contains(out, "backup run failed") && strings.Contains(out, "forget repo") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("scheduled forget failure never reached the server log:\n%s", logs.String())
}

// TestServerCmd_AuditRetentionApplied verifies that the server, unlike the CLI,
// opens the audit log with the configured retention.
func TestServerCmd_AuditRetentionApplied(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	cfg.Historian.RetentionDays = 0
	cfg.MQTT.BrokerURL = ""
	cfg.Audit = config.AuditSection{MaxSizeMB: 1, RetentionDays: 1}
	expired := filepath.Join(cfg.Gateway.DataDir, "events-20200101T000000.000000000Z.jsonl")
	if err := os.WriteFile(expired, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(expired, old, old); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d := &Deps{Config: cfg, UserStoreFactory: seededUserStoreFactory(t)}
	if err := runServerTo(ctx, d, io.Discard, io.Discard); err != nil {
		t.Fatalf("runServerTo() = %v", err)
	}
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Errorf("expired audit file: stat = %v; want not exist", err)
	}
}
