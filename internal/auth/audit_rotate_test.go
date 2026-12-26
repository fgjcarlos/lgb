package auth

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// openSmallLogger rotates after a few hundred bytes.
func openSmallLogger(t *testing.T, dir string, retentionDays int) *AuditLogger {
	t.Helper()
	l, err := OpenRotatingAuditLogger(dir, 1, retentionDays)
	if err != nil {
		t.Fatalf("OpenRotatingAuditLogger: %v", err)
	}
	l.maxSize = 300
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func logN(t *testing.T, l *AuditLogger, from, to int) {
	t.Helper()
	for i := from; i < to; i++ {
		if err := l.Log(AuditEvent{Action: "a", Detail: strconv.Itoa(i)}); err != nil {
			t.Fatalf("Log %d: %v", i, err)
		}
	}
}

func query(t *testing.T, l *AuditLogger, q AuditQuery) (details []string, hasMore bool) {
	t.Helper()
	if q.Limit == 0 {
		q.Limit = 1000
	}
	events, hasMore, err := l.Query(context.Background(), q)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	for _, e := range events {
		details = append(details, e.Detail)
	}
	return details, hasMore
}

func wantDescending(t *testing.T, got []string, n int) {
	t.Helper()
	if len(got) != n {
		t.Fatalf("got %d events, want %d: %v", len(got), n, got)
	}
	for i, d := range got {
		if d != strconv.Itoa(n-1-i) {
			t.Fatalf("event %d = %q, want %d: %v", i, d, n-1-i, got)
		}
	}
}

func rotatedFiles(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "events-*Z.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAuditRotation_AtLimitLosesNoEvent(t *testing.T) {
	dir := t.TempDir()
	l := openSmallLogger(t, dir, 0)
	logN(t, l, 0, 50)

	files := rotatedFiles(t, dir)
	if len(files) < 3 {
		t.Fatalf("rotated files = %v; want several", files)
	}
	for _, f := range append(files, filepath.Join(dir, "events.jsonl")) {
		info, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > 300 {
			t.Errorf("%s: %d bytes, over the limit", f, info.Size())
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %v", f, info.Mode().Perm())
		}
	}
	got, _ := query(t, l, AuditQuery{})
	wantDescending(t, got, 50)
}

func TestAuditRetention_DeletesOnlyExpiredRotatedFiles(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-48 * time.Hour)
	seed := func(name string, mtime time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	expired := seed("events-20200101T000000.000000000Z.jsonl", old)
	kept := []string{
		seed("events-20200102T000000.000000000Z.jsonl", time.Now()),
		seed("events-backup.jsonl", old),
		seed("other.log", old),
		seed("events.jsonl", old),
	}
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	forever := openSmallLogger(t, dir, 0)
	if !exists(expired) {
		t.Fatal("retention 0 deleted a file")
	}
	_ = forever.Close()

	l := openSmallLogger(t, dir, 1) // cleanup on open
	if exists(expired) {
		t.Error("expired rotated file survived the open")
	}
	for _, p := range kept {
		if !exists(p) {
			t.Errorf("%s was deleted", p)
		}
	}

	seed(filepath.Base(expired), old)
	logN(t, l, 0, 10) // cleanup on rotation
	if exists(expired) {
		t.Error("expired rotated file survived the rotation")
	}
}

func TestAuditRotation_RenameFailureKeepsLogging(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	l := openSmallLogger(t, dir, 0)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	logN(t, l, 0, 20)

	if files := rotatedFiles(t, dir); len(files) != 0 {
		t.Fatalf("rotated = %v; the rename should have failed", files)
	}
	got, _ := query(t, l, AuditQuery{})
	wantDescending(t, got, 20)
}

func TestAuditLog_UnopenableFileFailsThenRetries(t *testing.T) {
	dir := t.TempDir()
	l := openSmallLogger(t, dir, 0)
	path := filepath.Join(dir, "events.jsonl")
	// The state a rotation leaves when the new file cannot be opened.
	_ = l.file.Close()
	l.file = nil
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := l.Log(AuditEvent{Action: "a"}); err == nil {
		t.Fatal("Log succeeded without a file")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	logN(t, l, 0, 1)
}

func TestAuditLog_CLIOpenNeverRotatesOrDeletes(t *testing.T) {
	dir := t.TempDir()
	expired := filepath.Join(dir, "events-20200101T000000.000000000Z.jsonl")
	if err := os.WriteFile(expired, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().AddDate(-5, 0, 0)
	if err := os.Chtimes(expired, old, old); err != nil {
		t.Fatal(err)
	}
	l, err := OpenAuditLogger(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	big := strings.Repeat("x", 6<<20)
	for range 3 { // over the default size limit
		if err := l.Log(AuditEvent{Action: "a", Detail: big}); err != nil {
			t.Fatal(err)
		}
	}
	if files := rotatedFiles(t, dir); len(files) != 1 || files[0] != expired {
		t.Fatalf("rotated = %v; want only the seeded file", files)
	}
}

func TestAuditQuery_FiltersAndPaginationAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	l := openSmallLogger(t, dir, 0)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 30 {
		e := AuditEvent{Timestamp: base.Add(time.Duration(i) * time.Hour), Action: "login", Username: "bob", Detail: strconv.Itoa(i)}
		if i%2 == 0 {
			e.Username = "alice"
		}
		if i%3 == 0 {
			e.Action = "tag.write"
		}
		if err := l.Log(e); err != nil {
			t.Fatal(err)
		}
	}
	if len(rotatedFiles(t, dir)) < 3 {
		t.Fatal("test needs several files")
	}

	check := func(q AuditQuery, want string, wantMore bool) {
		t.Helper()
		got, more := query(t, l, q)
		if s := strings.Join(got, " "); s != want || more != wantMore {
			t.Errorf("Query(%+v) = %q, %v; want %q, %v", q, s, more, want, wantMore)
		}
	}
	check(AuditQuery{Username: "alice", Action: "tag.write"}, "24 18 12 6 0", false)
	check(AuditQuery{Username: "ali"}, "", false)
	check(AuditQuery{Action: "tag"}, "", false)
	check(AuditQuery{From: base.Add(10 * time.Hour), To: base.Add(12 * time.Hour)}, "12 11 10", false)
	check(AuditQuery{Limit: 3}, "29 28 27", true)
	check(AuditQuery{Limit: 3, Offset: 12}, "17 16 15", true)
	check(AuditQuery{Limit: 3, Offset: 27}, "2 1 0", false)
	check(AuditQuery{Limit: 3, Offset: 30}, "", false)
}

func TestAuditQuery_DamagedAndVeryLongLines(t *testing.T) {
	dir := t.TempDir()
	// A torn last line, as left by a crash, must not swallow the next event.
	seed := `{"action":"a","detail":"0"}` + "\nnot json\n\x00\x00\nnull\n" + `{"action":"a","det`
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := OpenAuditLogger(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	long := strings.Repeat("y", 300<<10)
	tooLong := strings.Repeat("z", maxAuditLine+1)
	for _, d := range []string{"1", long, tooLong, "2"} {
		if err := l.Log(AuditEvent{Action: "a", Detail: d}); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := query(t, l, AuditQuery{})
	if len(got) != 4 || got[0] != "2" || got[1] != long || got[2] != "1" || got[3] != "0" {
		t.Fatalf("got %d events: %.20q", len(got), got)
	}
}

func TestAuditQuery_WhileRotating(t *testing.T) {
	l := openSmallLogger(t, t.TempDir(), 0)
	logN(t, l, 0, 40)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		logN(t, l, 40, 240)
	}()
	for range 50 {
		events, _, err := l.Query(context.Background(), AuditQuery{Limit: 1000})
		if err != nil {
			t.Fatal(err)
		}
		// Whatever was appended meanwhile, a page is a gapless run down to 0.
		for i, e := range events {
			if e.Detail != strconv.Itoa(len(events)-1-i) {
				t.Fatalf("event %d of %d = %q", i, len(events), e.Detail)
			}
		}
		if len(events) < 40 {
			t.Fatalf("lost events: %d", len(events))
		}
	}
	wg.Wait()
}

func TestAuditLog_DeletedFileIsCreatedAgain(t *testing.T) {
	dir := t.TempDir()
	l := openSmallLogger(t, dir, 0)
	logN(t, l, 0, 2)
	if err := os.Remove(filepath.Join(dir, "events.jsonl")); err != nil {
		t.Fatal(err)
	}
	logN(t, l, 2, 20) // over the size limit too: rotation keeps working
	if len(rotatedFiles(t, dir)) == 0 {
		t.Error("no rotation after the file was deleted")
	}
	got, _ := query(t, l, AuditQuery{})
	if len(got) != 18 {
		t.Errorf("events after the deletion = %d, want 18", len(got))
	}
}

// Windows refuses to rename a file that is open.
func TestAuditRotation_RenamesAClosedFile(t *testing.T) {
	dir := t.TempDir()
	l := openSmallLogger(t, dir, 0)
	refuse := true // as while a query has the file open
	renameFile = func(from, to string) error {
		if l.file != nil {
			t.Error("the logger renames the file while it has it open")
		}
		if refuse {
			return os.ErrPermission
		}
		return os.Rename(from, to)
	}
	t.Cleanup(func() { renameFile = os.Rename })

	logN(t, l, 0, 10)
	refuse = false
	logN(t, l, 10, 20)

	if len(rotatedFiles(t, dir)) == 0 {
		t.Error("no rotation once the rename works again")
	}
	got, _ := query(t, l, AuditQuery{})
	wantDescending(t, got, 20)
}
