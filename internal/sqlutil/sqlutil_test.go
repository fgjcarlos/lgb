package sqlutil

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

func TestIsUniqueViolation(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE t (n INTEGER UNIQUE); INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	_, dup := db.Exec(`INSERT INTO t VALUES (1)`)
	_, syntax := db.Exec(`INSERT INTO missing VALUES (1)`)
	if !IsUniqueViolation(dup) || IsUniqueViolation(syntax) || IsUniqueViolation(nil) {
		t.Errorf("duplicate %v, other error %v, nil: want only the first to match", dup, syntax)
	}
}
