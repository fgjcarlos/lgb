package auth

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// A users.db of an earlier version has neither session_epoch nor
// revoked_sessions: it must open, and its tokens stay valid.
func TestOpenUserStore_UpgradeKeepsSessions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "users.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY AUTOINCREMENT, username TEXT NOT NULL UNIQUE,
			password_hash TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'viewer', created_at INTEGER NOT NULL)`,
		`INSERT INTO users(username, password_hash, role, created_at) VALUES ('alice', '$2a$10$hash', 'admin', 1)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	ts := NewTokenService("test-secret-32bytes-long!!", time.Hour)
	// The stamp of that version: sha256("lgb-session:$2a$10$hash")[:16].
	old, err := jwt.NewWithClaims(jwt.SigningMethodHS256, Claims{
		UserID: 1, Username: "alice", Role: RoleAdmin, Stamp: "bff110a9eb0a54c87e64dec2da409d44",
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))},
	}).SignedString(ts.secret)
	if err != nil {
		t.Fatal(err)
	}

	for range 2 { // the migration is idempotent
		s, err := OpenUserStore(ctx, path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if _, err := ts.Authenticate(ctx, s, old); err != nil {
			t.Errorf("pre-upgrade token: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRevoke_PurgesExpiredAndOutlivesTheSession(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	user, err := s.Create(ctx, "alice", "pass", RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO revoked_sessions(sid, expires_at) VALUES ('stale', ?)`,
		time.Now().Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}

	// A token with less time left than the TTL: a refresh in flight gets the TTL.
	short := NewTokenService("test-secret-32bytes-long!!", time.Minute)
	long := NewTokenService("test-secret-32bytes-long!!", 8*time.Hour)
	for name, c := range map[string]struct {
		issuer, revoker *TokenService
	}{"short token": {short, long}, "long token": {long, short}} {
		tok, err := c.issuer.IssueFor(user)
		if err != nil {
			t.Fatal(err)
		}
		claims, err := c.revoker.Authenticate(ctx, s, tok)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.revoker.Revoke(ctx, s, claims); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := c.revoker.Revoke(ctx, s, claims); err != nil {
			t.Fatalf("%s, revoked twice: %v", name, err)
		}
		if _, err := c.revoker.Authenticate(ctx, s, tok); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("%s after revocation: err = %v; want ErrTokenInvalid", name, err)
		}
		var until int64
		if err := s.db.QueryRowContext(ctx, `SELECT expires_at FROM revoked_sessions WHERE sid = ?`,
			claims.SessionID).Scan(&until); err != nil {
			t.Fatal(err)
		}
		if min := time.Now().Add(8*time.Hour - time.Minute).Unix(); until < min {
			t.Errorf("%s: revocation expires at %d; want at least %d", name, until, min)
		}
	}

	var rows int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM revoked_sessions`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Errorf("revocations = %d; want 2, the expired one purged", rows)
	}
}
