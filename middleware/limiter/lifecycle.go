package limiter

import (
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/clientip"
	"github.com/gofiber/fiber/v3/internal/freshness"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
	"github.com/gofiber/fiber/v3/internal/requesthold"
)

// refusalRule says what becomes of the hit of a refused request. The Skip options and LimitReached settle it once
// for a limiter, and the counter carries it out while it counts the hit.
type refusalRule uint8

const (
	// countRefusal counts a refusal as any hit: no Skip option is set.
	countRefusal refusalRule = iota
	// dropRefusal takes a refusal off before another request sees it. The built-in LimitReached answers 429, which
	// neither Skip option counts (see skipsRefusal), so a client that retries is not refused for longer than one
	// that waits.
	dropRefusal
	// holdRefusal keeps a refusal counted while a custom LimitReached runs, and gives it back afterwards if a Skip
	// option skips the status it answered. Such a LimitReached may answer a counted status, and giving the slot up
	// while it runs would admit a concurrent request and end the window above Max when the hit is counted again.
	holdRefusal
)

// rereads reports whether the lifecycle may come back to a hit counted as t, to give it back: a held refusal once
// LimitReached has run, and while a Skip option is set an admitted hit once the handler has.
func (r refusalRule) rereads(t tally) bool {
	if t.remaining < 0 {
		return r == holdRefusal
	}
	return r != countRefusal
}

// tally is what a counter reports of a client's window.
type tally struct {
	// remaining is how many more hits the window admits. It is negative when the hit it was counted for is refused.
	remaining int
	// resetInSec is the seconds until the window ends.
	resetInSec uint64
	// retryAfter is, for a refused hit, the seconds after which the client is admitted again.
	retryAfter uint64
}

// counter is how a strategy keeps count of hits, and H is what it needs to find a hit it counted. The lifecycle
// decides when a hit counts, is refused or is given back, and what the client is told; a counter adds a hit to the
// client's window and takes it off again.
type counter[H any] interface {
	// count adds a hit to the client's window, opening one of windowSec seconds if none is open, and tallies the
	// window against limit. A refused hit then counts, is dropped or is held, as refusal says. count asks c for the
	// request's context once it holds its own copy of the key, and the lock of the key where it takes one, so a
	// Context with side effects can neither rewrite the key nor spend a deadline waiting for the lock. The hit keeps
	// that context for giving the hit back.
	count(c fiber.Ctx, client string, limit int, windowSec uint64, refusal refusalRule) (H, tally, error)
	// giveBackRefusal takes back a held refusal whose status a Skip option skips.
	giveBackRefusal(hit H) error
	// giveBack takes back an admitted hit whose response a Skip option skips, and tallies the window then. counted
	// is the tally count returned for the hit.
	giveBack(hit H, counted tally, limit int) (tally, error)
}

// refresher is a counter whose tally changes as time passes, as SlidingWindow's does while the hits of the previous
// window weigh less and less. Once the handler has run, the headers tell a refresher's tally as it is then; they
// tell any other counter's as count returned it.
type refresher[H any] interface {
	// refresh tallies the window of a hit that stays counted once the handler has run.
	refresh(hit H, limit int) (tally, error)
}

// lifecycle is the life of the hits of a limiter whose hits ctr counts. It leaves alone the requests that Next or a
// zero MaxFunc skip, counts every other request's hit, refuses the request past the limit or runs the handler,
// gives the hit back when a Skip option skips the response, and tells the client what is left. FixedWindow,
// SlidingWindow and AtomicFixedWindow differ only in their counter.
type lifecycle[H any] struct {
	cfg *Config
	ctr counter[H]
}

// New returns the limiter's handler. Like the handler of every Fiber middleware it is a closure of a function named
// New, whether or not the compiler inlines this one, which the openapi middleware relies on to recognize it.
func (l lifecycle[H]) New() fiber.Handler {
	cfg, ctr := l.cfg, l.ctr
	refusal := countRefusal
	if cfg.SkipFailedRequests || cfg.SkipSuccessfulRequests {
		refusal = dropRefusal
		if cfg.customLimitReached {
			refusal = holdRefusal
		}
	}
	// Without the headers nothing tells the client a refreshed tally.
	fresh, refreshes := ctr.(refresher[H])
	refreshes = refreshes && !cfg.DisableHeaders
	// Only the built-in key is made from c.IP(), which is expected to be one IP address.
	var check *keyCheck
	if cfg.defaultKey {
		check = &keyCheck{}
	}

	inside := new(visits)

	mediaType := fiber.MIMETextPlainCharsetUTF8
	if cfg.customLimitReached {
		mediaType = ""
	}

	return handlerinfo.Describe(func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true or if the max is 0
		maxRequests, ok := cfg.limit(c)
		if !ok {
			return c.Next()
		}

		// Generate expiration from generator
		windowSec := windowSeconds(cfg.ExpirationFunc(c), cfg.Expiration)

		var key string
		if check != nil {
			// The built-in key, made from c.IP(), with where the walk found it, which costs no second walk.
			client := clientip.Of(c)
			if !check.oneIP(c, client.IP, client.Source) {
				check.warn(c, client.IP, client.Source)
				if cfg.RequireClientIP {
					freshness.Mark(c.RequestCtx())
					return ErrNoClientIP
				}
			}
			key = networkKey(client.IP)
		} else {
			key = cfg.KeyGenerator(c)
		}

		visit := newVisit(c.RequestCtx(), key, maxRequests)
		if !inside.enter(visit) {
			return c.Next() // c.RestartRouting has led here once more
		}
		var hit H
		var counted tally
		running := false // whether the handlers behind the limiter run
		// One function for both: with a second defer, the many returns here would keep the compiler from inlining them.
		defer func() {
			inside.leave(visit)
			// A panic of the handlers goes on, to the recover middleware in front, which answers it with a 500.
			if running && cfg.skipsHit(c, fiber.ErrInternalServerError) {
				_, _ = ctr.giveBack(hit, counted, maxRequests) //nolint:errcheck // the panic is what the client is told of
			}
		}()

		hit, counted, err := ctr.count(c, key, maxRequests, windowSec, refusal)
		if err != nil {
			return err
		}

		// Check if hits exceed the max
		if counted.remaining < 0 {
			err = cfg.reject(c, counted.retryAfter)
			// A custom LimitReached can replace the 429: its hit stayed counted
			// while it ran, and is given back now if a Skip option skips its status.
			if refusal == holdRefusal && cfg.skipsRefusal(c, err) {
				if giveErr := ctr.giveBackRefusal(hit); giveErr != nil {
					return giveErr
				}
			}
			return err
		}

		running = true

		// Continue stack for reaching c.Res().StatusCode()
		// Store err for returning
		if cfg.SkipSuccessfulRequests || cfg.SkipFailedRequests {
			requesthold.GoOn(c.RequestCtx())
		}
		err = c.Next()

		running = false
		after := counted
		var countErr error
		if cfg.skipsHit(c, err) {
			after, countErr = ctr.giveBack(hit, counted, maxRequests)
		} else if refreshes {
			after, countErr = fresh.refresh(hit, maxRequests)
		}
		if countErr != nil {
			return countErr
		}

		// We can continue, update RateLimit headers
		if !cfg.DisableHeaders {
			cfg.setRateLimitHeaders(c, maxRequests, after.remaining, after.resetInSec)
		}

		return err
	}, &handlerinfo.Info{NoHeaders: cfg.DisableHeaders, MediaType: mediaType})
}
