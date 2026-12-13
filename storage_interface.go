package fiber

import (
	"context"
	"time"
)

// Storage interface for communicating with different database/key-value
// providers
type Storage interface {
	// GetWithContext gets the value for the given key with a context.
	// `nil, nil` is returned when the key does not exist
	GetWithContext(ctx context.Context, key string) ([]byte, error)

	// Get gets the value for the given key.
	// `nil, nil` is returned when the key does not exist
	Get(key string) ([]byte, error)

	// SetWithContext stores the given value for the given key
	// with an expiration value, 0 means no expiration.
	// Empty key or value will be ignored without an error.
	SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error

	// Set stores the given value for the given key along
	// with an expiration value, 0 means no expiration.
	// Empty key or value will be ignored without an error.
	Set(key string, val []byte, exp time.Duration) error

	// DeleteWithContext deletes the value for the given key with a context.
	// It returns no error if the storage does not contain the key,
	DeleteWithContext(ctx context.Context, key string) error

	// Delete deletes the value for the given key.
	// It returns no error if the storage does not contain the key,
	Delete(key string) error

	// ResetWithContext resets the storage and deletes all keys with a context.
	ResetWithContext(ctx context.Context) error

	// Reset resets the storage and delete all keys.
	Reset() error

	// Close closes the storage and will stop any running garbage
	// collectors and open connections.
	Close() error
}

// IncrementStorage is an optional capability of a Storage: atomic counters that
// expire. Middleware detects it with a type assertion, as the limiter's
// AtomicFixedWindow does, and falls back to Get and Set under its own lock when
// a Storage lacks it. A storage that many processes share, such as Redis, makes
// the counters exact across all of them.
type IncrementStorage interface {
	// IncrementWithContext atomically adds delta to the counter under key and
	// returns the new count and the time left until the counter expires, never
	// more than the counter still lives, since a limiter relies on it. A key
	// that holds no live counter with an expiry starts a new counter at delta,
	// expiring after exp, which must be positive. The expiry of a live counter
	// never changes. A delta below 1 never starts a counter: for a key without
	// a live counter it stores nothing and returns 0 and 0. A key holding a
	// value that is not a counter may return an error.
	//
	// A delta below 0 gives hits back to one window's counter, whose time left
	// exp bounds: it applies only to a live counter with at most exp left, at
	// the store's resolution with exp rounded up, and only if the count stays
	// at 0 or above. Otherwise it changes nothing and returns the live
	// counter's count and time left. A later window's counter has more left
	// than the bound unless the credit took about a window to arrive, so a
	// late credit misses it.
	IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (count int64, ttl time.Duration, err error)
}
