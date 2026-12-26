package doctor

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fgjcarlos/lgb/internal/aclstore"
	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/plcstore"
	"github.com/fgjcarlos/lgb/internal/testutil"
)

func runStaleCheck(t *testing.T, dir string) Result {
	t.Helper()
	cfg := testutil.MinimalConfig(t)
	cfg.Gateway.DataDir = dir
	for _, c := range Default(cfg).Checks() {
		if c.Name() == "acl-stale-rules" {
			return c.Run(context.Background())
		}
	}
	t.Fatal("acl-stale-rules is not registered")
	return Result{}
}

func writeRules(t *testing.T, dir string, tags ...string) {
	t.Helper()
	ctx := context.Background()
	s, err := aclstore.Open(ctx, filepath.Join(dir, "acl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, tag := range tags {
		if err := s.CreateRule(ctx, aclstore.ACLRule{Role: "operator", PLC: "p1", Tag: tag}); err != nil {
			t.Fatal(err)
		}
	}
}

func writePLC(t *testing.T, dir string) {
	t.Helper()
	ctx := context.Background()
	s, err := plcstore.Open(ctx, filepath.Join(dir, "plcs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Create(ctx, config.PLC{Name: "p1", Address: "127.0.0.1", Tags: []config.TagDef{{Name: "t1", Type: "Float"}}}); err != nil {
		t.Fatal(err)
	}
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("%s must not be created (stat: %v)", path, err)
	}
}

func TestStaleRulesCheckCreatesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	if got := runStaleCheck(t, dir); got.Status != StatusPass {
		t.Errorf("no data dir: %+v", got)
	}
	assertAbsent(t, dir)

	dir = t.TempDir()
	writeRules(t, dir, "t1")
	if got := runStaleCheck(t, dir); got.Status != StatusPass {
		t.Errorf("no plcs.db: %+v", got)
	}
	assertAbsent(t, filepath.Join(dir, "plcs.db"))

	dir = t.TempDir()
	writePLC(t, dir)
	if got := runStaleCheck(t, dir); got.Status != StatusPass {
		t.Errorf("no acl.db: %+v", got)
	}
	assertAbsent(t, filepath.Join(dir, "acl.db"))
}

func TestStaleRulesCheckCounts(t *testing.T) {
	// Characters that mean something in a file: URI.
	dir := filepath.Join(t.TempDir(), "a b mode=rwc#%41")
	writePLC(t, dir)
	writeRules(t, dir, "t1")
	if got := runStaleCheck(t, dir); got.Status != StatusPass || got.Message != "no stale write rules" {
		t.Fatalf("live rules only: %+v", got)
	}

	writeRules(t, dir, "removed", "other")
	before := readDB(t, dir)
	got := runStaleCheck(t, dir)
	if got.Status != StatusWarn || !strings.HasPrefix(got.Message, "2 stale write rules") {
		t.Fatalf("two stale rules: %+v", got)
	}
	if !bytes.Equal(before, readDB(t, dir)) {
		t.Error("the check modified a database")
	}
}

func readDB(t *testing.T, dir string) []byte {
	t.Helper()
	var all []byte
	for _, name := range []string{"acl.db", "plcs.db"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, data...)
	}
	return all
}

func TestStaleRulesCheckUnreadableDatabaseWarns(t *testing.T) {
	for _, broken := range []string{"acl.db", "plcs.db"} {
		dir := t.TempDir()
		writePLC(t, dir)
		writeRules(t, dir, "t1")
		if err := os.WriteFile(filepath.Join(dir, broken), bytes.Repeat([]byte("not sqlite "), 100), 0o600); err != nil {
			t.Fatal(err)
		}
		got := runStaleCheck(t, dir)
		if got.Status != StatusWarn || !strings.Contains(got.Message, broken) {
			t.Errorf("damaged %s: %+v", broken, got)
		}
	}
}
