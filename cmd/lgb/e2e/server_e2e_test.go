//go:build e2e

// Package e2e — server end-to-end test.
//
// Spawns the pre-built binary, waits for /health, signs in, then sends SIGTERM
// and asserts a clean exit.
//
// Requirements: MVP-FND-1.3. Design: §17.
package e2e

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// GitGuardian-safe: use const indirection for credential env var values.
const (
	e2eJwtFixture     = "e2e-fixture-jwt"
	e2eJwtEnvKey      = "LGB_AUTH_JWTSECRET"
	e2eAdminPwFixture = "e2e-fixture-admin-password"
	e2eAdminPwEnvKey  = "LGB_AUTH_ADMIN_PASSWORD"
)

// TestE2E_ServerHealthAndSIGTERM starts the server on an empty data directory,
// signs in with the bootstrap admin, then sends SIGTERM and asserts exit 0.
// (MVP-FND-1.3, MVP-FND-1.9)
func TestE2E_ServerHealthAndSIGTERM(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	var output bytes.Buffer // read only after the process has exited
	cmd := exec.Command(lgbBin(t), "--config", sampleYAML(t), "server")
	cmd.Env = append(os.Environ(),
		fmt.Sprintf("%s=%s", e2eJwtEnvKey, e2eJwtFixture),
		fmt.Sprintf("%s=%s", e2eAdminPwEnvKey, e2eAdminPwFixture),
		"LGB_SERVER_HTTPADDR="+addr,
		"LGB_GATEWAY_DATADIR="+t.TempDir(),
	)
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start lgb server: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	fail := func(format string, args ...any) {
		t.Helper()
		if cmd.Process.Kill() == nil {
			<-exited
		}
		t.Fatalf(format+"\nserver output:\n%s", append(args, output.String())...)
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/health")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		select {
		case err := <-exited:
			t.Fatalf("server exited during startup: %v\nserver output:\n%s", err, output.String())
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			fail("server /health did not return 200 within 15s")
		}
	}

	resp, err := http.Post("http://"+addr+"/api/auth/login", "application/json",
		strings.NewReader(fmt.Sprintf(`{"username":"admin","password":%q}`, e2eAdminPwFixture)))
	if err != nil {
		fail("login: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fail("login with the bootstrap admin = %d; want 200", resp.StatusCode)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		fail("SIGTERM failed: %v", err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("expected clean exit (code 0), got: %v\nserver output:\n%s", err, output.String())
		}
	case <-time.After(10 * time.Second):
		fail("server did not exit within 10s after SIGTERM")
	}
}
