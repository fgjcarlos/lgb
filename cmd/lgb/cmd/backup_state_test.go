package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/aclstore"
	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/backup"
	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/historian"
	"github.com/fgjcarlos/lgb/internal/plcstore"
	"github.com/fgjcarlos/lgb/internal/sqlutil"
)

// Characters that break a naive SQLite DSN or URI.
const awkwardDirName = "data dir?%20'#"

var (
	sampleTime   = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	rotatedMtime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
)

const rotatedAudit = "events-20260102T030405.000000000Z.jsonl"

// installCopyingRestic puts on PATH a restic that keeps the backed-up paths in
// its repository under their absolute path, as restic does, and restores them.
// It copies the first snapshot only, then marks the repository with "done".
func installCopyingRestic(t *testing.T) {
	t.Helper()
	script := `#!/bin/sh
repo=$2
case $3 in
backup)
	[ -e "$repo/done" ] && { echo '{}'; exit 0; }
	shift 3
	for p; do
		[ "$p" = --json ] && continue
		mkdir -p "$repo/files$(dirname "$p")" && cp -Rp "$p" "$repo/files$(dirname "$p")/" || exit 1
	done
	touch "$repo/done" ;;
restore) mkdir -p "$6" && cp -Rp "$repo/files/." "$6/" || exit 1 ;;
esac
echo '{}'
`
	binDir := t.TempDir()
	// Under ForkLock so no concurrent fork inherits the write fd (ETXTBSY).
	syscall.ForkLock.Lock()
	err := os.WriteFile(filepath.Join(binDir, "restic"), []byte(script), 0o755)
	syscall.ForkLock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// seedState fills dataDir with one record in every store and two audit files.
func seedState(t *testing.T, dataDir string) {
	t.Helper()
	ctx := context.Background()
	must(t, os.MkdirAll(dataDir, 0o700))

	hist, err := historian.Open(ctx, filepath.Join(dataDir, "lgb.db"), historian.Options{})
	must(t, err)
	must(t, hist.InsertBatch(ctx, []historian.Sample{{PLCName: "line1", Tag: "Temp", Timestamp: sampleTime, Value: 21.5}}))
	must(t, hist.Close())

	plcs, err := plcstore.Open(ctx, filepath.Join(dataDir, "plcs.db"))
	must(t, err)
	must(t, plcs.Create(ctx, config.PLC{Name: "line1", Address: "10.0.0.1", Tags: []config.TagDef{{Name: "Temp", Type: "REAL", Writable: true}}}))
	must(t, plcs.Close())

	acl, err := aclstore.Open(ctx, filepath.Join(dataDir, "acl.db"))
	must(t, err)
	must(t, acl.CreateRule(ctx, aclstore.ACLRule{Role: "operator", PLC: "line1", Tag: "Temp", AllowWrite: true}))
	must(t, acl.Close())

	users, err := auth.OpenUserStore(ctx, filepath.Join(dataDir, "users.db"))
	must(t, err)
	_, err = users.Create(ctx, "alice", "alice-password", auth.RoleAdmin)
	must(t, err)
	must(t, users.Close())

	rotated := filepath.Join(dataDir, rotatedAudit)
	must(t, os.WriteFile(rotated, []byte(`{"timestamp":"2026-01-02T03:04:05Z","action":"old.event"}`+"\n"), 0o600))
	must(t, os.Chtimes(rotated, rotatedMtime, rotatedMtime))
	audit, err := auth.OpenAuditLogger(dataDir)
	must(t, err)
	must(t, audit.Log(auth.AuditEvent{Action: "new.event"}))
	must(t, audit.Close())
}

func writeBackupConfig(t *testing.T, path, dataDir, repo string, retentionDays int) {
	t.Helper()
	// %q is a valid double-quoted YAML scalar for these paths.
	must(t, os.WriteFile(path, fmt.Appendf(nil, `gateway:
  dataDir: %q
historian:
  retentionDays: %d
backup:
  repos:
    - url: %q
      password: repo-password
`, dataDir, retentionDays, repo), 0o600))
}

func runBackupCLI(t *testing.T, cfgPath string) error {
	t.Helper()
	root, _, _, _ := newTestRoot(t)
	root.SetArgs([]string{"--config", cfgPath, "backup", "run"})
	return root.Execute()
}

// snapshotFiles lists what a repository holds for dataDir.
func snapshotFiles(t *testing.T, repo, dataDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(repo, "files", dataDir, "backup-tmp"))
	must(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

var fullSnapshot = []string{"acl.db", rotatedAudit, "events.jsonl", "lgb.db", "lgb.yaml", "plcs.db", "users.db"}

// checkRestoredState reads every store and the configuration of a restored host.
func checkRestoredState(t *testing.T, dataDir, cfgPath string) {
	t.Helper()
	ctx := context.Background()

	hist, err := historian.Open(ctx, filepath.Join(dataDir, "lgb.db"), historian.Options{})
	must(t, err)
	defer func() { _ = hist.Close() }()
	samples, err := hist.Query(ctx, historian.Query{PLCName: "line1", Tag: "Temp"})
	must(t, err)
	if len(samples) != 1 || samples[0].Value != "21.5" || !samples[0].Timestamp.Equal(sampleTime) {
		t.Errorf("restored samples = %+v", samples)
	}

	plcs, err := plcstore.Open(ctx, filepath.Join(dataDir, "plcs.db"))
	must(t, err)
	defer func() { _ = plcs.Close() }()
	p, err := plcs.Get(ctx, "line1")
	must(t, err)
	if len(p.Tags) != 1 || p.Tags[0].Name != "Temp" || !p.Tags[0].Writable {
		t.Errorf("restored PLC = %+v", p)
	}

	acl, err := aclstore.Open(ctx, filepath.Join(dataDir, "acl.db"))
	must(t, err)
	defer func() { _ = acl.Close() }()
	ok, err := acl.CanWrite(ctx, "operator", "line1", "Temp")
	must(t, err)
	if !ok {
		t.Error("restored write rule is missing")
	}

	users, err := auth.OpenUserStore(ctx, filepath.Join(dataDir, "users.db"))
	must(t, err)
	defer func() { _ = users.Close() }()
	if _, err := users.Authenticate(ctx, "alice", "alice-password"); err != nil {
		t.Errorf("restored user cannot sign in: %v", err)
	}

	audit, err := auth.OpenAuditLogger(dataDir)
	must(t, err)
	defer func() { _ = audit.Close() }()
	events, _, err := audit.Query(ctx, auth.AuditQuery{Limit: 10})
	must(t, err)
	var actions []string
	for _, e := range events {
		actions = append(actions, e.Action)
	}
	if !slices.Equal(actions, []string{"new.event", "old.event"}) {
		t.Errorf("restored audit actions = %v", actions)
	}
	info, err := os.Stat(filepath.Join(dataDir, rotatedAudit))
	must(t, err)
	if !info.ModTime().Equal(rotatedMtime) {
		t.Errorf("rotated audit mtime = %v, want %v", info.ModTime(), rotatedMtime)
	}

	cfg, err := config.Load(cfgPath)
	must(t, err)
	if len(cfg.Backup.Repos) != 1 || cfg.Backup.Repos[0].Password != "repo-password" {
		t.Errorf("restored config repos = %+v", cfg.Backup.Repos)
	}
}

// documentedCopy runs the copy commands of docs/backup-restore.md on a clean host.
func documentedCopy(t *testing.T, restored, dataDir, cfgPath string) {
	t.Helper()
	must(t, os.MkdirAll(dataDir, 0o700))
	out, err := exec.Command("sh", "-c", `cp -p "$1"/*.db "$1"/events*.jsonl "$2"/ && cp -p "$1"/lgb.yaml "$3"`,
		"sh", restored, dataDir, cfgPath).CombinedOutput()
	if err != nil {
		t.Fatalf("copy: %v: %s", err, out)
	}
}

func TestBackupRun_RestoresFullStateOnCleanHost(t *testing.T) {
	for _, retentionDays := range []int{90, 0} {
		t.Run(fmt.Sprintf("retentionDays=%d", retentionDays), func(t *testing.T) {
			installCopyingRestic(t)
			base := t.TempDir()
			dataDir := filepath.Join(base, awkwardDirName)
			repo := filepath.Join(base, "repo")
			cfgPath := filepath.Join(base, "gateway.yaml")
			seedState(t, dataDir)
			writeBackupConfig(t, cfgPath, dataDir, repo, retentionDays)
			// Left by an earlier version: it must not reach the repository.
			tmp := filepath.Join(dataDir, "backup-tmp")
			must(t, os.MkdirAll(tmp, 0o755))
			must(t, os.WriteFile(filepath.Join(tmp, "lgb-snapshot.db"), []byte("stale"), 0o644))

			must(t, runBackupCLI(t, cfgPath))

			if got := snapshotFiles(t, repo, dataDir); !slices.Equal(got, fullSnapshot) {
				t.Fatalf("snapshot holds %v, want %v", got, fullSnapshot)
			}
			info, err := os.Stat(tmp)
			must(t, err)
			if info.Mode().Perm() != 0o700 {
				t.Errorf("backup-tmp mode = %v, want 0700", info.Mode().Perm())
			}
			for _, name := range fullSnapshot {
				info, err := os.Stat(filepath.Join(tmp, name))
				must(t, err)
				if info.Mode().Perm() != 0o600 {
					t.Errorf("%s mode = %v, want 0600", name, info.Mode().Perm())
				}
			}

			dest := filepath.Join(base, "restore")
			mgr := backup.NewManager(nil, []backup.Repository{{URL: repo, Password: "repo-password"}})
			must(t, mgr.Restore(context.Background(), 0, "abcdef12", dest))
			newDataDir := filepath.Join(base, "new host", "data")
			newCfg := filepath.Join(base, "new host", "lgb.yaml")
			documentedCopy(t, filepath.Join(dest, dataDir, "backup-tmp"), newDataDir, newCfg)
			checkRestoredState(t, newDataDir, newCfg)
		})
	}
}

func TestBackupRun_AbsentDatabaseIsLeftOut(t *testing.T) {
	installCopyingRestic(t)
	base := t.TempDir()
	dataDir, repo, cfgPath := filepath.Join(base, "data"), filepath.Join(base, "repo"), filepath.Join(base, "lgb.yaml")
	writeBackupConfig(t, cfgPath, dataDir, repo, 90)
	must(t, os.MkdirAll(dataDir, 0o700))
	plcs, err := plcstore.Open(context.Background(), filepath.Join(dataDir, "plcs.db"))
	must(t, err)
	must(t, plcs.Close())

	must(t, runBackupCLI(t, cfgPath))

	if got, want := snapshotFiles(t, repo, dataDir), []string{"lgb.yaml", "plcs.db"}; !slices.Equal(got, want) {
		t.Errorf("snapshot holds %v, want %v", got, want)
	}
	for _, name := range []string{"lgb.db", "acl.db", "users.db", "events.jsonl"} {
		if _, err := os.Stat(filepath.Join(dataDir, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s was created in the data directory (stat: %v)", name, err)
		}
	}
}

func TestBackupRun_UnreadableConfigFails(t *testing.T) {
	installCopyingRestic(t)
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	cfg := &config.Config{
		Gateway: config.GatewaySection{DataDir: base},
		Backup:  config.BackupSection{Repos: []config.BackupRepo{{URL: repo, Password: "pw"}}},
	}
	d := &Deps{Config: cfg, ConfigPath: filepath.Join(base, "missing.yaml")}

	err := runBackupTo(context.Background(), d, &bytes.Buffer{}, &bytes.Buffer{})

	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error = %v, want the missing configuration file", err)
	}
	if _, err := os.Stat(repo); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("restic ran without the configuration file (stat: %v)", err)
	}
}

func TestServerCmd_ScheduledBackupHoldsFullState(t *testing.T) {
	installCopyingRestic(t)
	for _, retentionDays := range []int{90, 0} {
		t.Run(fmt.Sprintf("retentionDays=%d", retentionDays), func(t *testing.T) {
			base := t.TempDir()
			dataDir, repo := filepath.Join(base, awkwardDirName), filepath.Join(base, "repo")
			cfgPath := filepath.Join(base, "lgb.yaml")
			seedState(t, dataDir)
			writeBackupConfig(t, cfgPath, dataDir, repo, retentionDays)

			cfg, err := config.Load(cfgPath)
			must(t, err)
			cfg.Server.HTTPAddr = "127.0.0.1:0"
			cfg.Auth.JwtSecret = fixtureJwtValue
			cfg.Backup.Interval = "50ms"
			d := &Deps{Config: cfg, ConfigPath: cfgPath}
			ctx, cancel := context.WithCancel(context.Background())
			errCh := make(chan error, 1)
			go func() { errCh <- runServerTo(ctx, d, &bytes.Buffer{}, &bytes.Buffer{}) }()

			done := filepath.Join(repo, "done")
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(done); err == nil || time.Now().After(deadline) {
					break
				}
			}
			// Every cycle releases the lock.
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
				unlock, err := sqlutil.Lock(ctx, filepath.Join(dataDir, "backup.lock"))
				if err == nil {
					unlock()
					break
				}
				if time.Now().After(deadline) {
					t.Errorf("backup lock never released: %v", err)
					break
				}
			}
			cancel()
			must(t, <-errCh)

			if got := snapshotFiles(t, repo, dataDir); !slices.Equal(got, fullSnapshot) {
				t.Errorf("snapshot holds %v, want %v", got, fullSnapshot)
			}
		})
	}
}

