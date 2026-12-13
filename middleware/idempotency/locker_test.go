package idempotency_test

import (
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3/middleware/idempotency"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_ConflictLock pins that ConflictLock refuses a key another holder has, per key and at once, and takes
// it again once it is unlocked.
func Test_ConflictLock(t *testing.T) {
	t.Parallel()
	l := idempotency.NewConflictLock()
	require.NoError(t, l.Lock("a"))
	require.ErrorIs(t, l.Lock("a"), idempotency.ErrRequestInProgress)
	require.NoError(t, l.Lock("b"), "the lock is per key")
	require.NoError(t, l.Unlock("a"))
	require.NoError(t, l.Lock("a"))
	require.NoError(t, l.Unlock("a"))
	require.NoError(t, l.Unlock("b"))
	require.NoError(t, l.Unlock("missing"))

	t.Run("zero value", func(t *testing.T) {
		t.Parallel()
		var l idempotency.ConflictLock
		require.NoError(t, l.Lock("zero"))
		require.ErrorIs(t, l.Lock("zero"), idempotency.ErrRequestInProgress)
		require.NoError(t, l.Unlock("zero"))
		require.NoError(t, l.Unlock("missing"))
	})
}

func Test_MemoryLock(t *testing.T) {
	t.Parallel()
	l := idempotency.NewMemoryLock()
	require.NoError(t, l.Lock("a"))

	// Test that the same lock cannot be acquired again while held
	{
		done := make(chan struct{})
		go func() {
			defer close(done)

			assert.NoError(t, l.Lock("a"))
		}()

		select {
		case <-done:
			t.Fatal("lock acquired again")
		case <-time.After(time.Second):
			// Expected: goroutine should still be blocked
		}
	}

	// Release lock "a" to prevent goroutine leak
	require.NoError(t, l.Unlock("a"))

	require.NoError(t, l.Lock("b"))
	require.NoError(t, l.Unlock("b"))
	require.NoError(t, l.Lock("b"))
	require.NoError(t, l.Unlock("b"))

	// Test unlocking non-existent lock (should succeed)
	require.NoError(t, l.Unlock("c"))

	require.NoError(t, l.Lock("d"))
	require.NoError(t, l.Unlock("d"))

	t.Run("zero value", func(t *testing.T) {
		t.Parallel()
		var l idempotency.MemoryLock

		require.NoError(t, l.Lock("zero"))
		require.NoError(t, l.Unlock("zero"))
		require.NoError(t, l.Unlock("missing"))
	})
}

func Benchmark_MemoryLock(b *testing.B) {
	keys := make([]string, 50_000_000)
	for i := range keys {
		keys[i] = strconv.Itoa(i)
	}

	lock := idempotency.NewMemoryLock()

	for i := 0; b.Loop(); i++ {
		key := keys[i]
		if err := lock.Lock(key); err != nil {
			b.Fatal(err)
		}
		if err := lock.Unlock(key); err != nil {
			b.Fatal(err)
		}
	}
}

func Benchmark_MemoryLock_Parallel(b *testing.B) {
	// In order to prevent using repeated keys I pre-allocate keys
	keys := make([]string, 1_000_000)
	for i := range keys {
		keys[i] = strconv.Itoa(i)
	}

	b.Run("UniqueKeys", func(b *testing.B) {
		lock := idempotency.NewMemoryLock()
		var keyI atomic.Int32
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(p *testing.PB) {
			for p.Next() {
				i := int(keyI.Add(1)) % len(keys)
				key := keys[i]
				if err := lock.Lock(key); err != nil {
					b.Fatal(err)
				}
				if err := lock.Unlock(key); err != nil {
					b.Fatal(err)
				}
			}
		})
	})

	b.Run("RepeatedKeys", func(b *testing.B) {
		lock := idempotency.NewMemoryLock()
		var keyI atomic.Int32
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(p *testing.PB) {
			for p.Next() {
				// Division by 3 ensures that index will be repeated exactly 3 times
				i := int(keyI.Add(1)) / 3 % len(keys)
				key := keys[i]
				if err := lock.Lock(key); err != nil {
					b.Fatal(err)
				}
				if err := lock.Unlock(key); err != nil {
					b.Fatal(err)
				}
			}
		})
	})
}
