package limiter

import (
	"context"
	"errors"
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

		skips := cfg.SkipFailedRequests || cfg.SkipSuccessfulRequests
		var sent time.Time
		if skips {
			sent = cfg.now()
		}
		count, ttl, err := counters.IncrementWithContext(ctx, key, 1, window)
		if err != nil {
			return fmt.Errorf("limiter: failed to count key %q in storage: %w", redact.Value(key, shouldRedact), err)
		}
		var h hit
		if skips {
			// Read after the increment, so counted+ttl is never earlier than the counter's expiry.
			counted := cfg.now()
			h = hit{counters: counters, key: key, counted: counted, ttl: ttl, window: window, rtt: counted.Sub(sent)}
		}

		resetInSec := max(ceilSeconds(ttl), 1)

		// A negative limit refuses every request, whatever a Storage did to the count.
		remaining := -1
		if maxRequests > 0 && count <= int64(maxRequests) {
			remaining = maxRequests - int(count)
		}

		if remaining < 0 {
			// As in FixedWindow, either Skip option takes a refusal back before LimitReached runs,
			// and counts it again if a custom LimitReached answers it with a status no option skips.
			var uncounted bool
			if cfg.SkipFailedRequests || cfg.SkipSuccessfulRequests {
				_, err = h.giveBack(ctx, cfg.now())
				if err != nil && !errors.Is(err, errCreditLate) {
					return err
				}
				uncounted = err == nil
			}
			err = cfg.reject(c, resetInSec)
			// A recount that lands after the window ended counts on the next one, which refuses rather than admits.
			if uncounted && cfg.customLimitReached && !cfg.skipsRefusal(c, err) {
				if _, _, countErr := counters.IncrementWithContext(ctx, key, 1, window); countErr != nil {
					return errPersist(countErr)
				}
			}
			return err
		}

		err = c.Next()

		if cfg.skipsHit(c, err) {
			left, creditErr := h.giveBack(ctx, cfg.now())
			switch {
			case creditErr == nil:
				remaining = maxRequests - left
			case !errors.Is(creditErr, errCreditLate):
				return creditErr
			}
		}

		cfg.setRateLimitHeaders(c, maxRequests, remaining, resetInSec)

		return err
	}
}

// errCreditLate is a credit that its counter cannot outlive: it is not given back.
var errCreditLate = errors.New("limiter: the window ended before its hit was given back")

// hit is a counted hit that a Skip option may give back: its counter has at most ttl left at
// counted, and rtt is how long the increment took.
type hit struct {
	counted  time.Time
	counters fiber.IncrementStorage
	key      string
	ttl      time.Duration
	window   time.Duration
	rtt      time.Duration
}

// giveBack takes the hit off its counter and returns how many hits the counter then holds, saturated
// to an int. The credit's bound is the time the counter can have left, so a later window's counter has more.
func (h *hit) giveBack(ctx context.Context, now time.Time) (int, error) {
	// 10ms and one per mille of the hit's age, up to 250ms, absorb clock drift between instance and Storage.
	slack := 10*time.Millisecond + min(now.Sub(h.counted)/1000, 250*time.Millisecond)
	bound := h.counted.Add(h.ttl).Sub(now) + slack
	// A credit arriving about window-slack-rtt from now could meet the next window's counter with at most bound left.
	wait := min(bound, h.window-2*slack-h.rtt)
	if wait <= 0 {
		return 0, errCreditLate
	}
	// Detached from the request's cancellation, which no goroutine then has to watch; it stops only a credit not yet sent.
	creditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait)
	defer cancel()
	count, _, err := h.counters.IncrementWithContext(creditCtx, h.key, -1, bound)
	if err != nil {
		if creditCtx.Err() != nil {
			return 0, errCreditLate
		}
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
