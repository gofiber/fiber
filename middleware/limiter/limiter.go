package limiter

import (
	"errors"
	"fmt"
	"hash/maphash"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/freshness"
	"github.com/gofiber/fiber/v3/internal/nilerror"
	"github.com/gofiber/utils/v2"
)

const (
	// X-RateLimit-* headers
	xRateLimitLimit     = "X-RateLimit-Limit"
	xRateLimitRemaining = "X-RateLimit-Remaining"
	xRateLimitReset     = "X-RateLimit-Reset"
)

// lockShards is a power of two so the shard index is a mask.
const lockShards = 64

// keySeed randomizes the shard mapping per process, so a client cannot pick
// keys (by default its IP) that all land on one shard.
var keySeed = maphash.MakeSeed()

func shardIndex(key string) uint64 {
	return maphash.String(keySeed, key) & (lockShards - 1)
}

// lockShard is the lock of the keys that land on it. With the built-in store, which answers at once, they share it.
// With a Storage each key has a lock of its own, as that is held for the round trips: a client whose requests wait for
// each other holds up no other one. The shard guards the list of these then.
type lockShard struct {
	keys  map[string]*keyLock // nil with the built-in store
	spare *keyLock            // of a key that is done with, for the next one
	sync.Mutex
}

// lock locks key, and returns what unlocks it.
func (s *lockShard) lock(key string) sync.Locker {
	s.Lock()
	if s.keys == nil {
		return s
	}
	l, ok := s.keys[key]
	if !ok {
		l, s.spare = s.spare, nil
		if l == nil {
			l = &keyLock{shard: s}
		}
		l.key = key
		s.keys[key] = l
	}
	l.users++
	s.Unlock()
	l.Lock()
	return l
}

// keyLock is the lock of one key. It is listed only while a request holds it or waits for it, so a client cannot fill
// the memory with fresh keys.
type keyLock struct {
	shard *lockShard
	key   string
	users int // that hold it or wait for it, guarded by shard
	sync.Mutex
}

// Unlock hands the lock to a request that waits for it, or gives it up.
func (l *keyLock) Unlock() {
	l.Mutex.Unlock()
	l.shard.Lock()
	defer l.shard.Unlock()
	l.users--
	if l.users == 0 {
		delete(l.shard.keys, l.key)
		l.shard.spare = l
	}
}

// Handler defines a rate-limiting strategy that can produce a middleware
// handler using the provided configuration.
type Handler interface {
	New(config *Config) fiber.Handler
}

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)

	// Return the specified middleware handler.
	return cfg.LimiterMiddleware.New(&cfg)
}

// withDefaults returns a copy of cfg with the defaults New applies; nil gives ConfigDefault as it is.
func withDefaults(cfg *Config) *Config {
	var filled Config
	if cfg == nil {
		filled = configDefault()
	} else {
		filled = configDefault(*cfg)
	}
	return &filled
}

// limit returns the limit for c, or false when Next or a zero MaxFunc skips it.
// Negative limits become -1 so subtracting hits cannot wrap.
func (cfg *Config) limit(c fiber.Ctx) (int, bool) {
	if cfg.Next != nil && cfg.Next(c) {
		return 0, false
	}
	maxRequests := cfg.MaxFunc(c)
	return max(maxRequests, -1), maxRequests != 0
}

// skipsHit reports whether a Skip option gives the hit back. A request sent no response is neither
// a success nor a failure, so it counts under both.
func (cfg *Config) skipsHit(c fiber.Ctx, err error) bool {
	if !cfg.SkipSuccessfulRequests && !cfg.SkipFailedRequests {
		return false
	}
	statusCode := getEffectiveStatusCode(c, err)
	if answer.Of(c.IsAbandoned(), c.RequestCtx()).NoFinal(statusCode) {
		return false
	}
	return (cfg.SkipSuccessfulRequests && statusCode < fiber.StatusBadRequest) ||
		(cfg.SkipFailedRequests && statusCode >= fiber.StatusBadRequest)
}

