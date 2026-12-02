package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/testutil"
)

// seedUsers creates the given users in <dir>/users.db and returns their hashes.
func seedUsers(t *testing.T, dir string, users map[string]string) map[string]string {
	t.Helper()
	ctx := context.Background()
	store, err := auth.OpenUserStore(ctx, filepath.Join(dir, "users.db"))
	if err != nil {
		t.Fatalf("open user store: %v", err)
	}
	defer store.Close()

	hashes := make(map[string]string, len(users))
	for username, password := range users {
		if _, err := store.Create(ctx, username, password, auth.RoleAdmin); err != nil {
			t.Fatalf("create user %q: %v", username, err)
		}
		u, err := store.GetByUsername(ctx, username)
		if err != nil {
			t.Fatalf("get user %q: %v", username, err)
		}
		hashes[username] = u.PasswordHash
	}
	return hashes
}

// userHash re-opens the store and returns the stored hash for username.
func userHash(t *testing.T, dir, username string) string {
	t.Helper()
	ctx := context.Background()
	store, err := auth.OpenUserStore(ctx, filepath.Join(dir, "users.db"))
	if err != nil {
		t.Fatalf("open user store: %v", err)
	}
	defer store.Close()
	u, err := store.GetByUsername(ctx, username)
	if err != nil {
		t.Fatalf("get user %q: %v", username, err)
	}
	return u.PasswordHash
}

// readAuditEvents returns the audit events written to <dir>/events.jsonl.
func readAuditEvents(t *testing.T, dir string) []auth.AuditEvent {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	var events []auth.AuditEvent
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var ev auth.AuditEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("unmarshal audit line %q: %v", line, err)
		}
		events = append(events, ev)
	}
	return events
}

func TestUsersResetPassword_Success(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	dir := cfg.Gateway.DataDir
	hashes := seedUsers(t, dir, map[string]string{
		"admin": "OldAdminPass123",
		"bob":   "BobPassword1234",
	})
	d := &Deps{Config: cfg}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}

	err := runUsersResetPasswordTo(context.Background(), d, "admin",
		strings.NewReader("NewAdminPass456\n"), stdout, stderr)
	if err != nil {
		t.Fatalf("reset password: %v (stderr: %s)", err, stderr.String())
	}

	ctx := context.Background()
	store, err := auth.OpenUserStore(ctx, filepath.Join(dir, "users.db"))
	if err != nil {
		t.Fatalf("reopen user store: %v", err)
	}
	defer store.Close()
	admin, err := store.Authenticate(ctx, "admin", "NewAdminPass456")
	if err != nil {
		t.Fatalf("new password does not authenticate: %v", err)
	}
	if userHash(t, dir, "bob") != hashes["bob"] {
		t.Error("bob's password hash changed; only the target user may be updated")
	}

	events := readAuditEvents(t, dir)
	if len(events) != 1 {
		t.Fatalf("expected 1 audit event, got %d: %+v", len(events), events)
	}
	ev := events[0]
	if ev.Action != "user.password_reset" {
		t.Errorf("Action = %q; want %q", ev.Action, "user.password_reset")
	}
	if ev.Username != auditActorCLI {
		t.Errorf("Username = %q; want %q", ev.Username, auditActorCLI)
	}
	if ev.TargetID != admin.ID {
		t.Errorf("TargetID = %d; want %d (admin id)", ev.TargetID, admin.ID)
	}
	if ev.Detail != "password reset via CLI (gateway stopped)" {
		t.Errorf("Detail = %q; want the CLI reset marker", ev.Detail)
	}
}

func TestUsersResetPassword_NoDatabase(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	dir := cfg.Gateway.DataDir
	d := &Deps{Config: cfg}

	err := runUsersResetPasswordTo(context.Background(), d, "admin",
		strings.NewReader("NewAdminPass456\n"), &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil {
		t.Fatal("expected error when users.db does not exist, got nil")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("error = %v; want os.ErrNotExist", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "users.db")); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("users.db must not be created on a failed reset (stat err = %v)", statErr)
	}
}

func TestUsersResetPassword_UnknownUser(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	dir := cfg.Gateway.DataDir
	hashes := seedUsers(t, dir, map[string]string{"admin": "OldAdminPass123"})
	d := &Deps{Config: cfg}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}

	err := runUsersResetPasswordTo(context.Background(), d, "ghost",
		strings.NewReader("NewAdminPass456\n"), stdout, stderr)
	if err == nil {
		t.Fatal("expected error for unknown user, got nil")
	}
	if !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("error = %v; want ErrUserNotFound", err)
	}
	if !strings.Contains(err.Error(), "ghost") {
		t.Errorf("error = %v; want it to name the username", err)
	}
	if got := userHash(t, dir, "admin"); got != hashes["admin"] {
		t.Error("admin's password hash changed for an unknown-user reset")
	}
	if events := readAuditEvents(t, dir); len(events) != 0 {
		t.Errorf("expected no audit events, got %+v", events)
	}
}

func TestUsersResetPassword_WeakPassword(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	dir := cfg.Gateway.DataDir
	hashes := seedUsers(t, dir, map[string]string{"admin": "OldAdminPass123"})
	d := &Deps{Config: cfg}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}

	err := runUsersResetPasswordTo(context.Background(), d, "admin",
		strings.NewReader("short\n"), stdout, stderr)
	if err == nil {
		t.Fatal("expected error for weak password, got nil")
	}
	if !errors.Is(err, auth.ErrPasswordTooShort) {
		t.Errorf("error = %v; want ErrPasswordTooShort", err)
	}
	if got := userHash(t, dir, "admin"); got != hashes["admin"] {
		t.Error("admin's password hash changed after a policy rejection")
	}
	if events := readAuditEvents(t, dir); len(events) != 0 {
		t.Errorf("expected no audit events, got %+v", events)
	}
}

