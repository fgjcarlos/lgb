package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/testutil"
)

// runUsers runs `lgb users <args>` as the root command would.
func runUsers(t *testing.T, d *Deps, stdin string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := NewUsersCmd(d)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs(args)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	err = cmd.ExecuteContext(context.Background())
	return out.String(), errOut.String(), err
}

func listUsers(t *testing.T, dir string) string {
	t.Helper()
	ctx := context.Background()
	store, err := auth.OpenUserStore(ctx, filepath.Join(dir, "users.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	users, err := store.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, u := range users {
		fmt.Fprintf(&b, "%s=%s ", u.Username, u.Role)
	}
	return strings.TrimSpace(b.String())
}

func usersDeps(t *testing.T) (*Deps, string) {
	t.Helper()
	cfg := testutil.MinimalConfig(t)
	seedUsers(t, cfg.Gateway.DataDir, map[string]string{"admin": "OldAdminPass123"})
	return &Deps{Config: cfg}, cfg.Gateway.DataDir
}

// wantRun checks a successful command: exact stdout, nothing on stderr, exit 0.
func wantRun(t *testing.T, d *Deps, stdin, wantOut string, args ...string) {
	t.Helper()
	out, errOut, err := runUsers(t, d, stdin, args...)
	if err != nil || out != wantOut || errOut != "" || ExitCode(err) != 0 {
		t.Fatalf("users %v: stdout = %q, stderr = %q, err = %v; want stdout %q", args, out, errOut, err, wantOut)
	}
}

// wantRefused checks a failed command: exact error, exit 1, no output, and
// neither the users nor the audit trail changed.
func wantRefused(t *testing.T, d *Deps, stdin, wantErr string, args ...string) {
	t.Helper()
	dir := d.Config.Gateway.DataDir
	before, events := listUsers(t, dir), len(readAuditEvents(t, dir))
	out, errOut, err := runUsers(t, d, stdin, args...)
	if err == nil || err.Error() != wantErr || ExitCode(err) != 1 || out != "" || errOut != "" {
		t.Errorf("users %v: stdout = %q, stderr = %q, err = %v; want error %q", args, out, errOut, err, wantErr)
	}
	if after := listUsers(t, dir); after != before {
		t.Errorf("users %v changed the users: %q -> %q", args, before, after)
	}
	if got := len(readAuditEvents(t, dir)); got != events {
		t.Errorf("users %v wrote %d audit events", args, got-events)
	}
}

func wantEvent(t *testing.T, dir, action string, targetID int64, detail string) {
	t.Helper()
	events := readAuditEvents(t, dir)
	if len(events) == 0 {
		t.Fatal("no audit event")
	}
	ev := events[len(events)-1]
	if ev.Action != action || ev.Username != "cli" || ev.TargetID != targetID || ev.Detail != detail {
		t.Errorf("event = %+v; want %s by cli on %d, detail %q", ev, action, targetID, detail)
	}
}

func TestUsersManage_CreateSetRoleListDelete(t *testing.T) {
	d, dir := usersDeps(t)

	wantRun(t, d, "BobPassword1234\n", "user \"bob\" created with role viewer\n", "create", "bob", "--role", "viewer")
	wantEvent(t, dir, "user.create", 2, `username="bob" role=viewer`)

	wantRun(t, d, "", "role of \"bob\" changed to operator\n", "set-role", "bob", "operator")
	wantEvent(t, dir, "user.role_change", 2, `username="bob" role=operator`)

	out, errOut, err := runUsers(t, d, "", "list")
	lines := strings.Split(out, "\n")
	if err != nil || errOut != "" || len(lines) != 4 || lines[3] != "" {
		t.Fatalf("list: stdout = %q, stderr = %q, err = %v", out, errOut, err)
	}
	for i, want := range [][]string{{"ID", "USERNAME", "ROLE", "CREATED"}, {"1", "admin", "admin"}, {"2", "bob", "operator"}} {
		if got := strings.Fields(lines[i]); len(got) < len(want) || strings.Join(got[:len(want)], " ") != strings.Join(want, " ") {
			t.Errorf("list line %d = %q; want %v", i, lines[i], want)
		}
	}
	if strings.Contains(out, "$2") {
		t.Error("list printed a password hash")
	}

	wantRun(t, d, "NewBobPassword1\n", "password updated for \"bob\"\n", "reset-password", "bob")

	wantRun(t, d, "", "user \"bob\" deleted\n", "delete", "bob")
	wantEvent(t, dir, "user.delete", 2, `username="bob" role=operator`)
	if got := listUsers(t, dir); got != "admin=admin" {
		t.Errorf("users = %q", got)
	}
	if n := len(readAuditEvents(t, dir)); n != 4 {
		t.Errorf("audit events = %d; want 4 (list is not a change)", n)
	}
}

func TestUsersManage_ListJSON(t *testing.T) {
	d, _ := usersDeps(t)
	d.JSON = true
	out, _, err := runUsers(t, d, "", "list")
	if err != nil || !strings.HasPrefix(out, `[{"id":1,"username":"admin","role":"admin","created_at":`) ||
		strings.Contains(out, "$2") {
		t.Fatalf("list --json: stdout = %q, err = %v", out, err)
	}
}

func TestUsersManage_SameRulesAsTheAPI(t *testing.T) {
	d, _ := usersDeps(t)

	for _, c := range []struct {
		stdin, err string
		args       []string
	}{
		{"short\n", `users: create user "bob": password must be at least 12 characters`, []string{"create", "bob", "--role", "viewer"}},
		{strings.Repeat("a", 73) + "\n", `users: create user "bob": password must be at most 72 bytes`, []string{"create", "bob", "--role", "viewer"}},
		{"BobPassword1234\n", `users: create user "bob": role must be admin, operator, or viewer`, []string{"create", "bob", "--role", "boss"}},
		{"BobPassword1234\n", `users: create user "": username is required`, []string{"create", "", "--role", "viewer"}},
		{"BobPassword1234\n", `users: create user "admin": user already exists`, []string{"create", "admin", "--role", "viewer"}},
		{"BobPassword1234\n", `required flag(s) "role" not set`, []string{"create", "bob"}},
		{"short\n", `users: reset password for "admin": password must be at least 12 characters`, []string{"reset-password", "admin"}},
		{"", `users: delete user "admin": operation would leave no admin user`, []string{"delete", "admin"}},
		{"", `users: delete user "ghost": user not found`, []string{"delete", "ghost"}},
		{"", `users: set role of "admin": operation would leave no admin user`, []string{"set-role", "admin", "viewer"}},
		{"", `users: set role of "admin": role must be admin, operator, or viewer`, []string{"set-role", "admin", "boss"}},
		{"", `users: set role of "ghost": user not found`, []string{"set-role", "ghost", "viewer"}},
	} {
		wantRefused(t, d, c.stdin, c.err, c.args...)
	}
}

func TestUsersManage_UnauditableChangeIsNotMade(t *testing.T) {
	d, dir := usersDeps(t)
	wantRun(t, d, "BobPassword1234\n", "user \"bob\" created with role viewer\n", "create", "bob", "--role", "viewer")
	before := userHash(t, dir, "admin")
	events := filepath.Join(dir, "events.jsonl")
	if err := os.Remove(events); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(events, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"create", "carol", "--role", "viewer"},
		{"delete", "bob"},
		{"set-role", "bob", "admin"},
		{"reset-password", "admin"},
	} {
		out, _, err := runUsers(t, d, "NewAdminPass456\n", args...)
		if err == nil || !strings.Contains(err.Error(), "audit: open "+events) || out != "" || ExitCode(err) != 1 {
			t.Errorf("users %v: stdout = %q, err = %v; want the audit log error", args, out, err)
		}
	}
	if got := listUsers(t, dir); got != "admin=admin bob=viewer" {
		t.Errorf("users = %q", got)
	}
	if userHash(t, dir, "admin") != before {
		t.Error("password changed without an audit trail")
	}
}

