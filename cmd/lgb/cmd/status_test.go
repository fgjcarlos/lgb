// status_test.go — tests for the status subcommand.
//
// Requirements: MVP-FND-1.5.
package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/health"
)

func TestStatusCmd(t *testing.T) {
	up := httptest.NewServer(health.Handler())
	defer up.Close()
	upTLS := httptest.NewTLSServer(health.Handler())
	defer upTLS.Close()
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	stopped := httptest.NewServer(health.Handler())
	stopped.Close()

	for _, tc := range []struct {
		name, url, want string
	}{
		{"running", up.URL, "ok"},
		{"running with TLS", upTLS.URL, "ok"},
		{"another program on the port", other.URL, "down"},
		{"stopped", stopped.URL, "down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme, addr, _ := strings.Cut(tc.url, "://")
			d := &Deps{Config: &config.Config{Server: config.ServerSection{HTTPAddr: addr, TLSEnabled: scheme == "https"}}}
			var buf bytes.Buffer
			err := runStatusToWriter(d, &buf)
			if (err == nil) != (tc.want == "ok") {
				t.Errorf("error = %v; want status %s", err, tc.want)
			}
			var out statusOutput
			if jsonErr := json.Unmarshal(buf.Bytes(), &out); jsonErr != nil {
				t.Fatalf("output is not valid JSON: %v — got: %q", jsonErr, buf.String())
			}
			if out.Status != tc.want {
				t.Errorf("status = %q; want %q", out.Status, tc.want)
			}
		})
	}
}

func TestHealthURL(t *testing.T) {
	for addr, want := range map[string]string{
		":8080":        "http://127.0.0.1:8080/health",
		"0.0.0.0:80":   "http://127.0.0.1:80/health",
		"[::]:80":      "http://[::1]:80/health",
		"10.0.0.5:80":  "http://10.0.0.5:80/health",
		"localhost:80": "http://localhost:80/health",
	} {
		if got, err := healthURL(config.ServerSection{HTTPAddr: addr}); err != nil || got != want {
			t.Errorf("healthURL(%q) = %q, %v; want %q", addr, got, err, want)
		}
	}
}