// A snapshot from another connection holds a read lock: a gateway write must
// wait for it instead of failing with SQLITE_BUSY.
func TestStores_WriteWaitsForSnapshot(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		db, table string
		write     func(t *testing.T, path string) func() error
	}{
		{"lgb.db", "tag_samples", func(t *testing.T, path string) func() error {
			s, err := historian.Open(ctx, path, historian.Options{})
			must(t, err)
			t.Cleanup(func() { _ = s.Close() })
			return func() error {
				return s.InsertBatch(ctx, []historian.Sample{{PLCName: "p", Tag: "t", Timestamp: sampleTime, Value: 1}})
			}
		}},
		{"plcs.db", "plcs", func(t *testing.T, path string) func() error {
			s, err := plcstore.Open(ctx, path)
			must(t, err)
			t.Cleanup(func() { _ = s.Close() })
			return func() error { return s.Create(ctx, config.PLC{Name: "p", Address: "a"}) }
		}},
		{"acl.db", "tag_acl", func(t *testing.T, path string) func() error {
			s, err := aclstore.Open(ctx, path)
			must(t, err)
			t.Cleanup(func() { _ = s.Close() })
			return func() error { return s.CreateRule(ctx, aclstore.ACLRule{Role: "admin", PLC: "p", Tag: "t"}) }
		}},
		{"users.db", "users", func(t *testing.T, path string) func() error {
			s, err := auth.OpenUserStore(ctx, path)
			must(t, err)
			t.Cleanup(func() { _ = s.Close() })
			return func() error {
				_, err := s.Create(ctx, "bob", "bob-password", auth.RoleViewer)
				return err
			}
		}},
	} {
		t.Run(tc.db, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.db)
			write := tc.write(t, path)

			other, err := sql.Open("sqlite", path)
			must(t, err)
			t.Cleanup(func() { _ = other.Close() })
			tx, err := other.Begin()
			must(t, err)
			var n int
			must(t, tx.QueryRow("SELECT count(*) FROM "+tc.table).Scan(&n))
			released := make(chan error, 1)
			go func() {
				time.Sleep(300 * time.Millisecond)
				released <- tx.Rollback()
			}()

			if err := write(); err != nil {
				t.Errorf("write during a snapshot: %v", err)
			}
			must(t, <-released)
		})
	}
}

