package memory

import (
	"math"
	"testing"
	"time"

	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/require"
)

func Test_Memory(t *testing.T) {
	t.Parallel()
	store := New()
	var (
		key     = "john-internal"
		val any = []byte("doe")
		exp     = 1 * time.Second
	)

	store.Set(key, val, 0)
	require.Equal(t, val, store.Get(key))
	require.Nil(t, store.Get("empty"))

	store.Set(key, val, exp)
	require.Eventually(t, func() bool { return store.Get(key) == nil }, 3*time.Second, 10*time.Millisecond)

	// Set again with no expiration
	store.Set(key, val, 0)
	require.Equal(t, val, store.Get(key))

	store.Delete(key)
	require.Nil(t, store.Get(key))

	store.Set("john-reset", val, 0)
	store.Set("doe-reset", val, 0)
	store.Reset()
	require.Nil(t, store.Get("john-reset"))
	require.Nil(t, store.Get("doe-reset"))
}

// setWithinSecond stores key while the cached clock holds still.
func setWithinSecond(t *testing.T, store *Storage, key string, val any, ttl time.Duration) uint32 {
	t.Helper()
	for range 100 {
		now := utils.Timestamp()
		store.Set(key, val, ttl)
		if utils.Timestamp() == now {
			return now
		}
	}
	t.Fatal("cached clock kept ticking during Set")
	return 0
}

// expiryOf returns the whole-second expiry stored for key, 0 for a key that is not stored.
func expiryOf(store *Storage, key string) uint32 {
	store.mu.RLock()
	defer store.mu.RUnlock()
	if stored, ok := store.data[key]; ok {
		return stored.e
	}
	return 0
}

func Test_Memory_TTLRoundsUp(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name string
		ttl  time.Duration
		// want is the expiry in seconds after the current one; 0 keeps it forever.
		want uint32
	}{
		{name: "sub-second rounds up to one second", ttl: 500 * time.Millisecond, want: 1},
		{name: "whole seconds are kept", ttl: time.Second, want: 1},
		{name: "fractions round up rather than down", ttl: 1900 * time.Millisecond, want: 2},
		{name: "zero keeps the entry forever", ttl: 0, want: 0},
		{name: "negative keeps the entry forever", ttl: -time.Second, want: 0},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := New()
			now := setWithinSecond(t, store, "key", "value", tc.ttl)

			want := tc.want
			if want != 0 {
				want += now
			}
			require.Equal(t, want, expiryOf(store, "key"))
			require.Equal(t, "value", store.Get("key"), "a positive ttl must not be stored already expired")
		})
	}
}

func Test_Memory_SubSecondTTLExpires(t *testing.T) {
	t.Parallel()
	store := New()
	store.Set("key", "value", 500*time.Millisecond)
	require.Equal(t, "value", store.Get("key"))
	require.Eventually(t, func() bool { return store.Get("key") == nil }, 3*time.Second, 10*time.Millisecond)
}

func Benchmark_Memory(b *testing.B) {
	keyLength := 1000
	keys := make([]string, keyLength)
	for i := range keyLength {
		keys[i] = utils.UUIDv4()
	}
	value := []byte("joe")

	ttl := 2 * time.Second
	b.Run("fiber_memory", func(b *testing.B) {
		d := New()
		b.ReportAllocs()
		for b.Loop() {
			for _, key := range keys {
				d.Set(key, value, ttl)
			}
			for _, key := range keys {
				_ = d.Get(key)
			}
			for _, key := range keys {
				d.Delete(key)
			}
		}
	})
}

func Test_Memory_CeilSecondsSaturates(t *testing.T) {
	t.Parallel()
	// Rounding must not overflow into a wrapped, tiny TTL.
	require.Equal(t, uint32(math.MaxUint32), ceilSeconds(time.Duration(math.MaxInt64)))
	require.Equal(t, uint32(math.MaxUint32), ceilSeconds(time.Duration(math.MaxInt64)-1))
	require.Equal(t, uint32(1), ceilSeconds(time.Nanosecond))
	require.Equal(t, uint32(2), ceilSeconds(time.Second+time.Nanosecond))
}

func Test_Memory_MaxTTLDoesNotWrap(t *testing.T) {
	t.Parallel()
	store := New()
	store.Set("max", "v", time.Duration(math.MaxInt64))

	// The absolute expiry must saturate rather than wrap past the current
	// timestamp, which would expire an effectively infinite TTL at once.
	require.Equal(t, "v", store.Get("max"))
	require.Equal(t, uint32(math.MaxUint32), expiryOf(store, "max"))
}

func Test_Memory_DeleteIf(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"match", "mismatch", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			store := New()
			if scenario != "missing" {
				store.Set("key", "value", 0)
			}
			called := false
			deleted := store.DeleteIf("key", func(value any) bool {
				called = true
				require.Equal(t, "value", value)
				return scenario == "match"
			})
			require.Equal(t, scenario != "missing", called)
			require.Equal(t, scenario == "match", deleted)
			if scenario == "mismatch" {
				require.Equal(t, "value", store.Get("key"))
			} else {
				require.Nil(t, store.Get("key"))
			}
		})
	}
}

// A key that is stored keeps the copy it was first stored under: a later Set of the key
// hands over a new value and a new expiry, and nothing of the key it was called with,
// which the caller may write over once Set returns.
func Test_Memory_SetKeepsItsOwnKey(t *testing.T) {
	t.Parallel()
	store := New()
	buf := []byte("client-a")
	key := utils.UnsafeString(buf)

	store.Set(key, 1, 0)
	now := setWithinSecond(t, store, key, 2, time.Hour)
	copy(buf, "client-b")

	require.Equal(t, 2, store.Get("client-a"), "the second Set replaced the value")
	require.Equal(t, now+3600, expiryOf(store, "client-a"), "and the expiry")
	require.Nil(t, store.Get("client-b"), "the stored key is not the buffer of the caller")

	// A key that was deleted is stored anew, under a copy of its own again.
	store.Delete("client-a")
	copy(buf, "client-a")
	store.Set(key, 3, 0)
	copy(buf, "client-c")
	require.Equal(t, 3, store.Get("client-a"))
	require.Nil(t, store.Get("client-c"))
}

// A value read before a Set of its key is the value that was stored then.
func Test_Memory_GetIsNotChangedByALaterSet(t *testing.T) {
	t.Parallel()
	store := New()
	store.Set("key", "first", 0)
	first := store.Get("key")
	store.Set("key", "second", 0)
	require.Equal(t, "first", first)
	require.Equal(t, "second", store.Get("key"))
}

// Storing a key again allocates nothing: the rate limiter does it on every request.
//
// Intentionally not parallel: testing.AllocsPerRun panics when called from a parallel test.
func Test_Memory_SetOfAStoredKeyDoesNotAllocate(t *testing.T) {
	store := New()
	value := any(new(int))
	store.Set("203.0.113.7", value, time.Minute)

	allocs := testing.AllocsPerRun(100, func() {
		store.Set("203.0.113.7", value, time.Minute)
	})
	require.Zero(t, allocs)
}
