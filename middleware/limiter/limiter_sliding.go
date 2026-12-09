package limiter

import (
	"context"
	"math"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// SlidingWindow implements the sliding-window rate limiting strategy.
type SlidingWindow struct{}

// New creates a new sliding window middleware handler. Unset fields of cfg take their defaults.
func (SlidingWindow) New(cfg *Config) fiber.Handler {
	cfg = withDefaults(cfg)

	// Limiter variables
	locks := new(keyedMutex)

	// Create manager to simplify storage operations ( see manager.go )
	manager := newManager(cfg.Storage, !cfg.DisableValueRedaction)

	// Update timestamp every second
	utils.StartTimeStampUpdater()

	// Return new handler
	return func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true or if the max is 0
		maxRequests, ok := cfg.limit(c)
		if !ok {
			return c.Next()
		}

		// Generate expiration from generator
		windowSec := windowSeconds(cfg.ExpirationFunc(c), cfg.Expiration)

		// The key may point into request memory the handler can rewrite: entryKey copies it for a Storage
		// that may keep it. The built-in store copies the keys it keeps, so only the re-read needs one.
		key := manager.entryKey(cfg.KeyGenerator(c))
		rereads := cfg.SkipSuccessfulRequests || cfg.SkipFailedRequests || !cfg.DisableHeaders

		// Lock entry
		mu := locks.lock(key)

		reqCtx := c.Context()

		// Get entry from pool and release when finished
		e, err := manager.get(reqCtx, key)
		if err != nil {
			mu.Unlock()
			return err
		}

		// Get timestamp
		ts := cfg.currentSecond()

		// Rotate window
		resetInSec := e.rotateSliding(ts, windowSec)
		windowExpiresAt := e.exp

		// Increment hits
		e.currHits++

		// Calculate how many hits can be made based on the current rate
		remaining := maxRequests - e.rate(resetInSec, windowSec)

		// A refusal answers 429, a failed request: SkipFailedRequests does not count it,
		// so a client that retries is not refused for longer than one that waits.
		uncounted := remaining < 0 && cfg.SkipFailedRequests
		if uncounted {
			e.currHits--
		}

		// Update storage. Garbage collect when the next window ends.
		// |--------------------------|--------------------------|
		//               ^            ^               ^          ^
		//              ts         e.exp   End sample window   End next window
		//               <------------>
		// 				   Reset In Sec
		// resetInSec = e.exp - ts - time until end of current window.
		// duration + expiration = end of next window.
		// Because we don't want to garbage collect in the middle of a window
		// we add the expiration to the duration.
		// Otherwise, after the end of "sample window", attackers could launch
		// a new request with the full window length.
		if setErr := manager.set(reqCtx, key, e, ttlDuration(resetInSec, windowSec)); setErr != nil {
			mu.Unlock()
			return errPersist(setErr)
		}

		// Unlock entry
		mu.Unlock()

		// Check if hits exceed the allowed maximum for this request
		if remaining < 0 {
			// A custom LimitReached can replace the 429: if SkipFailedRequests does not skip its status, the hit counts.
			recount := uncounted && cfg.customLimitReached
			if recount && manager.copiesKeys() {
				key = utils.CopyString(key)
			}
			err = cfg.reject(c, resetInSec)
			if recount && !failedRefusal(c, err) {
				if countErr := countSliding(reqCtx, cfg, manager, mu, key, windowExpiresAt, windowSec); countErr != nil {
					return countErr
				}
			}
			return err
		}

		if rereads && manager.copiesKeys() {
			key = utils.CopyString(key)
		}

		// Continue stack for reaching c.Res().StatusCode()
		// Store err for returning
		err = c.Next()

		skipHit := cfg.skipsHit(c, err)

		if skipHit || !cfg.DisableHeaders {
			// Lock entry
			mu.Lock()
			entry, getErr := manager.get(reqCtx, key)
			if getErr != nil {
				mu.Unlock()
				return getErr
			}
			e = entry

			ts = cfg.currentSecond()
			resetInSec = e.rotateSliding(ts, windowSec)

			if skipHit {
				if counter := e.hitBucket(windowExpiresAt, ts, windowSec); counter != nil && *counter > 0 {
					*counter--
				}
			}

			remaining = maxRequests - e.rate(resetInSec, windowSec)
			if setErr := manager.set(reqCtx, key, e, ttlDuration(resetInSec, windowSec)); setErr != nil {
				mu.Unlock()
				return errPersist(setErr)
			}
			// Unlock entry
			mu.Unlock()

			// We can continue, update RateLimit headers
			cfg.setRateLimitHeaders(c, maxRequests, remaining, resetInSec)
		}

		return err
	}
}

// countSliding counts the hit of a refusal whose response SkipFailedRequests does not skip, in the window it was taken in.
func countSliding(ctx context.Context, cfg *Config, m *manager, mu *sync.Mutex, key string, windowExpiresAt, windowSec uint64) error {
	mu.Lock()
	defer mu.Unlock()
	e, err := m.get(ctx, key)
	if err != nil {
		return err
	}
	// Read the time under the lock: another request may have rotated the entry since the refusal.
	ts := cfg.currentSecond()
	resetInSec := e.rotateSliding(ts, windowSec)
	if counter := e.hitBucket(windowExpiresAt, ts, windowSec); counter != nil {
		*counter++
	}
	if err := m.set(ctx, key, e, ttlDuration(resetInSec, windowSec)); err != nil {
		return errPersist(err)
	}
	return nil
}

func (e *item) rotateSliding(ts, windowSec uint64) uint64 {
	// Set expiration if entry does not exist
	if e.exp == 0 {
		e.exp = ts + windowSec
	} else if ts >= e.exp {
		// The entry has expired, handle the expiration.
		// Reset the current hits to 0.
		elapsed := ts - e.exp
		if elapsed >= windowSec {
			e.prevHits = 0
			e.currHits = 0
			e.exp = ts + windowSec
		} else {
			e.prevHits = e.currHits
			e.currHits = 0
			e.exp += windowSec
		}
	}

	// Calculate when it resets in seconds
	return e.exp - ts
}

func (e *item) rate(resetInSec, windowSec uint64) int {
	// weight = time until current window reset / total window length, capped at 1
	// since the open window may be longer than this request's
	weight := min(float64(resetInSec)/float64(windowSec), 1)

	return int(math.Ceil(float64(e.prevHits)*weight)) + e.currHits
}

// hitBucket returns the counter holding a hit from the window ending at hitWindowEnd, or nil if aged out.
func (e *item) hitBucket(hitWindowEnd, ts, windowSec uint64) *int {
	if ts < hitWindowEnd {
		return &e.currHits
	}

	if ts-hitWindowEnd < windowSec {
		return &e.prevHits
	}

	return nil
}
