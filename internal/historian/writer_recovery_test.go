package historian_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/historian"
)

// lockStore opens a store and returns a function that takes an exclusive lock
// on its database from another connection, as a second process would.
func lockStore(t *testing.T) (*historian.Store, func() (unlock func())) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lgb.db")
	store, err := historian.Open(context.Background(), path, historian.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open second connection: %v", err)
	}
	other.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = other.Close(); _ = store.Close() })

	exec := func(q string) {
		if _, err := other.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return store, func() func() {
		exec("BEGIN EXCLUSIVE")
		return func() { exec("COMMIT") }
	}
}

// TestWriter_RecoversAfterFailedInsert: a database locked for a moment delays
// samples; it must not lose them or stop the writer.
func TestWriter_RecoversAfterFailedInsert(t *testing.T) {
	t.Parallel()
	store, lock := lockStore(t)
	w := historian.NewWriter(store, historian.WriterOptions{BufferSize: 100, BatchSize: 5, FlushInterval: 10 * time.Millisecond})
	w.Start(context.Background())

	unlock := lock()
	ts := enqueueSamples(t, w, 12) // more than two batches
	time.Sleep(60 * time.Millisecond)
	unlock()

	deadline := time.Now().Add(2 * time.Second)
	for countSamples(t, store, ts) < 12 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := countSamples(t, store, ts); got != 12 {
		t.Fatalf("stored %d samples; want 12", got)
	}
	if w.Dropped() != 0 {
		t.Errorf("Dropped() = %d; want 0", w.Dropped())
	}
	if err := w.Stop(context.Background()); err != nil {
		t.Errorf("Stop after a recovered failure = %v; want nil", err)
	}
}

// TestWriter_FailingStoreIsBounded: while inserts fail the writer keeps at most
// one batch besides the buffer, and Stop reports the samples it could not save.
func TestWriter_FailingStoreIsBounded(t *testing.T) {
	t.Parallel()
	store, lock := lockStore(t)
	w := historian.NewWriter(store, historian.WriterOptions{BufferSize: 4, BatchSize: 2, FlushInterval: 10 * time.Millisecond, FlushTimeout: 10 * time.Second})
	w.Start(context.Background())
	unlock := lock()
	defer unlock()

	accepted := 0
	for i := 0; i < 40; i++ {
		err := w.Enqueue(context.Background(), historian.Sample{PLCName: "plc-a", Tag: "Temp", Timestamp: time.Now(), Value: i})
		if err == nil {
			accepted++
		} else if !errors.Is(err, historian.ErrBufferFull) {
			t.Fatalf("Enqueue: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	if accepted > 6 {
		t.Errorf("accepted %d samples; want at most 6 (buffer 4 + batch 2)", accepted)
	}
	// A write on a locked database waits out the 5 s busy timeout before it fails.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := w.Stop(ctx); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Stop = %v; want the final flush error", err)
	}
}
