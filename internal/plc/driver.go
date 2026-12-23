package plc

import (
	"context"
	"errors"
	"time"

	errs "github.com/fgjcarlos/lgb/internal/errors"
)

// Re-export PLC-domain sentinels from internal/errors for ergonomic local use
// (design §8, PLC-ERR-1.2).
var (
	// ErrPLCConnect is returned when a TCP/CIP connection cannot be established.
	ErrPLCConnect = errs.ErrPLCConnect

	// ErrPLCRead is returned when a tag read operation fails.
	ErrPLCRead = errs.ErrPLCRead

	// ErrPLCWrite is returned when a tag write operation fails.
	ErrPLCWrite = errs.ErrPLCWrite

	// ErrPLCTimeout is returned when a PLC operation exceeds its deadline.
	ErrPLCTimeout = errs.ErrPLCTimeout
)

// ErrPLCNotFound is returned by Manager.WriteTag when the requested PLC name is
// not registered in the manager. It is distinct from plcstore.ErrPLCNotFound
// (which covers missing rows in the config store) — this one covers an absent
// driver worker in the in-memory manager.
var ErrPLCNotFound = errors.New("plc not found in manager")

// Driver is the boundary interface for PLC tag I/O.
//
// Implementations MUST be safe for concurrent use: the Manager's scan loop
// reads while the write surfaces (HTTP, DCMD, OPC UA) call WriteTag.
//
// The Manager is responsible for calling Connect before any tag operations.
// ReadTag/WriteTag/ReadMulti will return ErrPLCConnect if called while
// disconnected (AutoConnect is always disabled).
type Driver interface {
	// Connect establishes a CIP session to the PLC. ctx cancellation is
	// respected before the dial; once a dial is in progress it runs to
	// completion or SocketTimeout (gologix limitation).
	Connect(ctx context.Context) error

	// Close gracefully tears down the CIP session and releases resources.
	Close() error

	// ReadTag reads a single PLC tag into dest. dest must be a pointer to a
	// supported scalar type or a pre-allocated slice. For []bool, len(dest)
	// must be a multiple of 32.
	ReadTag(tag string, dest any) error

	// WriteTag writes val to the named PLC tag. val must be a supported scalar
	// or slice type.
	WriteTag(tag string, val any) error

	// ReadMulti reads multiple tags, batching scalar tags into as few CIP
	// Multi-Service requests as possible. tags and dests must have equal
	// length; each dests[i] must be a valid dest for ReadTag(tags[i], dests[i]).
	// The returned slice holds one error per tag (nil on success) so a failing
	// tag degrades only itself. The second return value is non-nil only when
	// the arguments are invalid (length mismatch), in which case no I/O occurs.
	ReadMulti(tags []string, dests []any) ([]error, error)

	// Connected returns true if the CIP session is currently established. It
	// MUST turn false when an operation loses the session: the Manager only
	// reconnects when it does.
	Connected() bool
}

// Option is a functional option for configuring a Driver.
type Option func(*options)

// options holds the resolved configuration for a Driver instance.
type options struct {
	// RetryInitial is the initial delay before the first reconnection attempt.
	// Zero resolves to 1 second.
	RetryInitial time.Duration

	// RetryMax is the maximum delay between reconnection attempts.
	// Zero resolves to 30 seconds.
	RetryMax time.Duration

	// MaxAttempts is the total number of connection attempts allowed.
	// Zero means unlimited retries.
	MaxAttempts int
}

// WithRetryInitial sets the initial retry delay (default 1s).
func WithRetryInitial(d time.Duration) Option {
	return func(o *options) { o.RetryInitial = d }
}

// WithRetryMax sets the maximum retry delay (default 30s).
func WithRetryMax(d time.Duration) Option {
	return func(o *options) { o.RetryMax = d }
}

// WithMaxAttempts sets the maximum number of connection attempts (default 0 = unlimited).
func WithMaxAttempts(n int) Option {
	return func(o *options) { o.MaxAttempts = n }
}

// applyDefaults fills in zero-value fields with safe defaults.
func (o *options) applyDefaults() {
	if o.RetryInitial <= 0 {
		o.RetryInitial = time.Second
	}
	if o.RetryMax <= 0 {
		o.RetryMax = 30 * time.Second
	}
}
