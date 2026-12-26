package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// maxAuditLine bounds the memory one line may take; longer lines are skipped
// as damaged. It is far above what any request to the gateway can produce.
const maxAuditLine = 16 << 20

// AuditQuery selects events. Zero fields do not filter; From and To are
// inclusive, Username and Action exact.
type AuditQuery struct {
	From, To         time.Time
	Username, Action string
	Limit, Offset    int
}

func (q AuditQuery) matches(e AuditEvent) bool {
	return (q.From.IsZero() || !e.Timestamp.Before(q.From)) &&
		(q.To.IsZero() || !e.Timestamp.After(q.To)) &&
		(q.Username == "" || e.Username == q.Username) &&
		(q.Action == "" || e.Action == q.Action)
}

// Query returns one page of matching events, newest first, and whether more
// follow. Damaged lines are skipped.
func (a *AuditLogger) Query(ctx context.Context, q AuditQuery) (events []AuditEvent, hasMore bool, err error) {
	// The lock only fixes what to read: the open active file up to its current
	// end, and the files rotated so far. A rotation meanwhile changes neither.
	a.mu.Lock()
	active, err := os.Open(filepath.Join(a.dir, activeAuditFile))
	var size int64
	if err == nil {
		defer active.Close()
		var info os.FileInfo
		if info, err = active.Stat(); err == nil {
			size = info.Size()
		}
	}
	var rotated []string
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		rotated, err = a.rotatedFiles()
	}
	a.mu.Unlock()
	if err != nil {
		return nil, false, fmt.Errorf("audit: query: %w", err)
	}

	events = []AuditEvent{}
	skip := q.Offset
	visit := func(line []byte) bool {
		if ctx.Err() != nil {
			return false
		}
		var e AuditEvent
		if json.Unmarshal(line, &e) != nil || e.Action == "" || !q.matches(e) {
			return true
		}
		switch {
		case skip > 0:
			skip--
		case len(events) < q.Limit:
			events = append(events, e)
		default:
			hasMore = true
		}
		return !hasMore
	}

	if size > 0 {
		if err := scanBackwards(active, size, visit); err != nil {
			return nil, false, fmt.Errorf("audit: query: %w", err)
		}
	}
	for _, path := range rotated {
		if hasMore || ctx.Err() != nil {
			break
		}
		// Last written before From: neither this file nor the older ones match.
		if info, err := os.Stat(path); err == nil && info.ModTime().Before(q.From) {
			break
		}
		if err := scanFile(path, visit); err != nil {
			return nil, false, fmt.Errorf("audit: query: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return events, hasMore, nil
}

// scanFile scans a rotated file; one deleted by retention meanwhile is empty.
func scanFile(path string, visit func([]byte) bool) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	return scanBackwards(f, info.Size(), visit)
}

// scanBackwards calls visit with each line of the first size bytes of r, last
// line first, until visit returns false.
func scanBackwards(r io.ReaderAt, size int64, visit func([]byte) bool) error {
	buf := make([]byte, 64<<10)
	var parts [][]byte // the line being assembled, its end first
	length := 0
	add := func(b []byte) {
		if length += len(b); length <= maxAuditLine {
			parts = append(parts, bytes.Clone(b))
		} else {
			parts = nil
		}
	}
	emit := func() bool {
		ok := true
		if length > 0 && length <= maxAuditLine {
			slices.Reverse(parts)
			ok = visit(bytes.Join(parts, nil))
		}
		parts, length = parts[:0], 0
		return ok
	}
	for end := size; end > 0; {
		n := min(int64(len(buf)), end)
		end -= n
		chunk := buf[:n]
		if _, err := r.ReadAt(chunk, end); err != nil {
			return err
		}
		for i := bytes.LastIndexByte(chunk, '\n'); i >= 0; i = bytes.LastIndexByte(chunk, '\n') {
			add(chunk[i+1:])
			if !emit() {
				return nil
			}
			chunk = chunk[:i]
		}
		add(chunk)
	}
	emit()
	return nil
}
