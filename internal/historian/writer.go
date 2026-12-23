package historian

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"
)

// ErrBufferFull is returned by Enqueue when the writer buffer is full: the
// sample is dropped instead of blocking the caller (the PLC scan, #123).
var ErrBufferFull = errors.New("historian: writer buffer full, sample dropped")

// defaultFlushTimeout bounds the final flush performed while the writer shuts
// down. The final flush runs with a context detached from the caller's, so it
// needs a deadline of its own.
const defaultFlushTimeout = 5 * time.Second

type WriterOptions struct {
	BufferSize    int
	BatchSize     int
	FlushInterval time.Duration
	// FlushTimeout bounds the final flush performed when the writer shuts down.
	// Defaults to defaultFlushTimeout.
	FlushTimeout time.Duration
	// Log receives write failures and recoveries. Defaults to slog.Default().
	Log *slog.Logger
}

type Writer struct {
	store *Store
	opts  WriterOptions
	ch    chan Sample
	stop  chan struct{} // closed by Stop
	done  chan struct{} // closed when run returns
	// finalErr is the final flush error; read it only after done is closed.
	finalErr error
	// dropped counts samples rejected by Enqueue because the buffer was full.
	dropped atomic.Uint64
}

func NewWriter(store *Store, opts WriterOptions) *Writer {
	if opts.BufferSize <= 0 {
		opts.BufferSize = 1024
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 100
	}
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = time.Second
	}
	if opts.FlushTimeout <= 0 {
		opts.FlushTimeout = defaultFlushTimeout
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	return &Writer{store: store, opts: opts, ch: make(chan Sample, opts.BufferSize), stop: make(chan struct{}), done: make(chan struct{})}
}

func (w *Writer) Start(ctx context.Context) {
	go w.run(ctx)
}

// Enqueue buffers a sample for the background writer without ever blocking:
// when the buffer is full (slow or stalled store) the sample is dropped,
// counted in Dropped and ErrBufferFull is returned (#123).
func (w *Writer) Enqueue(ctx context.Context, sample Sample) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case w.ch <- sample:
		return nil
	default:
		w.dropped.Add(1)
		return ErrBufferFull
	}
}

// Dropped returns the total number of samples Enqueue dropped because the
// buffer was full.
func (w *Writer) Dropped() uint64 {
	return w.dropped.Load()
}

// Stop flushes the buffered samples and stops the writer. It returns the error
// of that final flush, i.e. non-nil only when samples were lost.
func (w *Writer) Stop(ctx context.Context) error {
	close(w.stop)
	select {
	case <-w.done:
		return w.finalErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// run batches samples into the store. A failed insert (locked database, full
// disk) keeps the batch and retries it on every tick. Meanwhile at most
// BatchSize samples are held here; the rest wait in the buffer, where Enqueue
// drops and counts what does not fit.
func (w *Writer) run(ctx context.Context) {
	defer close(w.done)
	ticker := time.NewTicker(w.opts.FlushInterval)
	defer ticker.Stop()
	batch := make([]Sample, 0, w.opts.BatchSize)
	failures := 0 // consecutive failed flushes
	flush := func(fctx context.Context) error {
		if len(batch) == 0 {
			return nil
		}
		if err := w.store.InsertBatch(fctx, batch); err != nil {
			failures++
			if failures == 1 && ctx.Err() == nil {
				w.opts.Log.Warn("historian write failed, retrying",
					slog.String("component", "historian"),
					slog.String("err", err.Error()))
			}
			return err
		}
		if failures > 0 {
			w.opts.Log.Info("historian write recovered",
				slog.String("component", "historian"),
				slog.Int("failed_attempts", failures),
				slog.Uint64("dropped_total", w.Dropped()))
			failures = 0
		}
		batch = batch[:0]
		return nil
	}

	// finalFlush persists everything still buffered while the writer shuts
	// down. The writer's context may already be cancelled at that point, so the
	// insert runs with a detached context bounded by FlushTimeout: the final
	// batch must not be lost (issue #90).
	finalFlush := func() {
		for drained := false; !drained; {
			select {
			case sample := <-w.ch:
				batch = append(batch, sample)
			default:
				drained = true
			}
		}
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.opts.FlushTimeout)
		defer cancel()
		w.finalErr = flush(fctx)
	}

	for {
		in := w.ch
		if len(batch) >= w.opts.BatchSize {
			in = nil // the full batch failed to flush: wait for the next tick
		}
		select {
		case <-ctx.Done():
			finalFlush()
			return
		case <-w.stop:
			finalFlush()
			return
		case sample := <-in:
			batch = append(batch, sample)
			if len(batch) >= w.opts.BatchSize && failures == 0 {
				_ = flush(ctx)
			}
		case <-ticker.C:
			_ = flush(ctx)
		}
	}
}
