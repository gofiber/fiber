package limiter

import (
	"context"
	"fmt"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/redact"
)

// counterPrefix namespaces the counters of AtomicFixedWindow. It is not under
// storagePrefix, so a counter never lands on an entry FixedWindow or
// SlidingWindow keeps in the same Storage, whose value is no counter.
const counterPrefix = "limiter-count:"

// AtomicFixedWindow is a fixed-window strategy that counts each hit with one
// atomic increment of a Storage that implements fiber.IncrementStorage, such as
// Redis. Limiters on several instances that share such a Storage then admit at
// most Max requests per window and key between them, where FixedWindow and
// SlidingWindow only serialize the requests of one limiter.
//
// As in FixedWindow, a window opens with the first hit of its key and lasts
// Expiration; the Storage keeps that time, so the clocks of the instances do not
// have to agree. Opting in moves the counters under their own keys, so windows
// start over once.
//
// Without such a Storage, including with the built-in store, it is FixedWindow.
type AtomicFixedWindow struct{}

// New creates a new atomic fixed window middleware handler. Unset fields of cfg take their defaults.
func (AtomicFixedWindow) New(cfg *Config) fiber.Handler {
	cfg = withDefaults(cfg)
	counters, ok := cfg.Storage.(fiber.IncrementStorage)
	if !ok {
		return FixedWindow{}.New(cfg)
	}
	shouldRedact := !cfg.DisableValueRedaction

	return func(c fiber.Ctx) error {
		maxRequests, ok := cfg.limit(c)
		if !ok {
			return c.Next()
		}

		windowSec := windowSeconds(cfg.ExpirationFunc(c), cfg.Expiration)
		window, _ := secondsToDuration(windowSec) // saturates at the longest Duration

		// The concatenation copies the key, which may point into request memory, for a Storage that keeps it.
		key := counterPrefix + boundKey(cfg.KeyGenerator(c))
		ctx := c.Context()

		// Read before the increment, so start+ttl is never later than the end of the window the Storage keeps.
		var start time.Time
		if cfg.SkipFailedRequests || cfg.SkipSuccessfulRequests {
			start = cfg.now()
		}
		count, ttl, err := counters.IncrementWithContext(ctx, key, 1, window)
		if err != nil {
			return fmt.Errorf("limiter: failed to count key %q in storage: %w", redact.Value(key, shouldRedact), err)
		}

		// Reset rounds up, while a hit is only given back before the window ends by this instance's clock,
		// to the sub-second, so the last second of a Redis ttl counts.
		resetInSec := max(ceilSeconds(ttl), 1)
		windowEnd := start.Add(ttl)

		// A negative limit refuses every request, whatever late credits did to the count.
		remaining := -1
		if maxRequests > 0 && count <= int64(maxRequests) {
			remaining = maxRequests - int(count)
		}

		if remaining < 0 {
			err = cfg.reject(c, resetInSec)
			// SkipFailedRequests does not count a refusal unless a custom LimitReached answers it below 400.
			if cfg.SkipFailedRequests && failedRefusal(c, err) && cfg.now().Before(windowEnd) {
				if _, creditErr := credit(ctx, counters, key, window); creditErr != nil {
					return creditErr
				}
			}
			return err
		}

		err = c.Next()

		// A window that has ended keeps what it counted: its counter may already belong to the next window.
		if cfg.skipsHit(c, err) && cfg.now().Before(windowEnd) {
			left, creditErr := credit(ctx, counters, key, window)
			if creditErr != nil {
				return creditErr
			}
			remaining = maxRequests - left
		}

		cfg.setRateLimitHeaders(c, maxRequests, remaining, resetInSec)

		return err
	}
}

// credit gives a hit back and returns how many hits the window then holds,
// saturated to an int.
func credit(ctx context.Context, counters fiber.IncrementStorage, key string, window time.Duration) (int, error) {
	count, _, err := counters.IncrementWithContext(ctx, key, -1, window)
	if err != nil {
		return 0, errPersist(err)
	}
	return int(min(max(count, 0), int64(maxInt))), nil
}

// maxInt is the largest int, for saturating counts that a Storage returns as int64.
const maxInt = int(^uint(0) >> 1)

// ceilSeconds rounds d up to whole seconds.
func ceilSeconds(d time.Duration) uint64 {
	if d <= 0 {
		return 0
	}
	secs := uint64(d / time.Second)
	if d%time.Second != 0 {
		secs++
	}
	return secs
}
