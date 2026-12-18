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

	ctr := &atomicCounter{cfg: cfg, counters: counters, shouldRedact: !cfg.DisableValueRedaction}

	return lifecycle[atomicHit]{cfg: cfg, ctr: ctr}.New()
}

// atomicCounter counts AtomicFixedWindow's hits with increments of a counter per client that the Storage keeps.
type atomicCounter struct {
	cfg          *Config
	counters     fiber.IncrementStorage
	shouldRedact bool
}

// atomicHit is a hit AtomicFixedWindow counted, which a Skip option may give back: its counter has at most ttl left
// at counted, and reach is the window less how long the increment took. ctx is the request's context, which the
// credit takes too. A hit that no Skip option can give back carries none of it.
type atomicHit struct {
	counted time.Time
	ctx     context.Context //nolint:containedctx // a hit lives as long as its request, and gives itself back with the request's context
	key     string
	ttl     time.Duration
	reach   time.Duration
}

func (a *atomicCounter) count(
	c fiber.Ctx, client string, limit int, windowSec uint64, refusal refusalRule,
) (atomicHit, tally, error) {
	window, _ := secondsToDuration(windowSec) // saturates at the longest Duration

	// The concatenation copies the key, which may point into request memory, for a Storage that keeps it.
	key := counterPrefix + boundKey(client)
	ctx := c.Context()

	skips := refusal != countRefusal
	var sent time.Time
	if skips {
		sent = a.cfg.now()
	}
	count, ttl, err := a.counters.IncrementWithContext(ctx, key, 1, window)
	if err != nil {
		err = fmt.Errorf("limiter: failed to count key %q in storage: %w", redact.Value(key, a.shouldRedact), err)
		return atomicHit{}, tally{}, err
	}
	var hit atomicHit
	if skips {
		// Read after the increment, so counted+ttl is never earlier than the counter's expiry.
		countedAt := a.cfg.now()
		hit = atomicHit{ctx: ctx, key: key, counted: countedAt, ttl: ttl, reach: window - countedAt.Sub(sent)}
	}

	resetInSec := max(ceilSeconds(ttl), 1)

	// A negative limit refuses every request, whatever a Storage did to the count.
	counted := tally{remaining: -1, resetInSec: resetInSec, retryAfter: resetInSec}
	if limit > 0 && count <= int64(limit) {
		// A count below 0 holds no hits. Taken from the limit in 64 bits, what is left lies between 0 and the
		// limit, so it fits an int on every architecture.
		counted.remaining = int(int64(limit) - max(count, 0))
	}

	// As in FixedWindow, a refusal that either Skip option drops is taken back before the built-in
	// LimitReached runs, here with a second increment.
	if counted.remaining < 0 && refusal == dropRefusal {
		if _, err := a.takeBack(hit); err != nil && !errors.Is(err, errCreditLate) {
			return atomicHit{}, tally{}, err
		}
	}
	return hit, counted, nil
}

func (a *atomicCounter) giveBackRefusal(hit atomicHit) error {
	if _, err := a.takeBack(hit); err != nil && !errors.Is(err, errCreditLate) {
		return err
	}
	return nil
}

func (a *atomicCounter) giveBack(hit atomicHit, counted tally, limit int) (tally, error) {
	left, err := a.takeBack(hit)
	switch {
	case err == nil:
		counted.remaining = limit - left
	case !errors.Is(err, errCreditLate):
		return tally{}, err
	}
	return counted, nil
}

// errCreditLate is a credit that its counter cannot outlive: it is not given back.
var errCreditLate = errors.New("limiter: the window ended before its hit was given back")

// takeBack takes hit off its counter and returns how many hits the counter then holds, saturated to an int. The
// credit's bound is the time the counter can have left, so a later window's counter has more.
func (a *atomicCounter) takeBack(hit atomicHit) (int, error) {
	now := a.cfg.now()
	// 10ms and one per mille of the hit's age, up to 250ms, absorb clock drift between instance and Storage.
	slack := 10*time.Millisecond + min(now.Sub(hit.counted)/1000, 250*time.Millisecond)
	bound := hit.counted.Add(hit.ttl).Sub(now) + slack
	// A credit arriving about window-slack-rtt from now could meet the next window's counter with at most bound left.
	// (Integer arithmetic wraps, so reach-2*slack is window-2*slack-rtt to the bit.)
	wait := min(bound, hit.reach-2*slack)
	if wait <= 0 {
		return 0, errCreditLate
	}
	// Detached from the request's cancellation, which no goroutine then has to watch; it stops only a credit not yet sent.
	creditCtx, cancel := context.WithTimeout(context.WithoutCancel(hit.ctx), wait)
	defer cancel()
	count, _, err := a.counters.IncrementWithContext(creditCtx, hit.key, -1, bound)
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
