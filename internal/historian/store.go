package historian

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

var ErrWriterBusy = errors.New("historian writer busy")

// Options configures a Store. Retention is passed to EnforceRetention (#85).
type Options struct{}

type Sample struct {
	PLCName   string
	Tag       string
	Timestamp time.Time
	Value     any
	Quality   string
}

// Query selects samples of one tag. When more than Limit match, the oldest ones
// from From on are returned, or the newest ones when From is not set.
type Query struct {
	PLCName string // empty: every PLC
	Tag     string
	From    time.Time // inclusive; zero: no lower bound
	To      time.Time // inclusive; zero: no upper bound
	Limit   int       // 0 or less: 1000
}

type Store struct {
	db          *sql.DB
	options     Options
	writerBusy  atomic.Bool
	beforeWrite atomic.Pointer[func()]
}

func Open(ctx context.Context, path string, options Options) (*Store, error) {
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
	s := &Store{db: db, options: options}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

// Ping reports whether the database answers a read.
func (s *Store) Ping(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `SELECT 1 FROM sqlite_master LIMIT 1`)
	return err
}

func (s *Store) SetBeforeWriteHook(fn func()) {
	if fn == nil {
		s.beforeWrite.Store(nil)
		return
	}
	s.beforeWrite.Store(&fn)
}

func (s *Store) WriterBusy() bool {
	return s.writerBusy.Load()
}

func (s *Store) InsertBatch(ctx context.Context, samples []Sample) error {
	if len(samples) == 0 {
		return nil
	}
	if !s.writerBusy.CompareAndSwap(false, true) {
		return ErrWriterBusy
	}
	defer s.writerBusy.Store(false)
	if hook := s.beforeWrite.Load(); hook != nil && *hook != nil {
		(*hook)()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO tag_samples(plc_name, tag_name, ts_unix_nano, value, quality) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, sample := range samples {
		quality := sample.Quality
		if quality == "" {
			quality = "good"
		}
		if _, err := stmt.ExecContext(ctx, sample.PLCName, sample.Tag, sample.Timestamp.UTC().UnixNano(), stringify(sample.Value), quality); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Query returns up to q.Limit samples of one tag in ascending timestamp order.
func (s *Store) Query(ctx context.Context, q Query) ([]Sample, error) {
	if q.Limit <= 0 {
		q.Limit = 1000
	}
	if q.PLCName != "" {
		return s.queryPLC(ctx, q)
	}

	// One bounded index lookup per PLC: a single query over every PLC would
	// scan the whole table and hold the only connection, blocking the writer.
	names, err := s.plcNames(ctx)
	if err != nil {
		return nil, err
	}
	var samples []Sample
	for _, name := range names {
		q.PLCName = name
		found, err := s.queryPLC(ctx, q)
		if err != nil {
			return nil, err
		}
		samples = append(samples, found...)
	}
	slices.SortStableFunc(samples, func(a, b Sample) int { return a.Timestamp.Compare(b.Timestamp) })
	if extra := len(samples) - q.Limit; extra > 0 {
		if q.From.IsZero() {
			samples = samples[extra:]
		} else {
			samples = samples[:q.Limit]
		}
	}
	return samples, nil
}

// queryPLC runs q for the single PLC it names.
func (s *Store) queryPLC(ctx context.Context, q Query) ([]Sample, error) {
	where, args := "plc_name = ? AND tag_name = ?", []any{q.PLCName, q.Tag}
	if !q.From.IsZero() {
		where, args = where+" AND ts_unix_nano >= ?", append(args, unixNano(q.From))
	}
	if !q.To.IsZero() {
		where, args = where+" AND ts_unix_nano <= ?", append(args, unixNano(q.To))
	}
	order := "ts_unix_nano ASC, id ASC"
	if q.From.IsZero() {
		order = "ts_unix_nano DESC, id DESC" // newest first; reversed below
	}
	rows, err := s.db.QueryContext(ctx, "SELECT plc_name, tag_name, ts_unix_nano, value, quality FROM tag_samples WHERE "+where+" ORDER BY "+order+" LIMIT ?", append(args, q.Limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var samples []Sample
	for rows.Next() {
		var sample Sample
		var ts int64
		var value string
		if err := rows.Scan(&sample.PLCName, &sample.Tag, &ts, &value, &sample.Quality); err != nil {
			return nil, err
		}
		sample.Timestamp = time.Unix(0, ts).UTC()
		sample.Value = value
		samples = append(samples, sample)
	}
	if q.From.IsZero() {
		slices.Reverse(samples)
	}
	return samples, rows.Err()
}

// plcNames lists the PLCs with stored samples. Each step jumps to the next name
// in the index, so the cost depends on the number of PLCs, not of samples.
func (s *Store) plcNames(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `WITH RECURSIVE names(name) AS (
		SELECT min(plc_name) FROM tag_samples
		UNION ALL
		SELECT (SELECT min(plc_name) FROM tag_samples WHERE plc_name > names.name) FROM names WHERE names.name IS NOT NULL
	) SELECT name FROM names WHERE name IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// unixNano is t.UnixNano limited to the years an int64 can hold (1678 to 2262),
// outside of which the standard library result is undefined.
func unixNano(t time.Time) int64 {
	switch {
	case t.Before(time.Unix(0, math.MinInt64)):
		return math.MinInt64
	case t.After(time.Unix(0, math.MaxInt64)):
		return math.MaxInt64
	}
	return t.UnixNano()
}

func (s *Store) VacuumInto(ctx context.Context, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "lgb-snapshot.db")
	_ = os.Remove(path)
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf("VACUUM INTO %s", sqlQuote(path))); err != nil {
		return "", err
	}
	return path, nil
}

func (s *Store) migrate(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS tag_samples (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		plc_name TEXT NOT NULL,
		tag_name TEXT NOT NULL,
		ts_unix_nano INTEGER NOT NULL,
		value TEXT NOT NULL,
		quality TEXT NOT NULL DEFAULT 'good'
	);
	CREATE INDEX IF NOT EXISTS idx_tag_samples_lookup ON tag_samples(plc_name, tag_name, ts_unix_nano);`)
	return err
}

func stringify(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 32)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return fmt.Sprint(x)
	}
}

func sqlQuote(path string) string {
	out := "'"
	for _, r := range path {
		if r == '\'' {
			out += "''"
			continue
		}
		out += string(r)
	}
	return out + "'"
}
