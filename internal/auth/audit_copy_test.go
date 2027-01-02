package auth

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

// copiedDetails returns the sorted details of every event in a copy.
func copiedDetails(t *testing.T, dir string) []int {
	t.Helper()
	l, err := OpenAuditLogger(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	details, _ := query(t, l, AuditQuery{})
	var out []int
	for _, d := range details {
		n, err := strconv.Atoi(d)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

func sequence(from, to int) []int {
	var out []int
	for i := from; i < to; i++ {
		out = append(out, i)
	}
	return out
}

func TestCopyAuditLog_KeepsEventsAndModTime(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	logN(t, openSmallLogger(t, src, 0), 0, 20)
	old := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	files := append(rotatedFiles(t, src), filepath.Join(src, "events.jsonl"))
	for _, f := range files {
		if err := os.Chtimes(f, old, old); err != nil {
			t.Fatal(err)
		}
	}

	if err := CopyAuditLog(src, dst); err != nil {
		t.Fatal(err)
	}

	for _, f := range files {
		info, err := os.Stat(filepath.Join(dst, filepath.Base(f)))
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(old) || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: mtime %v mode %v, want %v 0600", info.Name(), info.ModTime(), info.Mode().Perm(), old)
		}
	}
	if got := copiedDetails(t, dst); !slices.Equal(got, sequence(0, 20)) {
		t.Errorf("copied events = %v", got)
	}
}

func TestCopyAuditLog_NoFiles(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	if err := CopyAuditLog(src, dst); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{src, dst} {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Errorf("%s holds %v (%v), want nothing", dir, entries, err)
		}
	}
}

// openSeam runs before() on every file the copy opens: after for the active
// file, ahead of it for a rotated one.
func openSeam(t *testing.T, after func(), before func(path string)) {
	t.Helper()
	t.Cleanup(func() { openAuditFile = os.Open })
	openAuditFile = func(path string) (*os.File, error) {
		if filepath.Base(path) != activeAuditFile {
			before(path)
			return os.Open(path)
		}
		f, err := os.Open(path)
		after()
		return f, err
	}
}

func TestCopyAuditLog_RotationDuringCopyNeitherLosesNorDuplicates(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	l := openSmallLogger(t, src, 0)
	logN(t, l, 0, 20)
	before := len(rotatedFiles(t, src))
	openSeam(t, func() {
		for i := 20; len(rotatedFiles(t, src)) == before; i++ {
			logN(t, l, i, i+1)
		}
	}, func(string) {})

	if err := CopyAuditLog(src, dst); err != nil {
		t.Fatal(err)
	}

	got := copiedDetails(t, dst)
	// Events logged while copying may be in the copy, but only once.
	if len(got) < 20 || !slices.Equal(got, sequence(0, len(got))) {
		t.Errorf("copied events = %v, want each of 0..19 exactly once", got)
	}
}

func TestCopyAuditLog_FileDeletedByRetentionIsNotAnError(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	logN(t, openSmallLogger(t, src, 0), 0, 20)
	var removed string
	openSeam(t, func() {}, func(path string) {
		if removed == "" {
			removed = filepath.Base(path)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
	})

	if err := CopyAuditLog(src, dst); err != nil {
		t.Fatal(err)
	}

	if removed == "" {
		t.Fatal("no rotated file was copied")
	}
	if _, err := os.Stat(filepath.Join(dst, removed)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s: stat = %v, want not exist", removed, err)
	}
}
