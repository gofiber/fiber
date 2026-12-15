package limiter

import (
	"errors"
	"fmt"
	"hash/maphash"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/nilerror"
	"github.com/gofiber/fiber/v3/internal/unsent"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

const (
	// X-RateLimit-* headers
	xRateLimitLimit     = "X-RateLimit-Limit"
	xRateLimitRemaining = "X-RateLimit-Remaining"
	xRateLimitReset     = "X-RateLimit-Reset"
)

// lockShards is a power of two so the shard index is a mask. A fixed array stays
// allocation-free and, unlike a per-key map, cannot be grown with fresh keys.
const lockShards = 64

// keySeed randomizes the shard mapping per process, so a client cannot pick
// keys (by default its IP) that all land on one shard.
var keySeed = maphash.MakeSeed()

func shardIndex(key string) uint64 {
	return maphash.String(keySeed, key) & (lockShards - 1)
}

// keyedMutex serializes the read-modify-write per key, so one client's storage
// round-trip no longer blocks every other client. A shard stays locked across
// storage calls because fiber.Storage has no atomic increment.
type keyedMutex [lockShards]sync.Mutex

// lock acquires the shard owning key and returns it for unlocking.
func (k *keyedMutex) lock(key string) *sync.Mutex {
	mu := &k[shardIndex(key)]
	mu.Lock()
	return mu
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
	// A timed-out request is judged by the timeout response alone: its abandoned handler may still write c.
	if timeoutResponse(c) == nil && unsent.NoFinal(c.RequestCtx(), statusCode) {
		return false
	}
	return (cfg.SkipSuccessfulRequests && statusCode < fiber.StatusBadRequest) ||
		(cfg.SkipFailedRequests && statusCode >= fiber.StatusBadRequest)
}

// skipsRefusal reports whether a refusal is not counted under the Skip options. The limiter's own
// 429 never counts when either option is set: it is a failed request, which SkipFailedRequests
// skips, and under SkipSuccessfulRequests it was only refused because hits that may still succeed
// counted until they ended. A custom LimitReached answering another status counts by that status,
// as a handler response does.
func (cfg *Config) skipsRefusal(c fiber.Ctx, err error) bool {
	if !cfg.SkipSuccessfulRequests && !cfg.SkipFailedRequests {
		return false
	}
	statusCode := getEffectiveStatusCode(c, err)
	// A timed-out request is judged by the timeout response alone: its abandoned handler may still write c.
	if timeoutResponse(c) == nil && unsent.NoFinal(c.RequestCtx(), statusCode) {
		return false
	}
	// The 429 left by a plain error is reject's, and the app answers that error with a 500.
	var fiberErr *fiber.Error
	if statusCode == fiber.StatusTooManyRequests && timeoutResponse(c) == nil && !nilerror.IsNil(err) &&
		(!errors.As(err, &fiberErr) || fiberErr == nil) {
		statusCode = fiber.StatusInternalServerError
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
	if !cfg.DisableHeaders {
		setRetryAfter(c, retryAfter)
	}
	return cfg.LimitReached(c)
}

// deleteRetryAfter removes every Retry-After line, under any casing: with header
// normalization disabled a line set as retry-after is a different key to fasthttp,
// and it would survive beside the value written later.
func deleteRetryAfter(c fiber.Ctx) {
	h := &c.Response().Header
	for _, key := range h.PeekKeys() {
		if utils.EqualFold(utils.UnsafeString(key), fiber.HeaderRetryAfter) {
			h.Del(utils.UnsafeString(key))
		}
	}
}

// retryAfterUntouched reports whether the only Retry-After line, under any casing, still
// holds exactly the bytes setRetryAfter wrote for retryAfter. A handler that wrote anything
// else, or another line beside it, owns the header; one that set the same value again gets
// the correction, as the bytes cannot tell its write from the limiter's.
func retryAfterUntouched(c fiber.Ctx, retryAfter uint64) bool {
	h := &c.Response().Header
	want := utils.FormatUint(retryAfter)
	found := false
	for _, key := range h.PeekKeys() {
		if utils.EqualFold(utils.UnsafeString(key), fiber.HeaderRetryAfter) {
			if found || utils.UnsafeString(h.Peek(utils.UnsafeString(key))) != want {
				return false
			}
			found = true
		}
	}
	return found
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
	if cfg.DisableHeaders || timeoutResponse(c) != nil {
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

// timeoutResponse returns what fasthttp sends for a request timeout.New gave up on, or nil.
// IsAbandoned goes first: its atomic load orders the read after the timeout middleware's write.
func timeoutResponse(c fiber.Ctx) *fasthttp.Response {
	if !c.IsAbandoned() {
		return nil
	}
	return c.RequestCtx().LastTimeoutErrorResponse()
}

func errPersist(err error) error {
	return fmt.Errorf("limiter: failed to persist state: %w", err)
}

// getEffectiveStatusCode returns the status the Skip* options judge: a plain error
// counts as a 500 unless an error status is already set.
func getEffectiveStatusCode(c fiber.Ctx, err error) int {
	if resp := timeoutResponse(c); resp != nil {
		return resp.StatusCode()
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
