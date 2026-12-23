// status.go — lgb status subcommand.
//
// Asks the gateway running on this machine for its health and prints it as
// JSON. Exits 1 when it does not answer.
// Requirements: MVP-FND-1.5.
package cmd

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/spf13/cobra"

	"github.com/fgjcarlos/lgb/internal/config"
)

// statusOutput is the JSON printed by lgb status.
type statusOutput struct {
	Status string `json:"status"` // "ok" or "down"
	URL    string `json:"url"`
	Error  string `json:"error,omitempty"`
}

// NewStatusCmd returns the status subcommand.
func NewStatusCmd(d *Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Check that the gateway on this machine is running",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStatusToWriter(d, cmd.OutOrStdout())
		},
	}
}

// runStatusToWriter writes the status JSON to w and returns an error when the
// gateway is down. Called by RunE and tests.
func runStatusToWriter(d *Deps, w io.Writer) error {
	url, err := healthURL(d.Config.Server)
	if err != nil {
		return err
	}
	out := statusOutput{Status: "ok", URL: url}
	healthErr := checkHealth(url)
	if healthErr != nil {
		out.Status, out.Error = "down", healthErr.Error()
	}
	if err := json.NewEncoder(w).Encode(out); err != nil {
		return err
	}
	if healthErr != nil {
		return fmt.Errorf("status: gateway is down: %w", healthErr)
	}
	return nil
}

// healthURL returns the /health URL of the gateway configured by s, replacing
// an address that listens on every interface with loopback.
func healthURL(s config.ServerSection) (string, error) {
	host, port, err := net.SplitHostPort(s.HTTPAddr)
	if err != nil {
		return "", fmt.Errorf("status: server.httpAddr: %w", err)
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
		if ip != nil && ip.To4() == nil {
			host = "::1"
		}
	}
	scheme := "http"
	if s.TLSEnabled {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(host, port) + "/health", nil
}

func checkHealth(url string) error {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			// The certificate names the public host, not the local address used
			// here. The request carries no secrets.
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		},
	}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	var health struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&health); err != nil || resp.StatusCode != http.StatusOK || health.Status != "ok" {
		return fmt.Errorf("unexpected answer from %s: HTTP %d", url, resp.StatusCode)
	}
	return nil
}
