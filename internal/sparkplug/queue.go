package sparkplug

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fgjcarlos/lgb/internal/sqlutil" // also registers the sqlite driver
)

// fullLogInterval bounds how often a full queue is logged.
const fullLogInterval = 10 * time.Second

// removeChunk bounds the rows one transaction deletes, so that a large discard
// does not keep the only connection busy.
const removeChunk = 5000

// change is one tag change to deliver to the broker.
type change struct {
	id     int64 // row in the queue; 0 for a value published live
	plc    string
	tag    string
	ts     int64  // ns, for the order
	metric []byte // encoded metric; nil without a good value
}

// Queue keeps on disk the tag changes the broker has not confirmed, up to a
// limit, so that they survive an outage and a restart. It is safe for
// concurrent use.
type Queue struct {
	mu        sync.Mutex // held by every write, so that size matches the rows
	db        *sql.DB
	max       int
	log       *slog.Logger
	size      atomic.Int64
	discarded atomic.Uint64
	lastFull  atomic.Int64 // ns of the last "queue full" warning
}

// OpenQueue opens or creates the queue in the SQLite file at path, which keeps
// at most maxChanges changes.
func OpenQueue(path string, maxChanges int, log *slog.Logger) (*Queue, error) {
	if log == nil {
		log = slog.Default()
	}
	uri, err := sqlutil.URI(path, "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, fmt.Errorf("sparkplug: queue path: %w", err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, fmt.Errorf("sparkplug: open queue: %w", err)
	}
	db.SetMaxOpenConns(1)
	q := &Queue{db: db, max: maxChanges, log: log}
	if err := q.init(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sparkplug: open queue %s: %w", path, err)
	}
	return q, nil
}

func (q *Queue) init() error {
	// AUTOINCREMENT: the id of a deleted row is never given to a new one, so a
	// late confirmation cannot delete a change it did not cover.
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS outbox (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			plc TEXT NOT NULL,
			tag TEXT NOT NULL,
			ts INTEGER NOT NULL,
			metric BLOB)`,
		`CREATE INDEX IF NOT EXISTS outbox_plc_ts ON outbox(plc, ts)`,
	} {
		if _, err := q.db.Exec(stmt); err != nil {
			return err
		}
	}
	var n int64
	if err := q.db.QueryRow(`SELECT count(*) FROM outbox`).Scan(&n); err != nil {
		return err
	}
	q.size.Store(n)
	return q.add(nil) // the limit may have been lowered
}

// Stats reports the changes in the queue and how many were discarded since it
// was opened.
func (q *Queue) Stats() (size int, discarded uint64) {
	return int(q.size.Load()), q.discarded.Load()
}

// Close closes the database.
func (q *Queue) Close() error { return q.db.Close() }

// add stores changes and discards the oldest ones beyond the limit. When it
// fails, the changes are lost and counted as discarded.
func (q *Queue) add(changes []change) (err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	defer func() {
		if err != nil {
			q.discarded.Add(uint64(len(changes)))
		}
	}()
	tx, err := q.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	insert, err := tx.Prepare(`INSERT INTO outbox(plc, tag, ts, metric) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = insert.Close() }()
	for _, c := range changes {
		if _, err := insert.Exec(c.plc, c.tag, c.ts, c.metric); err != nil {
			return err
		}
	}
	var over int64
	if over = q.size.Load() + int64(len(changes)) - int64(q.max); over > 0 {
		if _, err := tx.Exec(`DELETE FROM outbox WHERE id IN (SELECT id FROM outbox ORDER BY id LIMIT ?)`, over); err != nil {
			return err
		}
	} else {
		over = 0
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	q.size.Add(int64(len(changes)) - over)
	if over > 0 {
		total := q.discarded.Add(uint64(over))
		now, last := time.Now().UnixNano(), q.lastFull.Load()
		if now-last >= int64(fullLogInterval) && q.lastFull.CompareAndSwap(last, now) {
			q.log.Warn("sparkplug: mqtt queue full, discarding the oldest changes",
				slog.Int("limit", q.max), slog.Uint64("discarded_total", total))
		}
	}
	return nil
}

// discard counts changes that will never be delivered.
func (q *Queue) discard(n int) { q.discarded.Add(uint64(n)) }

// page returns up to limit changes of a PLC, oldest first.
func (q *Queue) page(plc string, limit int) ([]change, error) {
	rows, err := q.db.Query(`SELECT id, tag, ts, metric FROM outbox WHERE plc = ? ORDER BY ts, id LIMIT ?`, plc, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []change
	for rows.Next() {
		c := change{plc: plc}
		if err := rows.Scan(&c.id, &c.tag, &c.ts, &c.metric); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// delete runs one DELETE and reports the rows it removed.
func (q *Queue) delete(query string, args ...any) (int64, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	res, err := q.db.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	q.size.Add(-n)
	return n, err
}

// remove deletes the rows of the given ids.
func (q *Queue) remove(ids []int64) error {
	for chunk := range slices.Chunk(ids, removeChunk) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if _, err := q.delete(`DELETE FROM outbox WHERE id IN (?`+strings.Repeat(",?", len(chunk)-1)+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

// discardOtherPLCs discards the changes of the PLCs not in keep.
func (q *Queue) discardOtherPLCs(keep map[string]bool) error {
	total := int64(0)
	for name := ""; ; {
		// One index lookup per PLC, not a scan of the whole queue.
		var next sql.NullString
		if err := q.db.QueryRow(`SELECT min(plc) FROM outbox WHERE plc > ?`, name).Scan(&next); err != nil {
			return err
		}
		if !next.Valid {
			break
		}
		name = next.String
		if keep[name] {
			continue
		}
		for n := int64(removeChunk); n == removeChunk; total += n {
			var err error
			if n, err = q.delete(`DELETE FROM outbox WHERE id IN (SELECT id FROM outbox WHERE plc = ? LIMIT ?)`, name, removeChunk); err != nil {
				return err
			}
			q.discarded.Add(uint64(n))
		}
	}
	if total > 0 {
		q.log.Warn("sparkplug: discarded queued changes of PLCs no longer configured", slog.Int64("changes", total))
	}
	return nil
}
