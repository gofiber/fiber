package idempotency

import (
	"fmt"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/storage/memory"
)

// ErrInvalidIdempotencyKey is returned, wrapped with the reason, for an idempotency key the middleware
// refuses, such as one the default KeyHeaderValidate finds of the wrong length. It is a *fiber.Error, so
// the error handler answers 400 Bad Request. A KeyHeaderValidate of your own gets that status by wrapping
// it, another by returning a *fiber.Error; a plain error it returns is answered with 500.
var ErrInvalidIdempotencyKey error = fiber.NewError(fiber.StatusBadRequest, "invalid idempotency key")

// ErrReusedIdempotencyKey is returned for a request whose key was stored for another request: one with another
// method, host or path, or one whose Config.Fingerprint digest differs. It answers 422 Unprocessable Content, as
// draft-ietf-httpapi-idempotency-key-header-09 Section 2.7 asks; the stored response is not sent.
var ErrReusedIdempotencyKey = fiber.NewError(fiber.StatusUnprocessableEntity, "idempotency key reused with a different request")

// ErrMissingIdempotencyKey is returned, with Config.RequireKey set, for a request the middleware applies to
// that carries no idempotency key. It answers 400 Bad Request, as
// draft-ietf-httpapi-idempotency-key-header-09 Section 2.7 asks.
var ErrMissingIdempotencyKey = fiber.NewError(fiber.StatusBadRequest, "missing idempotency key")

// Config defines the config for middleware.
type Config struct {
	// Lock locks an idempotency key while its first request runs. The default refuses a duplicate that
	// arrives meanwhile with ErrRequestInProgress (409 Conflict), as the draft asks; NewMemoryLock makes it
	// wait for the first request and get its stored response instead.
	//
	// Optional. Default: NewConflictLock(), an in-memory locker for this process only.
	Lock Locker

	// Storage stores response data by idempotency key.
	//
	// Optional. Default: an in-memory storage for this process only, without a size limit.
	Storage fiber.Storage

	// Next defines a function to skip this middleware when returned true.
	//
	// Optional. Default: a function which skips the middleware on safe HTTP request method.
	Next func(c fiber.Ctx) bool

	// KeyHeaderValidate defines a function to validate the syntax of the idempotency key. It is given
	// the key without the quotes and escapes of a quoted value, and never an empty key: a quoted empty
	// value ("") is refused with ErrInvalidIdempotencyKey before it is called.
	//
	// Optional. Default: a function which ensures the key is 36 characters long (the size of an UUID).
	// It checks the length only, so it accepts a key that is easy to guess; see KeyScope.
	KeyHeaderValidate func(string) error

	// KeyScope returns the scope an idempotency key belongs to, such as the ID of the
	// authenticated user. A response is stored under the scope and the key together, and
	// replayed only to a request that carries the same key in the same scope, so a key that
	// another user sent or guessed returns nothing stored for you. Requests for which it
	// returns the same string share a scope, the empty string included.
	//
	// Optional. Default: nil (the key identifies a request, whoever sends it)
	KeyScope func(c fiber.Ctx) string

	// Fingerprint returns the bytes that identify the payload of a request, such as its body as received,
	// c.Request().Body(); c.Body() decodes a Content-Encoding and answers 415 for one it does not support. The
	// middleware stores a SHA-256 digest of them, together with the method, the path and the query of the
	// request as the handler sees them, with the response, and a later request with the same key whose digest differs is refused
	// with ErrReusedIdempotencyKey (422 Unprocessable Content) instead of getting the stored response.
	// Only the digest is stored. A response stored without a digest is replayed. Without the function, the
	// method, the host and the path are still compared, and a key sent with another of any is refused in the same way.
	//
	// With StreamRequestBody, a body the server streams is read into memory before the function runs, within
	// BodyLimit, since c.Request().Body() reads a stream to its end whatever its size: a body past the limit is
	// refused with 413 and one that fails to read with 400, and the handler does not run. The handler finds the
	// body read, with no stream left.
	//
	// Optional. Default: nil (a key reused on the same method, host and path with another payload gets the stored
	// response)
	Fingerprint func(c fiber.Ctx) []byte

	// KeyHeader is the name of the header that carries the idempotency key. With Idempotency-Key, the
	// default, a request that does not carry it is read from X-Idempotency-Key, the default of earlier
	// versions, and one that carries both with different keys is refused with ErrInvalidIdempotencyKey.
	// A value in double quotes is read as the Structured Field String the draft defines (RFC 9651), with
	// any parameters ignored; any other value is the key as it is. A header repeated on several lines,
	// quoted but malformed, or quoted and empty ("") is refused with ErrInvalidIdempotencyKey; an empty
	// header carries no key, and a key sent in the trailer section is not read, since the router drops a
	// request's trailer section.
	//
	// Optional. Default: Idempotency-Key
	KeyHeader string

	// ReplayHeader is the name of a header set to "true" on a replayed response, such as
	// Idempotent-Replayed, so that a client can tell the stored response from a first answer. It is set
	// over any value the stored response holds for it, and not on the first response.
	//
	// Optional. Default: "" (a replay carries no such header)
	ReplayHeader string

	// KeepResponseHeaders is a list of headers that should be kept from the original response.
	// The headers RFC 9110 requires with the stored body or status are kept with any list:
	// Content-Encoding, Content-Range, WWW-Authenticate, Proxy-Authenticate, Allow, Upgrade
	// and Connection.
	// Unchanged header lines already present before the downstream handler runs are not
	// stored, even when named here: earlier middleware sets them again for each request.
	// A header of which the handler replaced or deleted such a line is replayed as the
	// handler left it, without the line earlier middleware sets again.
	// A response is replayed to every request that carries its key, so Set-Cookie and the
	// obsolete Set-Cookie2 are kept only when named here: a stored cookie would hand the
	// session of the first client to the others. Trailer never is, since the trailer fields
	// are not stored. Every other header is kept by default, so a session or token carried
	// in one, such as the session ID the session middleware writes to the header it reads it
	// from, needs a list that leaves it out, or KeyScope.
	//
	// Optional. Default: nil (to keep all headers but the cookies)
	KeepResponseHeaders []string

	// Lifetime is the maximum lifetime of an idempotency key.
	//
	// Optional. Default: 30 * time.Minute
	Lifetime time.Duration

	// MaxEntries is the most responses the default in-memory storage keeps. Once it holds that many,
	// storing another drops the one stored longest ago, and a retry with the dropped key runs the handler
	// again. It bounds the default storage only: New panics when it is set together with Storage, whose
	// size is the storage's own to bound, or when it is negative.
	//
	// Optional. Default: 0 (no limit)
	MaxEntries int

	// RequireKey refuses a request the middleware applies to that carries no idempotency key with
	// ErrMissingIdempotencyKey (400 Bad Request).
	//
	// Optional. Default: false
	RequireKey bool

	// DisableValueRedaction turns off masking idempotency keys in logs and errors when set to true.
	//
	// Optional. Default: false
	DisableValueRedaction bool
}

