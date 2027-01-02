package sqlutil

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func exec(t *testing.T, db *sql.DB, q string) {
	t.Helper()
	if _, err := db.Exec(q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func open(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func count(t *testing.T, path string) (n int) {
	t.Helper()
	if err := open(t, path).QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The path must name the same file whatever characters it holds.
func TestOpenAndSnapshot_AwkwardPaths(t *testing.T) {
	for _, name := range []string{"a b", "a?b", "a%20b", "a'b", "a#b"} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			t.Chdir(base)
			// A relative path stays relative to the working directory.
			src := filepath.Join(name, name+".db")
			if err := os.Mkdir(name, 0o700); err != nil {
				t.Fatal(err)
			}
			exec(t, open(t, src), `CREATE TABLE t (n); INSERT INTO t VALUES (1)`)
			dst := filepath.Join(base, name, "copy "+name+".db")

			if err := VacuumFile(context.Background(), src, dst); err != nil {
				t.Fatal(err)
			}

			for _, path := range []string{filepath.Join(base, src), dst} {
				if _, err := os.Stat(path); err != nil {
					t.Fatal(err)
				}
			}
			info, err := os.Stat(dst)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("snapshot mode = %v, want 0600", info.Mode().Perm())
			}
			if got := count(t, dst); got != 1 {
				t.Errorf("snapshot has %d rows, want 1", got)
			}
		})
	}
}

func TestVacuumFile_NeverCreatesTheSource(t *testing.T) {
	dir := t.TempDir()
	err := VacuumFile(context.Background(), filepath.Join(dir, "absent.db"), filepath.Join(dir, "copy.db"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error = %v, want not exist", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Errorf("directory holds %v (%v), want nothing", entries, err)
	}
}

func TestVacuumFile_WaitsForAWriter(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	writer := open(t, src)
	exec(t, writer, `CREATE TABLE t (n)`)
	exec(t, writer, `BEGIN EXCLUSIVE; INSERT INTO t VALUES (1)`)
	committed := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, err := writer.Exec(`COMMIT`)
		committed <- err
	}()

	err := VacuumFile(context.Background(), src, filepath.Join(dir, "copy.db"))

	if commitErr := <-committed; commitErr != nil {
		t.Fatal(commitErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := count(t, filepath.Join(dir, "copy.db")); got != 1 {
		t.Errorf("snapshot has %d rows, want 1", got)
	}
}
