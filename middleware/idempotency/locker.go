package idempotency

import (
	"sync"

	"github.com/gofiber/fiber/v3"
)

// maxLockWaiters is how many requests MemoryLock lets wait for one key: each holds a connection and a goroutine.
const maxLockWaiters = 100

// ErrTooManyWaiters is returned by MemoryLock when maxLockWaiters requests already wait for the key.
var ErrTooManyWaiters = fiber.NewError(fiber.StatusConflict, "too many requests are waiting for this idempotency key")

// ErrRequestInProgress is returned by ConflictLock for a key another request holds: the first request
// with the key is still running. It answers 409 Conflict, as draft-ietf-httpapi-idempotency-key-header-09
// Section 2.7 asks; the client retries once that request is done and gets its stored response. A Locker
// of your own answers the same by returning it.
var ErrRequestInProgress = fiber.NewError(fiber.StatusConflict, "a request with this idempotency key is still in progress")

// Locker locks a string key. Lock either takes the key or returns an error: one that waits until the
// caller holds the key, as MemoryLock does, makes a duplicate wait for the request ahead of it, and one that
// returns ErrRequestInProgress, as ConflictLock does, has it answered with 409 Conflict at once. The
// middleware passes a *fiber.Error Lock returns to the error handler as it is.
type Locker interface {
	Lock(key string) error
	Unlock(key string) error
}

type countedLock struct {
	mu     sync.Mutex
	locked int
}

// MemoryLock coordinates access to idempotency keys using in-memory locks.
// MemoryLock is safe for concurrent use.
type MemoryLock struct {
	keys map[string]*countedLock
	mu   sync.Mutex
}

// Lock acquires the lock for the provided key, creating it when necessary.
func (l *MemoryLock) Lock(key string) error {
	l.mu.Lock()
	if l.keys == nil {
		l.keys = make(map[string]*countedLock)
	}
	lock, ok := l.keys[key]
	if !ok {
		lock = new(countedLock)
		l.keys[key] = lock
	}
	if lock.locked > maxLockWaiters {
		l.mu.Unlock()
		return ErrTooManyWaiters
	}
	lock.locked++
	l.mu.Unlock()

	lock.mu.Lock()

	return nil
}

// Unlock releases the lock associated with the provided key.
func (l *MemoryLock) Unlock(key string) error {
	l.mu.Lock()
	lock, ok := l.keys[key]
	if !ok {
		// This happens if we try to unlock an unknown key
		l.mu.Unlock()
		return nil
	}
	l.mu.Unlock()

	lock.mu.Unlock()

	l.mu.Lock()
	lock.locked--
	if lock.locked <= 0 {
		// This happens if countedLock is used to Lock and Unlock the same number of times
		// So, we can delete the key to prevent memory leak
		delete(l.keys, key)
	}
	l.mu.Unlock()

	return nil
}

// NewMemoryLock creates a MemoryLock ready for use.
func NewMemoryLock() *MemoryLock {
	return &MemoryLock{
		keys: make(map[string]*countedLock),
	}
}

var _ Locker = (*MemoryLock)(nil)

// ConflictLock coordinates access to idempotency keys in memory, for this process only, refusing a key
// another request holds with ErrRequestInProgress instead of waiting for it. The zero value is ready to
// use. ConflictLock is safe for concurrent use.
type ConflictLock struct {
	keys map[string]struct{}
	mu   sync.Mutex
}

// Lock takes the key, or returns ErrRequestInProgress when another holder has it.
func (l *ConflictLock) Lock(key string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.keys == nil {
		l.keys = make(map[string]struct{})
	}
	if _, held := l.keys[key]; held {
		return ErrRequestInProgress
	}
	l.keys[key] = struct{}{}
	return nil
}

// Unlock releases the key. Releasing a key nobody holds does nothing.
func (l *ConflictLock) Unlock(key string) error {
	l.mu.Lock()
	delete(l.keys, key)
	l.mu.Unlock()
	return nil
}

// NewConflictLock creates a ConflictLock ready for use.
func NewConflictLock() *ConflictLock {
	return &ConflictLock{keys: make(map[string]struct{})}
}

var _ Locker = (*ConflictLock)(nil)
