package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/fgjcarlos/lgb/internal/auth"
)

// The HTTP and OPC UA logins share one limiter.
func TestOPCUALogin_SharesTheLockoutWithHTTP(t *testing.T) {
	ctx := context.Background()
	const addr = "192.0.2.1:1000"

	t.Run("OPC UA failures lock HTTP", func(t *testing.T) {
		srv, _ := newLimitTestServer(t)
		for i := range loginMaxFailures {
			if _, err := srv.LoginOPCUA(ctx, "alice", "wrong", addr); !errors.Is(err, auth.ErrUserNotFound) {
				t.Fatalf("failure %d: %v", i+1, err)
			}
		}
		expectStatus(t, loginFrom(srv, addr, "alice", "secret"), http.StatusTooManyRequests, "HTTP after OPC UA failures")
		if _, err := srv.LoginOPCUA(ctx, "alice", "secret", addr); err == nil {
			t.Error("OPC UA login of a locked user succeeded")
		}
	})

	t.Run("HTTP failures lock OPC UA", func(t *testing.T) {
		srv, _ := newLimitTestServer(t)
		for i := range loginMaxFailures {
			expectStatus(t, loginFrom(srv, addr, "alice", "wrong"), http.StatusUnauthorized, fmt.Sprintf("failure %d", i+1))
		}
		if _, err := srv.LoginOPCUA(ctx, "alice", "secret", "192.0.2.9:2"); !errors.Is(err, errLoginRefused) {
			t.Errorf("OPC UA after HTTP failures: %v", err)
		}
	})

	t.Run("the IP limit counts both", func(t *testing.T) {
		srv, _ := newLimitTestServer(t)
		for i := range loginIPLimit {
			_, _ = srv.LoginOPCUA(ctx, fmt.Sprintf("u%d", i), "wrong", addr)
		}
		expectStatus(t, loginFrom(srv, addr, "alice", "secret"), http.StatusTooManyRequests, "HTTP from a limited address")
		if _, err := srv.LoginOPCUA(ctx, "alice", "secret", "192.0.2.1:2000"); !errors.Is(err, errLoginRefused) {
			t.Errorf("OPC UA from a limited address: %v", err)
		}
		if _, err := srv.LoginOPCUA(ctx, "alice", "secret", "192.0.2.9:1"); err != nil {
			t.Errorf("another address: %v", err)
		}
	})
}

func TestOPCUALogin_AuditsWithSource(t *testing.T) {
	ctx := context.Background()
	const addr, wrong = "192.0.2.1:1000", "not-the-password-77"
	srv, _ := newLimitTestServer(t)
	audit, err := auth.OpenAuditLogger(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = audit.Close() })
	srv.auditLog = audit

	if _, err := srv.LoginOPCUA(ctx, "alice", "secret", addr); err != nil {
		t.Fatal(err)
	}
	for range loginMaxFailures + 1 {
		_, _ = srv.LoginOPCUA(ctx, "alice", wrong, addr)
	}

	events, _, err := srv.auditLog.Query(ctx, auth.AuditQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, e := range events {
		got[e.Action+" / "+e.Detail]++
		if e.Username != "alice" || e.IP != addr {
			t.Errorf("event = %+v", e)
		}
		if strings.Contains(e.Username+e.Detail, wrong) || strings.Contains(e.Detail, "secret") {
			t.Errorf("password in event %+v", e)
		}
	}
	want := map[string]int{
		"login / source=opcua":                            1,
		"login_failed / invalid credentials source=opcua": loginMaxFailures,
		"login_failed / locked out source=opcua":          1,
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("events %q = %d, want %d (all: %v)", k, got[k], n, got)
		}
	}
}

// A store fault refuses the login without counting against the user.
func TestOPCUALogin_StoreFaultIsNotCounted(t *testing.T) {
	srv, _ := newLimitTestServer(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for range loginMaxFailures + 2 {
		_, err := srv.LoginOPCUA(cancelled, "alice", "secret", "192.0.2.1:1")
		if err == nil || errors.Is(err, auth.ErrUserNotFound) {
			t.Fatalf("login with a failing store: %v", err)
		}
	}
	if _, err := srv.LoginOPCUA(context.Background(), "alice", "secret", "192.0.2.1:1"); err != nil {
		t.Errorf("login after store faults: %v", err)
	}
}