// The log can open and still fail to take the event, after the change.
func TestUsersManage_AuditWriteFailureSaysTheChangeWasMade(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("opening the audit log would chmod /dev/full")
	}
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("no /dev/full")
	}
	d, dir := usersDeps(t)
	if err := os.Symlink("/dev/full", filepath.Join(dir, "events.jsonl")); err != nil {
		t.Fatal(err)
	}
	out, _, err := runUsers(t, d, "NewAdminPass456\n", "reset-password", "admin")
	want := `users: password updated for "admin", but the audit event could not be written: `
	if err == nil || !strings.HasPrefix(err.Error(), want) || out != "" || ExitCode(err) != 1 {
		t.Errorf("stdout = %q, err = %v; want %q...", out, err, want)
	}
}

func TestUsersManage_NoDatabaseIsNotCreated(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	path := filepath.Join(cfg.Gateway.DataDir, "users.db")
	for _, args := range [][]string{
		{"list"},
		{"create", "bob", "--role", "admin"},
		{"delete", "bob"},
		{"set-role", "bob", "admin"},
		{"reset-password", "bob"},
	} {
		out, errOut, err := runUsers(t, &Deps{Config: cfg}, "BobPassword1234\n", args...)
		if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "no user database at "+path) ||
			out != "" || errOut != "" || ExitCode(err) != 1 {
			t.Errorf("users %v: stdout = %q, stderr = %q, err = %v", args, out, errOut, err)
		}
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("users %v created users.db", args)
		}
	}
}