// skipsRefusal reports whether a refusal is not counted under the Skip options, which callers
// check are set. The limiter's own 429 never counts: it is a failed request, which
// SkipFailedRequests skips, and under SkipSuccessfulRequests it was only refused because hits that
// may still succeed counted until they ended. A custom LimitReached answering another status
// counts by that status, as a handler response does.
func (cfg *Config) skipsRefusal(c fiber.Ctx, err error) bool {
	statusCode := getEffectiveStatusCode(c, err)
	// A plain error replaces the provisional 429 reject set with a 500 for the
	// client, so it is judged as a 500, not as the limiter's own refusal.
	var fiberErr *fiber.Error
	after := answer.Of(c.IsAbandoned(), c.RequestCtx())
	if !nilerror.IsNil(err) && !errors.As(err, &fiberErr) && after.Settled() == nil {
		statusCode = fiber.StatusInternalServerError
	}
	if after.NoFinal(statusCode) {
		return false
	}
	return statusCode == fiber.StatusTooManyRequests ||
		(cfg.SkipSuccessfulRequests && statusCode < fiber.StatusBadRequest) ||
		(cfg.SkipFailedRequests && statusCode >= fiber.StatusBadRequest)
}

// reject sets Retry-After (RFC 9110 section 10.2.3, RFC 6585 section 4) and 429, then calls LimitReached.
// retryAfter is the wait in seconds after which the strategy admits the client again.
func (cfg *Config) reject(c fiber.Ctx, retryAfter uint64) error {
	// A LimitReached that only writes a body, as c.SendFile does, would otherwise answer 200.
	c.Status(fiber.StatusTooManyRequests)
	freshness.Mark(c.RequestCtx())
	if !cfg.DisableHeaders {
		setRetryAfter(c, retryAfter)
	}
	return cfg.LimitReached(c)
}

// setRetryAfter writes the Retry-After header, replacing any value already there.
func setRetryAfter(c fiber.Ctx, retryAfter uint64) {
	if _, ok := c.(*fiber.DefaultCtx); ok {
		// Retry-After is already canonical, so SetCanonical stores the line
		// c.Set would, copying the value out of the stack buffer.
		var buf [20]byte
		c.Response().Header.SetCanonical(utils.UnsafeBytes(fiber.HeaderRetryAfter), utils.AppendUint(buf[:0], retryAfter))
	} else {
		// Custom Set implementations may rewrite, suppress or retain the value.
		c.Set(fiber.HeaderRetryAfter, utils.FormatUint(retryAfter))
	}
}

// setRateLimitHeaders clamps remaining: blocked requests keep their hit, so it can go negative.
func (cfg *Config) setRateLimitHeaders(c fiber.Ctx, maxRequests, remaining int, resetInSec uint64) {
	if cfg.DisableHeaders || answer.Of(c.IsAbandoned(), c.RequestCtx()).TimedOut() {
		return
	}
	if _, ok := c.(*fiber.DefaultCtx); !ok {
		// Custom Set implementations may rewrite, suppress or retain these values.
		c.Set(xRateLimitLimit, utils.FormatInt(int64(maxRequests)))
		c.Set(xRateLimitRemaining, utils.FormatInt(int64(max(remaining, 0))))
		c.Set(xRateLimitReset, utils.FormatUint(resetInSec))
		return
	}
	// SetBytesV normalizes the key exactly as c.Set does for these
	// non-canonical names and copies the value, so one stack buffer serves all three
	// headers without allocating a string per number.
	var buf [20]byte
	h := &c.Response().Header
	h.SetBytesV(xRateLimitLimit, utils.AppendInt(buf[:0], int64(maxRequests)))
	h.SetBytesV(xRateLimitRemaining, utils.AppendInt(buf[:0], int64(max(remaining, 0))))
	h.SetBytesV(xRateLimitReset, utils.AppendUint(buf[:0], resetInSec))
}

func errPersist(err error) error {
	return fmt.Errorf("limiter: failed to persist state: %w", err)
}

// getEffectiveStatusCode returns the status the Skip* options judge: that of the timeout
// response if there is one, as the handler may still write c, or of the one c.End has sent. A plain
// error counts as a 500 unless an error status is already set.
func getEffectiveStatusCode(c fiber.Ctx, err error) int {
	if settled := answer.Of(c.IsAbandoned(), c.RequestCtx()).Settled(); settled != nil {
		return settled.StatusCode()
	}
	if nilerror.IsNil(err) {
		return c.Res().StatusCode()
	}

	// If there's an error and it's a *fiber.Error, use its status code
	var fiberErr *fiber.Error
	if errors.As(err, &fiberErr) && fiberErr != nil {
		return fiberErr.Code
	}

	if status := c.Res().StatusCode(); status >= fiber.StatusBadRequest {
		return status
	}
	return fiber.StatusInternalServerError
}