// Two processes sharing backup-tmp would store an incomplete snapshot.
func TestBackupRun_FailsWhileAnotherRuns(t *testing.T) {
	installCopyingRestic(t)
	base := t.TempDir()
	dataDir, repo, cfgPath := filepath.Join(base, "data"), filepath.Join(base, "repo"), filepath.Join(base, "lgb.yaml")
	writeBackupConfig(t, cfgPath, dataDir, repo, 90)
	must(t, os.MkdirAll(dataDir, 0o700))
	unlock, err := sqlutil.Lock(context.Background(), filepath.Join(dataDir, "backup.lock"))
	must(t, err)
	if err := runBackupCLI(t, cfgPath); err == nil || !strings.Contains(err.Error(), "is another backup running?") {
		t.Errorf("error = %v; want the lock to be named", err)
	}
	unlock()
	must(t, runBackupCLI(t, cfgPath))
	must(t, runBackupCLI(t, cfgPath)) // the lock was released
}

// restic stores a link as a link: a linked backup-tmp would back up nothing.
func TestBackupRun_ReplacesLinkedSnapshotDir(t *testing.T) {
	installCopyingRestic(t)
	base := t.TempDir()
	dataDir, repo, cfgPath := filepath.Join(base, "data"), filepath.Join(base, "repo"), filepath.Join(base, "lgb.yaml")
	writeBackupConfig(t, cfgPath, dataDir, repo, 90)
	other := filepath.Join(base, "other disk")
	must(t, os.MkdirAll(dataDir, 0o700))
	must(t, os.MkdirAll(other, 0o700))
	must(t, os.Symlink(other, filepath.Join(dataDir, "backup-tmp")))
	must(t, os.WriteFile(filepath.Join(other, "lgb-snapshot.db"), nil, 0o600))
	must(t, runBackupCLI(t, cfgPath))
	if info, err := os.Lstat(filepath.Join(dataDir, "backup-tmp")); err != nil || !info.IsDir() {
		t.Errorf("backup-tmp is not a directory (%v)", err)
	}
	if got, want := snapshotFiles(t, repo, dataDir), []string{"lgb.yaml"}; !slices.Equal(got, want) {
		t.Errorf("snapshot holds %v, want %v", got, want)
	}
	if _, err := os.Stat(filepath.Join(other, "lgb-snapshot.db")); err != nil {
		t.Errorf("the linked directory was changed: %v", err)
	}
}
