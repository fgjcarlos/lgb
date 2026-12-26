package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"
)

type AuditEvent struct {
	Timestamp time.Time `json:"timestamp"`
	Action    string    `json:"action"`
	Username  string    `json:"username,omitempty"`
	TargetID  int64     `json:"target_id,omitempty"`
	Detail    string    `json:"detail,omitempty"`
	IP        string    `json:"ip,omitempty"`
}

// activeAuditFile is where events are appended; rotation renames it to
// events-<UTC timestamp>.jsonl, which sorts by time.
const (
	activeAuditFile   = "events.jsonl"
	rotatedTimeLayout = "20060102T150405.000000000Z"
)

var rotatedAuditName = regexp.MustCompile(`^events-\d{8}T\d{6}\.\d{9}Z\.jsonl$`)

type AuditLogger struct {
	mu        sync.Mutex
	dir       string
	file      *os.File // nil after a rotation that could not open the new file
	size      int64
	torn      bool          // the file ends in the middle of a line
	maxSize   int64         // 0 never rotates
	retention time.Duration // 0 keeps rotated files forever
}

// OpenAuditLogger opens the log without rotation or cleanup, so that the CLI
// can never rename the file under a running gateway.
func OpenAuditLogger(dir string) (*AuditLogger, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("audit: mkdir %s: %w", dir, err)
	}
	// Best-effort: tighten permissions on pre-existing directories created with
	// wider modes. A failure here is non-fatal — log a warning and continue.
	if err := os.Chmod(dir, 0o700); err != nil {
		slog.Warn("audit: could not set directory permissions",
			slog.String("dir", dir),
			slog.Any("err", err))
	}

	a := &AuditLogger{dir: dir}
	if err := a.open(); err != nil {
		return nil, err
	}
	return a, nil
}

// OpenRotatingAuditLogger is the gateway's log: it rotates the active file
// before it exceeds maxSizeMB and deletes rotated files whose last event is
// older than retentionDays (0 keeps them).
func OpenRotatingAuditLogger(dir string, maxSizeMB, retentionDays int) (*AuditLogger, error) {
	a, err := OpenAuditLogger(dir)
	if err != nil {
		return nil, err
	}
	a.maxSize = int64(maxSizeMB) << 20
	a.retention = time.Duration(retentionDays) * 24 * time.Hour
	a.removeExpired()
	return a, nil
}

func (a *AuditLogger) open() error {
	path := filepath.Join(a.dir, activeAuditFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("audit: open %s: %w", path, err)
	}
	// Best-effort: tighten permissions on a pre-existing file.
	if err := os.Chmod(path, 0o600); err != nil {
		slog.Warn("audit: could not set file permissions",
			slog.String("path", path),
			slog.Any("err", err))
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("audit: stat %s: %w", path, err)
	}
	a.file, a.size, a.torn = f, info.Size(), false
	last := make([]byte, 1)
	if a.size > 0 {
		if _, err := f.ReadAt(last, a.size-1); err == nil {
			a.torn = last[0] != '\n'
		}
	}
	return nil
}

func (a *AuditLogger) Log(event AuditEvent) error {
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	line, err := json.Marshal(event)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.file != nil && a.replaced() {
		slog.Warn("audit: the file was deleted or moved, starting a new one", slog.String("dir", a.dir))
		_ = a.file.Close()
		a.file = nil
	}
	if a.file == nil {
		if err := a.open(); err != nil {
			return err
		}
	}
	if a.maxSize > 0 && a.size > 0 && a.size+int64(len(line)) > a.maxSize {
		a.rotate()
		if a.file == nil {
			if err := a.open(); err != nil {
				return err
			}
		}
	}
	// A line cut short by a crash or a full disk must not swallow this one.
	if a.torn {
		line = append([]byte{'\n'}, line...)
	}
	n, err := a.file.Write(line)
	a.size += int64(n)
	if n > 0 {
		a.torn = line[n-1] != '\n'
	}
	return err
}

// replaced reports whether the open file is no longer the one in the directory:
// events written to a deleted file would be lost without an error.
func (a *AuditLogger) replaced() bool {
	current, err := os.Stat(filepath.Join(a.dir, activeAuditFile))
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	open, err := a.file.Stat()
	return err == nil && !os.SameFile(current, open)
}

// renameFile is a seam for the rename rules of Windows.
var renameFile = os.Rename

// rotate closes the active file and renames it; the caller opens the new one,
// or the current one again if the rename fails.
func (a *AuditLogger) rotate() {
	now := time.Now().UTC()
	var target string
	for {
		target = filepath.Join(a.dir, "events-"+now.Format(rotatedTimeLayout)+".jsonl")
		if _, err := os.Lstat(target); err != nil {
			break
		}
		now = now.Add(time.Nanosecond)
	}
	// Windows cannot rename an open file.
	if err := a.file.Close(); err != nil {
		slog.Warn("audit: close file to rotate", slog.Any("err", err))
	}
	a.file = nil
	if err := renameFile(filepath.Join(a.dir, activeAuditFile), target); err != nil {
		slog.Warn("audit: could not rotate, appending to the current file", slog.Any("err", err))
		return
	}
	a.removeExpired()
}

// rotatedFiles returns the paths of the rotated files, newest first.
func (a *AuditLogger) rotatedFiles() ([]string, error) {
	entries, err := os.ReadDir(a.dir) // sorted by name
	if err != nil {
		return nil, fmt.Errorf("audit: list %s: %w", a.dir, err)
	}
	var paths []string
	for _, e := range slices.Backward(entries) {
		if e.Type().IsRegular() && rotatedAuditName.MatchString(e.Name()) {
			paths = append(paths, filepath.Join(a.dir, e.Name()))
		}
	}
	return paths, nil
}

// removeExpired deletes the rotated files last written, which is when their
// last event was logged, before the retention period.
func (a *AuditLogger) removeExpired() {
	if a.retention <= 0 {
		return
	}
	paths, err := a.rotatedFiles()
	if err != nil {
		slog.Warn("audit: retention", slog.Any("err", err))
		return
	}
	cutoff := time.Now().Add(-a.retention)
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.Remove(path); err != nil {
			slog.Warn("audit: could not delete expired file", slog.String("path", path), slog.Any("err", err))
		}
	}
}

func (a *AuditLogger) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.file != nil {
		return a.file.Close()
	}
	return nil
}