// ConfigDefault is the default config
var ConfigDefault = Config{
	Next: func(c fiber.Ctx) bool {
		// Skip middleware if the request was done using a safe HTTP method
		return c.IsSafe()
	},

	Lifetime: 30 * time.Minute,

	KeyHeader: fiber.HeaderIdempotencyKey,
	KeyHeaderValidate: func(k string) error {
		if l, wl := len(k), 36; l != wl { // UUID length is 36 chars
			return fmt.Errorf("%w: invalid length: %d != %d", ErrInvalidIdempotencyKey, l, wl)
		}

		return nil
	},

	KeyScope: nil,

	Fingerprint: nil,

	ReplayHeader: "",

	KeepResponseHeaders: nil,

	Lock: nil, // Set in configDefault so we don't allocate data here.

	Storage:               nil, // Set in configDefault so we don't allocate data here.
	MaxEntries:            0,
	RequireKey:            false,
	DisableValueRedaction: false,
}

// Helper function to set default values
func configDefault(config ...Config) Config {
	// Return default config if nothing provided
	if len(config) < 1 {
		cfg := ConfigDefault
		checkMaxEntries(cfg.MaxEntries)

		cfg.Lock = NewConflictLock()
		cfg.Storage = memory.New(memory.Config{
			GCInterval: cfg.Lifetime / 2, // Half the lifetime interval
			MaxEntries: cfg.MaxEntries,
		})

		return cfg
	}

	// Override default config
	cfg := config[0]

	// Set default values

	if cfg.Next == nil {
		cfg.Next = ConfigDefault.Next
	}

	if cfg.Lifetime.Nanoseconds() == 0 {
		cfg.Lifetime = ConfigDefault.Lifetime
	}

	if cfg.KeyHeader == "" {
		cfg.KeyHeader = ConfigDefault.KeyHeader
	}
	if cfg.KeyHeaderValidate == nil {
		cfg.KeyHeaderValidate = ConfigDefault.KeyHeaderValidate
	}

	if cfg.KeepResponseHeaders != nil && len(cfg.KeepResponseHeaders) == 0 {
		cfg.KeepResponseHeaders = ConfigDefault.KeepResponseHeaders
	}

	if cfg.Lock == nil {
		cfg.Lock = NewConflictLock()
	}

	checkMaxEntries(cfg.MaxEntries)
	if cfg.Storage == nil {
		cfg.Storage = memory.New(memory.Config{
			GCInterval: cfg.Lifetime / 2,
			MaxEntries: cfg.MaxEntries,
		})
	} else if cfg.MaxEntries > 0 {
		panic("idempotency: MaxEntries bounds the default storage only and cannot be set with Storage")
	}

	return cfg
}

// checkMaxEntries panics on a MaxEntries no storage can honor, whether it was passed in a Config or set on
// ConfigDefault.
func checkMaxEntries(n int) {
	if n < 0 {
		panic("idempotency: MaxEntries must not be negative")
	}
}
