package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// readyTimeout bounds the database checks of /readyz. Probes often give up after
// one second.
const readyTimeout = 800 * time.Millisecond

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
// for example with a backup snapshot: that logs a warning but is not a failure.
func failedReadyChecks(ctx context.Context, log *slog.Logger, checks []readyCheck, timeout time.Duration) []string {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	errs := make([]error, len(checks))
	var wg sync.WaitGroup
	for i, c := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = c.ping(ctx)
		}()
	}
	wg.Wait()

	var failed []string
	for i, c := range checks {
		err := errs[i]
		switch {
		case err == nil, errors.Is(err, context.Canceled): // canceled: the client hung up
		case errors.Is(err, context.DeadlineExceeded):
			log.Warn("database is busy", "component", "readyz", "database", c.name)
		default:
			log.Error("database does not answer", "component", "readyz", "database", c.name, "err", err)
			failed = append(failed, c.name)
		}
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
