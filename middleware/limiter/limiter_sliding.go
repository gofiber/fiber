package limiter

import (
	"context"
	"math/bits"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// SlidingWindow implements the sliding-window rate limiting strategy.
type SlidingWindow struct{}

// New creates a new sliding window middleware handler. Unset fields of cfg take their defaults.
func (SlidingWindow) New(cfg *Config) fiber.Handler {
	cfg = withDefaults(cfg)

	// Create manager to simplify storage operations ( see manager.go )
	ctr := &slidingCounter{cfg: cfg, manager: newManager(cfg.Storage, !cfg.DisableValueRedaction)}

	// Update timestamp every second
	utils.StartTimeStampUpdater()

	return lifecycle[slidingHit]{cfg: cfg, ctr: ctr}.New()
}

// slidingCounter counts SlidingWindow's hits in an entry per client that holds the hits of its open window and of
// the window before it. It reads and writes the entry under the lock of the key.
type slidingCounter struct {
	cfg     *Config
	manager *manager
}

// slidingHit is a hit SlidingWindow counted.
type slidingHit struct {
	// ctx is the request's context, which the storage calls that refresh the hit's tally take too. Those that give it back
	// see the values of ctx.
	ctx context.Context //nolint:containedctx // a hit lives as long as its request, and gives itself back with the request's context
	// shard has the lock of the entry's key.
	shard *lockShard
	// key is the entry's key. The client's key may point into request memory the handler can rewrite, so key is a
	// copy when the entry is read again.
	key string
	// windowEnd is when the hit's window ends, which tells it from the windows after it.
	windowEnd uint64
	// windowSec is the length of the window the request asked for.
	windowSec uint64
}

func (s *slidingCounter) count(
	c fiber.Ctx, client string, limit int, windowSec uint64, refusal refusalRule,
) (slidingHit, tally, error) {
	// The key may point into request memory the handler can rewrite: entryKey copies it for a Storage
	// that may keep it. The built-in store copies the keys it keeps, so only the re-read needs one.
	key := s.manager.entryKey(client)

	// Lock entry
	shard := s.manager.shard(key)
	defer shard.lock(key).Unlock()

	ctx := c.Context()

	// Get entry from pool and release when finished
	e, err := s.manager.get(ctx, key)
	if err != nil {
		return slidingHit{}, tally{}, err
	}

	// Get timestamp
	ts := s.cfg.currentSecond()

	// Rotate window
	resetInSec := e.rotateSliding(ts, windowSec)
	hit := slidingHit{ctx: ctx, key: key, shard: shard, windowEnd: e.exp, windowSec: windowSec}

	// Increment hits
	e.currHits++

	// Calculate how many hits can be made based on the current rate
	counted := tally{remaining: limit - e.rate(resetInSec, windowSec), resetInSec: resetInSec, retryAfter: resetInSec}

	if counted.remaining < 0 && refusal == dropRefusal {
		e.currHits--
	}

	// What a refused client is told to wait is read off the entry as this
	// request leaves it, and here: set hands the entry on to the storage.
	if counted.remaining < 0 && !s.cfg.DisableHeaders {
		counted.retryAfter = e.retryAfter(ts, windowSec, limit)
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
	if setErr := s.manager.set(ctx, key, e, ttlDuration(resetInSec, windowSec)); setErr != nil {
		return slidingHit{}, tally{}, errPersist(setErr)
	}

	// With the headers on, the lifecycle refreshes the tally of an admitted hit, which reads the entry again too.
	rereads := refusal.rereads(counted) || counted.remaining >= 0 && !s.cfg.DisableHeaders
	if rereads && s.manager.copiesKeys() {
		hit.key = utils.CopyString(key)
	}
	return hit, counted, nil
}

// giveBackRefusal takes the refusal back only while its window is open. Without a window start in the stored item,
// the window that a rotated count holds is unknown: two rotations by a shorter ExpirationFunc end where one would.
func (s *slidingCounter) giveBackRefusal(hit slidingHit) error {
	defer hit.shard.lock(hit.key).Unlock()
	ctx, cancel := s.manager.giveBackContext(hit.ctx)
	defer cancel()
	e, err := s.manager.get(ctx, hit.key)
	if err != nil {
		return err
	}
	// Read the time under the lock: another request may have rotated the entry since the refusal.
	ts := s.cfg.currentSecond()
	resetInSec := e.rotateSliding(ts, hit.windowSec)
	if e.exp == hit.windowEnd && e.currHits > 0 {
		e.currHits--
	}
	if err := s.manager.set(ctx, hit.key, e, ttlDuration(resetInSec, hit.windowSec)); err != nil {
		return errPersist(err)
	}
	return nil
}

func (s *slidingCounter) giveBack(hit slidingHit, _ tally, limit int) (tally, error) {
	return s.recount(hit, limit, true)
}

// refresh reads the entry again: the hits of the previous window weigh less while the open one runs.
func (s *slidingCounter) refresh(hit slidingHit, limit int) (tally, error) {
	return s.recount(hit, limit, false)
}

// recount tallies the entry of hit as it is now, once it has taken hit off if giveBack is set. A hit is taken off
// the count holding its window: the open one, or after a rotation the previous one.
func (s *slidingCounter) recount(hit slidingHit, limit int, giveBack bool) (tally, error) { //nolint:revive // flag-parameter: giving a hit back and refreshing the headers share one read and write of the entry
	defer hit.shard.lock(hit.key).Unlock()
	if giveBack {
		var cancel context.CancelFunc
		hit.ctx, cancel = s.manager.giveBackContext(hit.ctx)
		defer cancel()
	}
	e, err := s.manager.get(hit.ctx, hit.key)
	if err != nil {
		return tally{}, err
	}

	ts := s.cfg.currentSecond()
	resetInSec := e.rotateSliding(ts, hit.windowSec)

	if giveBack {
		if counter := e.hitBucket(hit.windowEnd, ts, hit.windowSec); counter != nil && *counter > 0 {
			*counter--
		}
	}

	now := tally{remaining: limit - e.rate(resetInSec, hit.windowSec), resetInSec: resetInSec}
	if err := s.manager.set(hit.ctx, hit.key, e, ttlDuration(resetInSec, hit.windowSec)); err != nil {
		return tally{}, errPersist(err)
	}
	return now, nil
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
	left := min(resetInSec, windowSec)
	if hits <= 0 || left == 0 {
		return 0
	}
	// ceil(hits * left / windowSec) in whole numbers, since a float64 weight
	// such as 31.0/60 is not exact and can round a whole result up by one.
	// The 128-bit product cannot overflow, and the quotient is hits at most.
	hi, lo := bits.Mul64(uint64(hits), left)
	weighed, rest := bits.Div64(hi, lo, windowSec)
	if rest > 0 {
		weighed++
	}
	return int(weighed) //nolint:gosec // G115: at most hits, which is an int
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
