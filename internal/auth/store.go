package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	_ "modernc.org/sqlite"

	"github.com/fgjcarlos/lgb/internal/sqlutil"
)

var (
	ErrUserNotFound      = errors.New("user not found")
	ErrUserAlreadyExists = errors.New("user already exists")
	ErrLastAdmin         = errors.New("operation would leave no admin user")
)

// compareHash is a seam so tests can observe bcrypt comparisons.
var compareHash = bcrypt.CompareHashAndPassword

// dummyHash is compared on the unknown-user path so it costs the same bcrypt
// work as a wrong password, preventing username enumeration by timing.
var dummyHash = sync.OnceValue(func() []byte {
	h, err := bcrypt.GenerateFromPassword([]byte("lgb-dummy-password"), bcrypt.DefaultCost)
	if err != nil {
		panic(fmt.Sprintf("generate dummy bcrypt hash: %v", err))
	}
	return h
})

type User struct {
	ID           int64     `json:"id"`
	Username     string    `json:"username"`
	PasswordHash string    `json:"-"`
	Role         Role      `json:"role"`
	CreatedAt    time.Time `json:"created_at"`
	// SessionEpoch is raised to end every session of the user.
	SessionEpoch int64 `json:"-"`
}

// AuditDetail describes the user in an audit event. The username is quoted so a
// crafted name cannot forge extra key=value pairs.
func (u *User) AuditDetail() string {
	return fmt.Sprintf("username=%q role=%s", u.Username, u.Role)
}

const selectUser = `SELECT id, username, password_hash, role, created_at, session_epoch FROM users`

type UserStore struct {
	db *sql.DB
}

func OpenUserStore(ctx context.Context, path string) (*UserStore, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &UserStore{db: db}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	// Warm the dummy hash so the first unknown-user login is not slower than the rest.
	dummyHash()
	return s, nil
}

func (s *UserStore) Close() error {
	return s.db.Close()
}

// Ping reports whether the database answers a read.
func (s *UserStore) Ping(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `SELECT 1 FROM sqlite_master LIMIT 1`)
	return err
}

func (s *UserStore) Create(ctx context.Context, username, password string, role Role) (*User, error) {
	if !role.Valid() {
		return nil, fmt.Errorf("invalid role %q", role)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO users(username, password_hash, role, created_at) VALUES (?, ?, ?, ?)`,
		username, string(hash), string(role), now.Unix())
	if err != nil {
		if sqlutil.IsUniqueViolation(err) {
			return nil, ErrUserAlreadyExists
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &User{ID: id, Username: username, PasswordHash: string(hash), Role: role, CreatedAt: now}, nil
}

func (s *UserStore) GetByUsername(ctx context.Context, username string) (*User, error) {
	return s.scanOne(ctx, selectUser+` WHERE username = ?`, username)
}

func (s *UserStore) GetByID(ctx context.Context, id int64) (*User, error) {
	return s.scanOne(ctx, selectUser+` WHERE id = ?`, id)
}

func (s *UserStore) List(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, selectUser+` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var users []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, *u)
	}
	return users, rows.Err()
}

// keepsAdmin guards a statement on one user: it matches unless that user is the
// only admin. Being part of the statement, it also holds for concurrent requests.
const keepsAdmin = `(role <> 'admin' OR (SELECT COUNT(*) FROM users WHERE role = 'admin') > 1)`

// UpdateRole changes a user's role. It returns ErrLastAdmin instead of demoting
// the only admin.
func (s *UserStore) UpdateRole(ctx context.Context, id int64, role Role) error {
	if !role.Valid() {
		return fmt.Errorf("invalid role %q", role)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET role = ?1 WHERE id = ?2 AND (?1 = 'admin' OR `+keepsAdmin+`)`, string(role), id)
	return s.guardedResult(ctx, id, res, err)
}

func (s *UserStore) UpdatePassword(ctx context.Context, id int64, password string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, string(hash), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrUserNotFound
	}
	return nil
}

// Delete removes a user. It returns ErrLastAdmin instead of removing the only
// admin.
func (s *UserStore) Delete(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ? AND `+keepsAdmin, id)
	return s.guardedResult(ctx, id, res, err)
}

// EndSessions invalidates every token issued to the user so far.
func (s *UserStore) EndSessions(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET session_epoch = session_epoch + 1 WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrUserNotFound
	}
	return nil
}

// revokeSession records a signed-out session until none of its tokens can be
// valid, and purges the records that reached that point.
func (s *UserStore) revokeSession(ctx context.Context, sid string, until time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM revoked_sessions WHERE expires_at < ?`, time.Now().Unix()); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO revoked_sessions(sid, expires_at) VALUES (?, ?)
		 ON CONFLICT(sid) DO UPDATE SET expires_at = MAX(expires_at, excluded.expires_at)`, sid, until.Unix())
	return err
}

func (s *UserStore) sessionRevoked(ctx context.Context, sid string) (bool, error) {
	var revoked bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM revoked_sessions WHERE sid = ?)`, sid).Scan(&revoked)
	return revoked, err
}

// guardedResult tells why a keepsAdmin statement matched no row.
func (s *UserStore) guardedResult(ctx context.Context, id int64, res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	if _, err := s.GetByID(ctx, id); err != nil {
		return err
	}
	return ErrLastAdmin
}

func (s *UserStore) Count(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&count)
	return count, err
}

func (s *UserStore) Authenticate(ctx context.Context, username, password string) (*User, error) {
	user, err := s.GetByUsername(ctx, username)
	if errors.Is(err, ErrUserNotFound) {
		_ = compareHash(dummyHash(), []byte(password))
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := compareHash([]byte(user.PasswordHash), []byte(password)); err != nil {
		return nil, ErrUserNotFound
	}
	return user, nil
}

func (s *UserStore) scanOne(ctx context.Context, query string, args ...any) (*User, error) {
	row := s.db.QueryRowContext(ctx, query, args...)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUserNotFound
	}
	return u, err
}

type scanner interface {
	Scan(dest ...any) error
}

func scanUser(s scanner) (*User, error) {
	var u User
	var roleStr string
	var ts int64
	if err := s.Scan(&u.ID, &u.Username, &u.PasswordHash, &roleStr, &ts, &u.SessionEpoch); err != nil {
		return nil, err
	}
	u.Role = Role(roleStr)
	u.CreatedAt = time.Unix(ts, 0).UTC()
	return &u, nil
}

func (s *UserStore) migrate(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		username TEXT NOT NULL UNIQUE,
		password_hash TEXT NOT NULL,
		role TEXT NOT NULL DEFAULT 'viewer',
		created_at INTEGER NOT NULL
	)`)
	if err != nil {
		return err
	}
	// SQLite has no ADD COLUMN IF NOT EXISTS.
	_, err = s.db.ExecContext(ctx, `ALTER TABLE users ADD COLUMN session_epoch INTEGER NOT NULL DEFAULT 0`)
	if err != nil && !strings.Contains(err.Error(), "duplicate column name") {
		return err
	}
	_, err = s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS revoked_sessions (
		sid TEXT PRIMARY KEY,
		expires_at INTEGER NOT NULL
	)`)
	return err
}
