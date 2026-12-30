package sqlutil

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// busyTimeout makes a connection wait for a lock instead of failing at once, as
// a gateway write would while a backup reads the database. It goes in the DSN so
// that every pooled connection has it. A context deadline does not cut the wait
// short.
const busyTimeout = "_pragma=busy_timeout(5000)"

// Open opens (or creates) the database at path, or ":memory:", with a single
// connection.
func Open(path string) (*sql.DB, error) {
	dsn := path + "?" + busyTimeout
	if path != ":memory:" {
		var err error
		if dsn, err = URI(path, busyTimeout); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// URI returns the file: URI of path with the query parameters, so that a path
// with ?, % or # names the same file.
func URI(path, query string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	// A file: URI needs a leading slash (Windows drive letters) and escaping.
	uriPath := filepath.ToSlash(abs)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	uri := url.URL{Scheme: "file", Path: uriPath, RawQuery: query}
	return uri.String(), nil
}

// VacuumInto writes a consistent copy of db to the new file dst, mode 0600.
func VacuumInto(ctx context.Context, db *sql.DB, dst string) error {
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, dst); err != nil {
		return err
	}
	return os.Chmod(dst, 0o600)
}

// VacuumFile is VacuumInto for a database that is not open. It never creates
// src: a missing one is fs.ErrNotExist.
func VacuumFile(ctx context.Context, src, dst string) error {
	if _, err := os.Stat(src); err != nil {
		return err
	}
	// rw, not ro: a journal left by a crash is replayed before the copy.
	uri, err := URI(src, "mode=rw&"+busyTimeout)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return VacuumInto(ctx, db, dst)
}

// Lock takes an exclusive lock between processes on the file at path, creating
// it, or fails at once if it is taken. It ends with unlock or with the process.
func Lock(ctx context.Context, path string) (unlock func(), err error) {
	uri, err := URI(path, "_txlock=exclusive")
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	// Not ctx: its end would roll the transaction back and free the lock early.
	tx, err := db.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return func() {
		_ = tx.Rollback()
		_ = db.Close()
	}, nil
}
