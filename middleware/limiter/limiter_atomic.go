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

		// Read before the increment, so start+ttl is never later than the end of the window the Storage keeps,
		// and after it, so after+ttl is never earlier.
		var start, after time.Time
		skips := cfg.SkipFailedRequests || cfg.SkipSuccessfulRequests
		if skips {
			start = cfg.now()
		}
		count, ttl, err := counters.IncrementWithContext(ctx, key, 1, window)
		if err != nil {
			return fmt.Errorf("limiter: failed to count key %q in storage: %w", redact.Value(key, shouldRedact), err)
		}
		if skips {
			after = cfg.now()
		}
		h := hit{counters: counters, key: key, end: start.Add(ttl), expiry: after.Add(ttl)}

		// Reset rounds up, while a hit is only given back before the window ends by this instance's clock,
		// to the sub-second, so the last second of a Redis ttl counts.
		resetInSec := max(ceilSeconds(ttl), 1)

		// A negative limit refuses every request, whatever a Storage did to the count.
		remaining := -1
		if maxRequests > 0 && count <= int64(maxRequests) {
			remaining = maxRequests - int(count)
		}

		if remaining < 0 {
			// As in FixedWindow, SkipFailedRequests takes a refusal back before LimitReached runs,
			// and counts it again if a custom LimitReached answers it below 400.
			var uncounted bool
			if cfg.SkipFailedRequests {
				if now := cfg.now(); now.Before(h.end) {
					if _, err = h.giveBack(ctx, now); err != nil {
						return err
					}
					uncounted = true
				}
			}
			err = cfg.reject(c, resetInSec)
			if uncounted && cfg.customLimitReached && !failedRefusal(c, err) && cfg.now().Before(h.end) {
				if _, _, countErr := counters.IncrementWithContext(ctx, key, 1, window); countErr != nil {
					return errPersist(countErr)
				}
			}
			return err
		}

		err = c.Next()

		// A window that has ended keeps what it counted: its counter may already belong to the next window.
		if cfg.skipsHit(c, err) {
			if now := cfg.now(); now.Before(h.end) {
				left, creditErr := h.giveBack(ctx, now)
				if creditErr != nil {
					return creditErr
				}
				remaining = maxRequests - left
			}
		}

		cfg.setRateLimitHeaders(c, maxRequests, remaining, resetInSec)

		return err
	}
}

// creditSlack widens a credit's bound for clock drift between this instance and the Storage.
const creditSlack = 10 * time.Millisecond

// hit is a counted hit that a Skip option may give back. Its window ends at end by this
// instance's clock, and its counter expires no later than expiry.
type hit struct {
	end, expiry time.Time
	counters    fiber.IncrementStorage
	key         string
}

// giveBack takes the hit off its counter and returns how many hits the counter then holds,
// saturated to an int. The credit is bounded by the most time the counter can have left at now,
// so one that reaches the Storage after the window ended misses the next window's counter.
func (h *hit) giveBack(ctx context.Context, now time.Time) (int, error) {
	count, _, err := h.counters.IncrementWithContext(ctx, h.key, -1, h.expiry.Sub(now)+creditSlack)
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
