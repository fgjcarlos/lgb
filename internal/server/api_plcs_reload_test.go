package server

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/plcstore"
)

// reloadLog records which component was reloaded, in order, with which PLCs.
type reloadLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *reloadLog) add(who string, cfg *config.Config) {
	for _, p := range cfg.PLCs {
		who += " " + p.Name
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, who)
}

type loggingSparkplugNode struct{ log *reloadLog }

func (n loggingSparkplugNode) Start(context.Context) error { return nil }
func (n loggingSparkplugNode) Stop() error                 { return nil }
func (n loggingSparkplugNode) Reload(cfg *config.Config)   { n.log.add("sparkplug", cfg) }

type loggingPLCManager struct {
	fakePLCManager
	log *reloadLog
}

func (m *loggingPLCManager) Reload(_ context.Context, cfg *config.Config) error {
	m.log.add("plc", cfg)
	return nil
}

// TestPLCCRUD_ReloadsSparkplugBeforeWorkers: a PLC created or deleted through
// the API reaches the Sparkplug node, and does so before its worker runs, so no
// DDATA precedes the DBIRTH.
func TestPLCCRUD_ReloadsSparkplugBeforeWorkers(t *testing.T) {
	store, err := plcstore.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open plcstore: %v", err)
	}
	defer store.Close()
	tokens := auth.NewTokenService("test-secret-32bytes-long!!", time.Hour)
	log := &reloadLog{}
	_, baseURL, stop := startAPITestServerWithPLCStore(t, &loggingPLCManager{log: log},
		Opts{AuthTokens: tokens, SpNode: loggingSparkplugNode{log}}, store)
	defer stop()
	tok, _ := tokens.Issue(1, "admin", auth.RoleAdmin)

	for _, step := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodPost, "/api/plcs", `{"name":"line1","address":"10.0.0.1","scan_rate":"1s","tags":[]}`, http.StatusCreated},
		{http.MethodDelete, "/api/plcs/line1", "", http.StatusNoContent},
	} {
		resp := doRequest(t, step.method, baseURL+step.path, step.body, tok)
		resp.Body.Close()
		if resp.StatusCode != step.status {
			t.Fatalf("%s: status %d; want %d", step.method, resp.StatusCode, step.status)
		}
	}

	log.mu.Lock()
	defer log.mu.Unlock()
	if want := []string{"sparkplug line1", "plc line1", "sparkplug", "plc"}; !slices.Equal(log.calls, want) {
		t.Fatalf("reloads = %q; want %q", log.calls, want)
	}
}
