package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

// readyTimeout bounds each database check of /readyz.
const readyTimeout = 2 * time.Second

type readyCheck struct {
	name string
	ping func(context.Context) error
}

func (s *Server) readyChecks() []readyCheck {
	var checks []readyCheck
	if s.histStore != nil {
		checks = append(checks, readyCheck{"historian", s.histStore.Ping})
	}
	if s.plcStore != nil {
		checks = append(checks, readyCheck{"plcs", s.plcStore.Ping})
	}
	if s.aclStore != nil {
		checks = append(checks, readyCheck{"acl", s.aclStore.Ping})
	}
	if s.userStore != nil {
		checks = append(checks, readyCheck{"users", s.userStore.Ping})
	}
	return checks
}

// failedReadyChecks returns the names of the databases that answered with an
// error. Each store has a single connection, so a timeout means that it is busy,
// for example with a backup snapshot: that does not count as a failure.
func failedReadyChecks(ctx context.Context, log *slog.Logger, checks []readyCheck, timeout time.Duration) []string {
	var failed []string
	for _, c := range checks {
		pingCtx, cancel := context.WithTimeout(ctx, timeout)
		err := c.ping(pingCtx)
		cancel()
		if err == nil || errors.Is(err, context.DeadlineExceeded) {
			continue
		}
		log.Error("database does not answer", "component", "readyz", "database", c.name, "err", err)
		failed = append(failed, c.name)
	}
	return failed
}

// handleReadyz answers 503 with the failed databases when one does not answer
// (#196). PLC and broker outages do not count: the gateway recovers from them on
// its own, and /metrics reports them. The endpoint is public, so the cause of a
// failure goes to the log only.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	failed := failedReadyChecks(r.Context(), s.log, s.readyChecks(), readyTimeout)
	if len(failed) > 0 {
		writeJSON(w, http.StatusServiceUnavailable, struct {
			Status string   `json:"status"`
			Failed []string `json:"failed"`
		}{Status: "unavailable", Failed: failed})
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Status string `json:"status"`
	}{Status: "ok"})
}