// The interactive confirmation path needs a real TTY (term.ReadPassword), so
// the mismatch case is not covered here; the piped path is what tests exercise.

func TestUsersResetPassword_Boundary(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	dir := cfg.Gateway.DataDir
	hashes := seedUsers(t, dir, map[string]string{"admin": "OldAdminPass123"})
	d := &Deps{Config: cfg}

	// 72 bytes is the policy upper bound (bcrypt truncation boundary).
	maxLen := strings.Repeat("a", 72)
	if err := auth.ValidatePassword(maxLen); err != nil {
		t.Fatalf("72-byte password must be accepted by the policy: %v", err)
	}
	err := runUsersResetPasswordTo(context.Background(), d, "admin",
		strings.NewReader(maxLen+"\n"), &bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("reset with 72-byte password: %v", err)
	}
	hashesAfterReset := userHash(t, dir, "admin")
	if hashesAfterReset == hashes["admin"] {
		t.Error("72-byte password did not update the stored hash")
	}
	if events := readAuditEvents(t, dir); len(events) != 1 {
		t.Fatalf("expected 1 audit event after success, got %d: %+v", len(events), events)
	}

	tooLong := strings.Repeat("b", 73)
	err = runUsersResetPasswordTo(context.Background(), d, "admin",
		strings.NewReader(tooLong+"\n"), &bytes.Buffer{}, &bytes.Buffer{})
	if !errors.Is(err, auth.ErrPasswordTooLong) {
		t.Fatalf("73-byte password error = %v; want ErrPasswordTooLong", err)
	}
	if got := userHash(t, dir, "admin"); got != hashesAfterReset {
		t.Error("admin's password hash changed after a 73-byte rejection")
	}
	if events := readAuditEvents(t, dir); len(events) != 1 {
		t.Errorf("expected the rejected reset to leave the audit log at 1 event, got %d: %+v", len(events), events)
	}
}

// countingFailReader fails any read and records that it was read at all.
type countingFailReader struct{ reads int }

func (r *countingFailReader) Read([]byte) (int, error) {
	r.reads++
	return 0, errors.New("stdin must not be read")
}

func TestUsersResetPassword_UnknownUserDoesNotPrompt(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	seedUsers(t, cfg.Gateway.DataDir, map[string]string{"admin": "OldAdminPass123"})
	d := &Deps{Config: cfg}
	stdin := &countingFailReader{}

	err := runUsersResetPasswordTo(context.Background(), d, "ghost", stdin, &bytes.Buffer{}, &bytes.Buffer{})
	if !errors.Is(err, auth.ErrUserNotFound) {
		t.Fatalf("error = %v; want ErrUserNotFound before any password prompt", err)
	}
	if stdin.reads != 0 {
		t.Errorf("stdin was read %d times; the unknown user must fail before the password prompt", stdin.reads)
	}
}

func TestUsersResetPassword_AuditFailure(t *testing.T) {
	cfg := testutil.MinimalConfig(t)
	dir := cfg.Gateway.DataDir
	seedUsers(t, dir, map[string]string{"admin": "OldAdminPass123"})
	// A directory at the audit path makes OpenAuditLogger fail after the update.
	if err := os.Mkdir(filepath.Join(dir, "events.jsonl"), 0o755); err != nil {
		t.Fatalf("create blocking audit path: %v", err)
	}
	d := &Deps{Config: cfg}
	stderr := &bytes.Buffer{}

	err := runUsersResetPasswordTo(context.Background(), d, "admin",
		strings.NewReader("NewAdminPass456\n"), &bytes.Buffer{}, stderr)
	if err == nil {
		t.Fatal("expected error when the audit event cannot be written, got nil")
	}
	if !strings.Contains(err.Error(), "password updated") {
		t.Errorf("error = %v; want it to state that the password was updated", err)
	}
	if !strings.Contains(err.Error(), "audit") {
		t.Errorf("error = %v; want it to name the missing audit event", err)
	}
	ctx := context.Background()
	store, openErr := auth.OpenUserStore(ctx, filepath.Join(dir, "users.db"))
	if openErr != nil {
		t.Fatalf("reopen user store: %v", openErr)
	}
	defer store.Close()
	if _, authErr := store.Authenticate(ctx, "admin", "NewAdminPass456"); authErr != nil {
		t.Errorf("the password update should still have been applied: %v", authErr)
	}
}

func TestUsersResetPasswordCmd_Registered(t *testing.T) {
	root, _ := NewRoot()
	var users *cobra.Command
	for _, cmd := range root.Commands() {
		if cmd.Name() == "users" {
			users = cmd
		}
	}
	if users == nil {
		t.Fatal("expected 'users' command to be registered on root")
	}
	var reset *cobra.Command
	for _, sub := range users.Commands() {
		if sub.Name() == "reset-password" {
			reset = sub
		}
	}
	if reset == nil {
		t.Fatal("expected 'reset-password' subcommand under users")
	}
	if reset.Flags().Lookup("password") != nil {
		t.Error("reset-password must not accept a --password flag")
	}
}
