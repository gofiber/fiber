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

		// A refusal answers 429, which neither Skip option counts (see skipsRefusal),
		// so a client that retries is not refused for longer than one that waits.
		// Credit it back up front only for the built-in handler: a custom
		// LimitReached may answer a counted status, and giving the slot up
		// while it runs would admit a concurrent request and end the window
		// above Max when the hit is counted again.
		skipping := remaining < 0 && (cfg.SkipFailedRequests || cfg.SkipSuccessfulRequests)
		uncounted := skipping && !cfg.customLimitReached
		if uncounted {
			e.currHits--
		}

		// What a refused client is told to wait is read off the entry as this
		// request leaves it, and here: set hands the entry on to the storage.
		retryAfter := resetInSec
		if remaining < 0 && !cfg.DisableHeaders {
			retryAfter = e.retryAfter(ts, windowSec, maxRequests)
		}
		// A custom LimitReached is judged by the status it answers, which is
		// only known after it runs, so the header above is read off the entry
		// with the hit counted. If the refusal turns out skipped, the hit is
		// given back and the wait is the one the built-in handler would have
		// told: read it off the entry without the hit now, while it is here,
		// and correct the header then.
		skippedRetryAfter := retryAfter
		if skipping && cfg.customLimitReached && !cfg.DisableHeaders {
			e.currHits--
			skippedRetryAfter = e.retryAfter(ts, windowSec, maxRequests)
			e.currHits++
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
			// A custom LimitReached can replace the 429: its hit stayed counted
			// while it ran, and is given back now if a Skip option skips its status.
			giveBack := skipping && cfg.customLimitReached
			if giveBack && manager.copiesKeys() {
				key = utils.CopyString(key)
			}
			// LimitReached is told the counted wait, as reject tells it in
			// every window, and the header is corrected afterwards to the
			// wait of the state the refusal leaves, but only while it still
			// holds exactly the bytes reject wrote: a Retry-After the
			// handler wrote itself is left alone.
			correctable := giveBack && !cfg.DisableHeaders && skippedRetryAfter != retryAfter
			err = cfg.reject(c, retryAfter)
			// A timed-out request is answered by the timeout response, not by
			// this one, so its header is left alone (see setRateLimitHeaders).
			untouched := correctable && timeoutResponse(c) == nil && retryAfterUntouched(c, retryAfter)
			if giveBack && cfg.skipsRefusal(c, err) {
				// The hit is given back below, so the wait told is the skipped one.
				if untouched {
					// The untouched line may sit under another casing, which
					// SetCanonical would leave beside the corrected value.
					deleteRetryAfter(c)
					setRetryAfter(c, skippedRetryAfter)
				}
				if countErr := countSliding(reqCtx, cfg, manager, mu, key, windowExpiresAt, windowSec, -1); countErr != nil {
					return countErr
				}
			} else if untouched {
				setRetryAfter(c, retryAfter)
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

// countSliding adjusts by delta the hits of the window ending at windowExpiresAt, in the bucket it now sits in.
func countSliding(ctx context.Context, cfg *Config, m *manager, mu *sync.Mutex, key string, windowExpiresAt, windowSec uint64, delta int) error {
	mu.Lock()
	defer mu.Unlock()
	e, err := m.get(ctx, key)
	if err != nil {
		return err
	}
	// Read the time under the lock: another request may have rotated the entry since the refusal.
	ts := cfg.currentSecond()
	resetInSec := e.rotateSliding(ts, windowSec)
	if counter := e.refusalBucket(windowExpiresAt, ts, windowSec); counter != nil && *counter+delta >= 0 {
		*counter += delta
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
	return weigh(e.prevHits, resetInSec, windowSec) + e.currHits
}

// weigh returns what hits of the previous window count for while the open one
// has resetInSec left.
func weigh(hits int, resetInSec, windowSec uint64) int {
	// weight = time until current window reset / total window length, capped at 1
	// since the open window may be longer than this request's
	weight := min(float64(resetInSec)/float64(windowSec), 1)

	return int(math.Ceil(float64(hits) * weight))
}

// retryAfter returns how many seconds after ts the client of a request refused
// at ts is admitted again, the entry being as that request left it. Retry-After
// says how long to wait before a follow-up request (RFC 9110 Section 10.2.3),
// and the time left in the window is not it: when the window ends it becomes the
// previous one and counts in full, the refused requests in it included unless
// a Skip option left them out, so a client that waited that long was
// refused again, and with a limit of one every time. Nor is that time the least
// wait when the previous window is what put the client over the limit, since
// that one fades while the open one runs.
//
// The answer is the first second at which a request with the same limit and
// window passes, if the client sends none before it. A limit below one admits
// no request at all, and the answer for it is the last second considered: the
// end of the window after the open one, when the entry is forgotten.
func (e *item) retryAfter(ts, windowSec uint64, maxRequests int) uint64 {
	untilReset := e.exp - ts
	// While the window is open the follow-up is one more hit in it, beside what
	// the hits of the previous window still weigh.
	if left := longestReset(e.prevHits, maxRequests-e.currHits-1, untilReset-1, windowSec); left > 0 {
		return untilReset - left
	}
	// In the window after it is the first hit, beside what the hits of this one
	// weigh there, and once that window has ended as well, the only one.
	return untilReset + windowSec - longestReset(e.currHits, maxRequests-1, windowSec, windowSec)
}

// longestReset returns the longest a window may have left, limit at most, for
// hits of the window before it to weigh no more than allowed. It is 0 when they
// weigh more however little is left.
func longestReset(hits, allowed int, limit, windowSec uint64) uint64 {
	if allowed < 0 {
		return 0
	}
	if hits <= allowed {
		return limit
	}
	// With allowed/hits of the window left the hits weigh allowed, give or take
	// the rounding of this division and of the one in weigh. The loops settle
	// the second with weigh itself, which the follow-up is judged by, and take
	// a step at most.
	left := min(uint64(float64(allowed)*float64(windowSec)/float64(hits)), limit)
	for left < limit && weigh(hits, left+1, windowSec) <= allowed {
		left++
	}
	for left > 0 && weigh(hits, left, windowSec) > allowed {
		left--
	}
	return left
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

// refusalBucket is hitBucket for a refusal's give-back, which also needs the entry to still hold the
// refusal's window: with ExpirationFunc durations that differ, another window may sit in that bucket,
// and taking its hit would let the key run above Max.
func (e *item) refusalBucket(hitWindowEnd, ts, windowSec uint64) *int {
	if ts < hitWindowEnd {
		if e.exp == hitWindowEnd {
			return &e.currHits
		}
		return nil
	}

	if ts-hitWindowEnd < windowSec && e.exp == hitWindowEnd+windowSec {
		return &e.prevHits
	}

	return nil
}
