package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/aclstore"
	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/historian"
	"github.com/fgjcarlos/lgb/internal/plcstore"
	"github.com/fgjcarlos/lgb/internal/testutil"
)

// #196: /readyz answers 503 and names the database that stopped answering.
func TestReadyz_ReportsEachDatabase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	hist, err := historian.Open(ctx, filepath.Join(dir, "lgb.db"), historian.Options{})
	if err != nil {
		t.Fatal(err)
	}
	plcs, err := plcstore.Open(ctx, filepath.Join(dir, "plcs.db"))
	if err != nil {
		t.Fatal(err)
	}
	acl, err := aclstore.Open(ctx, filepath.Join(dir, "acl.db"))
	if err != nil {
		t.Fatal(err)
	}
	users, err := auth.OpenUserStore(ctx, filepath.Join(dir, "users.db"))
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	srv := New(testutil.MinimalConfig(t), slog.New(slog.NewTextHandler(&logs, nil)), nil,
		Opts{HistStore: hist, PLCStore: plcs, ACLStore: acl, UserStore: users})

	get := func() (int, string) {
		rec := httptest.NewRecorder()
		srv.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	if code, body := get(); code != http.StatusOK || body != `{"status":"ok"}` {
		t.Fatalf("all databases open: got %d %s", code, body)
	}

	var failed []string
	for _, db := range []struct {
		name  string
		close func() error
	}{{"historian", hist.Close}, {"plcs", plcs.Close}, {"acl", acl.Close}, {"users", users.Close}} {
		if err := db.close(); err != nil {
			t.Fatal(err)
		}
		failed = append(failed, `"`+db.name+`"`)
		want := `{"status":"unavailable","failed":[` + strings.Join(failed, ",") + `]}`
		if code, body := get(); code != http.StatusServiceUnavailable || body != want {
			t.Errorf("%s closed: got %d %s, want 503 %s", db.name, code, body, want)
		}
		if !strings.Contains(logs.String(), "database="+db.name) {
			t.Errorf("the failure of %s is not logged", db.name)
		}
	}
}

// A backup snapshot holds the only connection of the historian for as long as it
// takes: the gateway stays ready.
func TestReadyz_BusyDatabaseIsReady(t *testing.T) {
	busy := readyCheck{"historian", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}
	broken := readyCheck{"plcs", func(context.Context) error { return errors.New("disk I/O error") }}
	var logs bytes.Buffer
	got := failedReadyChecks(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), []readyCheck{busy, broken}, time.Millisecond)
	if !slices.Equal(got, []string{"plcs"}) {
		t.Errorf("failed = %v; want [plcs]", got)
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "database=historian") {
		t.Errorf("the busy database leaves no warning: %s", logs.String())
	}
}

// Several busy databases must not add up to more than a probe waits.
func TestReadyz_ChecksRunTogether(t *testing.T) {
	var started sync.WaitGroup
	started.Add(2)
	meet := func(ctx context.Context) error {
		started.Done()
		both := make(chan struct{})
		go func() { started.Wait(); close(both) }()
		select {
		case <-both:
			return nil
		case <-ctx.Done():
			return errors.New("the other check did not start")
		}
	}
	got := failedReadyChecks(context.Background(), testutil.NewLogger(t), []readyCheck{{"a", meet}, {"b", meet}}, time.Second)
	if len(got) != 0 {
		t.Errorf("failed = %v; want none", got)
	}
}

// A prober that hangs up says nothing about the databases.
func TestReadyz_CancelledRequestIsNotAFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	busy := readyCheck{"historian", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}
	var logs bytes.Buffer
	got := failedReadyChecks(ctx, slog.New(slog.NewTextHandler(&logs, nil)), []readyCheck{busy}, time.Second)
	if len(got) != 0 || logs.Len() != 0 {
		t.Errorf("failed = %v, logs = %q; want none", got, logs.String())
	}
}
