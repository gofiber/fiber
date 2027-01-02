package idempotency

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"

	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/redact"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/cookielayer"
	"github.com/gofiber/fiber/v3/internal/ctxlocal"
	"github.com/gofiber/fiber/v3/internal/errorreplay"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/sizedstream"
	"github.com/gofiber/fiber/v3/internal/storagectx"
	"github.com/gofiber/fiber/v3/log"
)

// Follows https://datatracker.ietf.org/doc/html/draft-ietf-httpapi-idempotency-key-header-09, where the
// docs list the differences. Inspired by
// https://github.com/penguin-statistics/backend-next/blob/f2f7d5ba54fc8a58f168d153baa17b2ad4a14e45/internal/pkg/middlewares/idempotency.go

// The contextKey type is unexported to prevent collisions with context keys defined in
// other packages.
type contextKey int

const (
	localsKeyIsFromCache contextKey = iota //
	localsKeyWasPutToCache
	localsKeyHeld
)

// heldKeys is the keys a request holds the lock of, in any instance: one that reaches the middleware again with
// such a key, by RestartRouting or a second registration, would otherwise wait on its own lock.
type heldKeys struct {
	keys []string
	mu   sync.Mutex // a handler timeout.New gave up on goes on while the request gives its locks back
}

func (h *heldKeys) has(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Contains(h.keys, key)
}

func (h *heldKeys) add(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.keys = append(h.keys, key)
}

func (h *heldKeys) remove(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if i := slices.Index(h.keys, key); i >= 0 {
		h.keys = slices.Delete(h.keys, i, i+1)
	}
}

// CtxCopyOmits leaves the keys out of a copy of the request (see fiber.CopyCtx): the locks are the request's, and the
// list goes back to the pool as it ends.
func (*heldKeys) CtxCopyOmits() bool { return true }

var heldKeysPool = sync.Pool{New: func() any { return new(heldKeys) }}

// maxStoredStream is the longest stream of known length read into memory to store it.
const maxStoredStream = 1 << 20

// storagePrefix keeps responses apart from other middleware sharing the Storage,
// as the client chooses the key.
const storagePrefix = "idempotency:"

// isCookieHeader reports whether name is a header that sets a cookie: Set-Cookie
// or its obsolete RFC 2965 spelling.
func isCookieHeader(name string) bool {
	return utils.EqualFold(name, fiber.HeaderSetCookie) || utils.EqualFold(name, fiber.HeaderSetCookie2)
}

// requiredHeaders are the headers RFC 9110 requires a server to send with the body or the status they describe, so they
// are kept whatever Config.KeepResponseHeaders names: Content-Encoding with an encoded body (Section 8.4), Content-Range
// with 206 (Section 15.3.7.1), WWW-Authenticate with 401 (Section 15.5.2), Allow with 405 (Section 15.5.6),
// Proxy-Authenticate with 407 (Section 15.5.8), and Upgrade with 426 (Section 15.5.22), which Connection has to name
// (Section 7.8).
var requiredHeaders = []string{
	fiber.HeaderContentEncoding, fiber.HeaderContentRange, fiber.HeaderWWWAuthenticate, fiber.HeaderAllow,
	fiber.HeaderProxyAuthenticate, fiber.HeaderUpgrade, fiber.HeaderConnection,
}

// headerLine is a header line earlier middleware wrote.
type headerLine struct{ name, value []byte }

// takeLine removes the line from lines and reports whether it was one of them.
func takeLine(lines []headerLine, name, value []byte) ([]headerLine, bool) {
	for i, line := range lines {
		if bytes.Equal(line.value, value) && bytes.Equal(line.name, name) {
			copy(lines[1:i+1], lines[:i]) // those in front of it may still be found
			return lines[1:], true
		}
	}
	return lines, false
}

// replacedHeaders returns the names of the headers of which the handler replaced or deleted a line that earlier
// middleware had set: the lines left in upstream. It leaves out those whose stored lines a replay adds to the ones
// it finds: Vary, as a cache needs the fields of both, and the cookies, each of them a header of its own. Content-Type
// is left out too, as setting the stored one replaces the other.
func replacedHeaders(upstream []headerLine) []string {
	var names []string
	for _, line := range upstream {
		name := utils.UnsafeString(line.name)
		if isCookieHeader(name) || utils.EqualFold(name, fiber.HeaderVary) ||
			utils.EqualFold(name, fiber.HeaderContentType) || slices.Contains(names, name) {
			continue
		}
		names = append(names, utils.CopyString(name))
	}
	return names
}

// scopedKey returns the key a response is stored under when Config.KeyScope is
// set: storagePrefix and a digest of the scope and the key together, the digest
// alone being the key it is locked under. The length of the scope goes in front
// of it, so no two pairs share the bytes that are hashed and a key cannot spell
// out another scope, and the digest has the same length whatever either is,
// which a storage that limits the length of its keys needs.
func scopedKey(scope, key string) string {
	// A user ID and a UUID fit the array; a longer pair grows onto the heap.
	var buf [128]byte
	b := utils.AppendUint(buf[:0], uint64(len(scope)))
	b = append(b, ':')
	b = append(b, scope...)
	b = append(b, key...)
	sum := sha256.Sum256(b)
	var out [len(storagePrefix) + sha256.Size*2]byte
	copy(out[:], storagePrefix)
	hex.Encode(out[len(storagePrefix):], sum[:])
	return string(out[:])
}

// bufferBodyStream reads a streamed request body into memory within BodyLimit. With StreamRequestBody the server
// passes on a body of any size, and c.Request().Body(), which a Fingerprint is given to read it with, takes all of
// a stream and keeps a read error as the body. A body past the limit is refused with 413, one that stalls with 408
// and one that fails to read with 400, before the handler runs.
func bufferBodyStream(c fiber.Ctx) error {
	req := c.Request()
	if !req.IsBodyStream() {
		return nil
	}
	// The server's limit is BodyLimit; Config() would copy the whole struct per request.
	if err := bodystream.Buffer(req, c.App().Server().MaxRequestBodySize); err != nil {
		if errors.Is(err, fasthttp.ErrBodyTooLarge) {
			return fiber.ErrRequestEntityTooLarge
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return fiber.ErrRequestTimeout
		}
		// A stream that fails with a status keeps it.
		if fe, ok := errors.AsType[*fiber.Error](err); ok {
			return fe
		}
		return fiber.ErrBadRequest
	}
	return nil
}

// readStored returns what storage has under key. The read ends with the request.
func readStored(c fiber.Ctx, storage fiber.Storage, key string) ([]byte, error) {
	ctx, release := storagectx.New(c)
	defer release()
	val, err := storage.GetWithContext(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}
	return val, nil
}

// IsFromCache reports whether the middleware served the response from the
// cache for the current request.
func IsFromCache(c fiber.Ctx) bool {
	return c.Locals(localsKeyIsFromCache) != nil
}

// WasPutToCache reports whether the middleware stored the response produced by
// the current request in the cache.
func WasPutToCache(c fiber.Ctx) bool {
	val := c.Locals(localsKeyWasPutToCache)
	if wasPut, ok := val.(bool); ok {
		return wasPut
	}
	return val != nil
}

// New creates idempotency middleware that caches responses keyed by the
// configured idempotency header.
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)

	maskKey := redact.Masker(!cfg.DisableValueRedaction)

	// The standard header falls back on the one earlier versions read by default.
	fallback := utils.EqualFold(cfg.KeyHeader, fiber.HeaderIdempotencyKey)

	// Snapshot the configured names so later mutation of the caller's slice
	// cannot change an already-constructed handler. Matching uses
	// utils.EqualFold, so no lowercased copies are needed and comparing
	// against the canonical-case names fasthttp reports stays allocation-free.
	keepResponseHeaders := slices.Clone(cfg.KeepResponseHeaders)

	// keepHeader reports whether a header the handler wrote is stored and a
	// stored one is replayed: with no list, every header but the cookies, which
	// only a name in the list keeps; with one, the named headers and the
	// requiredHeaders alone. Trailer never is, as the fields it announces are not
	// stored.
	keepHeader := func(header string) bool {
		if utils.EqualFold(header, fiber.HeaderTrailer) {
			return false
		}
		if keepResponseHeaders == nil {
			return !isCookieHeader(header)
		}
		named := func(keep string) bool { return utils.EqualFold(header, keep) }
		return slices.ContainsFunc(keepResponseHeaders, named) || slices.ContainsFunc(requiredHeaders, named)
	}

	// maybeWriteCachedResponse writes the response stored under key, if there is one. One stored for a method,
	// host or path other than route's, or with a fingerprint other than digest, answers another request: nothing
	// of it is written, and the request ends with ErrReusedIdempotencyKey.
	maybeWriteCachedResponse := func(c fiber.Ctx, key string, route [sha256.Size]byte, digest []byte) (bool, error) {
		if val, err := readStored(c, cfg.Storage, key); err != nil {
			return false, err
		} else if val != nil {
			var res response
			if err := res.decode(val); err != nil {
				return false, fmt.Errorf("failed to unmarshal response: %w", err)
			}
			// A response an earlier version stored names no method, host or path, and is replayed as it was then.
			if len(res.Route) != 0 && subtle.ConstantTimeCompare(res.Route, route[:]) != 1 {
				return true, ErrReusedIdempotencyKey
			}
			if digest != nil && len(res.Fingerprint) != 0 && subtle.ConstantTimeCompare(res.Fingerprint, digest) != 1 {
				return true, ErrReusedIdempotencyKey
			}

			answer.MarkReplayed(c.RequestCtx())
			_ = c.Status(res.StatusCode)

			for _, header := range res.Replaced {
				if keepHeader(header) {
					c.RequestCtx().Response.Header.Del(header)
				}
			}
			for header, vals := range res.Headers {
				// A stored entry goes through the same filter: one an earlier
				// version wrote, or one written under another configuration,
				// may hold more than this one keeps.
				if !keepHeader(header) {
					continue
				}
				for _, val := range vals {
					c.RequestCtx().Response.Header.Add(header, val)
				}
				if header == fiber.HeaderContentType && len(vals) == 1 && vals[0] == "" {
					c.RequestCtx().Response.Header.SetNoDefaultContentType(true)
				}
			}

			if len(res.Body) != 0 {
				if err := c.Send(res.Body); err != nil {
					return true, err
				}
			}

			// Set over any value stored for it: only a replay is marked.
			if cfg.ReplayHeader != "" {
				c.Set(cfg.ReplayHeader, "true")
			}

			_ = ctxlocal.Set(c, localsKeyIsFromCache, true)

			return true, nil
		}

		return false, nil
	}

	return handlerinfo.Describe(func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		// The key is read into a buffer that already holds storagePrefix, so the entry key costs one copy.
		// A UUID fits the array; a longer key grows onto the heap.
		var buf, legacyBuf [128]byte
		dst, found, keyErr := headerKey(c, append(buf[:0], storagePrefix...), cfg.KeyHeader)
		if fallback && keyErr == nil {
			legacy, legacyFound, legacyErr := headerKey(c, append(legacyBuf[:0], storagePrefix...), legacyKeyHeader)
			switch {
			case legacyErr != nil:
				found, keyErr = true, legacyErr
			case legacyFound && !found:
				dst, found = legacy, true
			case legacyFound && !bytes.Equal(dst, legacy):
				keyErr = fmt.Errorf("%w: %s and %s differ", ErrInvalidIdempotencyKey, cfg.KeyHeader, legacyKeyHeader)
			}
		}

		// Don't execute middleware if the request carries no idempotency key
		if !found {
			// A request the server refused while reading it keeps that refusal.
			if cfg.RequireKey && !errorreplay.Active(c.RequestCtx()) {
				return ErrMissingIdempotencyKey
			}
			return c.Next()
		}
		// A refused request runs no handler, so there is nothing to store for its retry.
		if errorreplay.Active(c.RequestCtx()) {
			return c.Next()
		}
		if keyErr != nil {
			return keyErr
		}
		// Copied once, before anything reads it: the validator may keep what it
		// is handed, a handler that rewrote the header would not change what is
		// hashed or logged, and the lock and the storage retain the unscoped key.
		entryKey := string(dst)
		key := entryKey[len(storagePrefix):]

		// Validate key
		if err := cfg.KeyHeaderValidate(key); err != nil {
			return err
		}

		// The key a response is stored and locked under: a digest of the scope
		// and the key when the config scopes it, otherwise the key alone.
		storageKey := key
		if cfg.KeyScope != nil {
			entryKey = scopedKey(cfg.KeyScope(c), key)
			storageKey = entryKey[len(storagePrefix):]
		}

		// The pass that holds the lock stores the response. The keys are internal state, kept on the RequestCtx past Locals.
		held, holding := c.RequestCtx().UserValue(localsKeyHeld).(*heldKeys)
		if holding && held.has(storageKey) {
			return c.Next()
		}

		// The method, host and path a stored response must have been stored for. Taken before the handler runs,
		// which may rewrite the request.
		// It is handed on by value, so that it stays off the heap.
		route := routeDigest(c)

		// The digest a stored response must have been stored with, when the config fingerprints requests.
		// Taken before the handler runs, which may rewrite the request.
		var digest []byte
		if cfg.Fingerprint != nil {
			// The function reads the body to tell payloads apart, and fasthttp reads a streamed one to its end
			// whatever its size: it is held to BodyLimit first, as the body readers of Ctx hold it.
			if err := bufferBodyStream(c); err != nil {
				return err
			}
			sum := requestDigest(c, cfg.Fingerprint(c))
			digest = sum[:]
		}

		// First-pass: if the idempotency key is in the storage, get and return the response
		if ok, err := maybeWriteCachedResponse(c, entryKey, route, digest); err != nil {
			if errors.Is(err, ErrReusedIdempotencyKey) {
				return err
			}
			return fmt.Errorf("failed to write cached response at fastpath: %w", err)
		} else if ok {
			return nil
		}

		if err := cfg.Lock.Lock(storageKey); err != nil {
			// A status the locker chose, such as ErrRequestInProgress, reaches the client as it wrote it.
			if _, ok := errors.AsType[*fiber.Error](err); ok {
				return err
			}
			return fmt.Errorf("failed to lock: %w", err)
		}
		if !holding {
			held = acquireHeldKeys()
			c.RequestCtx().SetUserValue(localsKeyHeld, held)
		}
		held.add(storageKey)
		defer func() {
			held.remove(storageKey)
			// A handler timeout.New gave up on may still find the list, so it must not go to another request.
			if !holding && !answer.Of(c.IsAbandoned(), c.RequestCtx()).TimedOut() {
				c.RequestCtx().SetUserValue(localsKeyHeld, nil)
				heldKeysPool.Put(held)
			}
			if err := cfg.Lock.Unlock(storageKey); err != nil {
				log.Errorf("[IDEMPOTENCY] failed to unlock key %q: %v", maskKey(key), err)
			}
		}()

		// Lock acquired. If the idempotency key now is in the storage, get and return the response
		if ok, err := maybeWriteCachedResponse(c, entryKey, route, digest); err != nil {
			if errors.Is(err, ErrReusedIdempotencyKey) {
				return err
			}
			return fmt.Errorf("failed to write cached response while locked: %w", err)
		} else if ok {
			return nil
		}

		// Earlier middleware runs again on a replay. Copy its header lines now,
		// before downstream handlers can overwrite their backing buffers. Only
		// new or changed lines belong in the stored response; each line is taken
		// once, which preserves identical lines that downstream handlers
		// deliberately add again.
		earlier := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseResponse(earlier)
		c.Response().Header.CopyTo(&earlier.Header)
		upstream := make([]headerLine, 0, 16)
		for k, v := range earlier.Header.All() {
			if keepHeader(utils.UnsafeString(k)) {
				upstream = append(upstream, headerLine{name: k, value: v})
			}
		}

		before := answer.Before(c.RequestCtx())
		// Execute the request handler
		requesthold.Everything.Ask(c.RequestCtx()) // a response is stored whatever its size
		requesthold.Finish(c.RequestCtx())
		chainErr := c.Next()
		after := before.After(c.IsAbandoned())
		ended := after.Ended()
		if chainErr != nil && ended == nil && !errors.Is(chainErr, answer.ErrEndedLate) {
			// If the request handler returned an error, return it and skip idempotency. An error does not undo what the
			// handler has done before it called c.End.
			return chainErr
		}

		// A handler timeout.New gave up on may still write the response, also when a middleware in between answered its
		// error.
		if after.Unfinished() {
			return chainErr
		}

		// A dropped or hijacked connection is sent nothing, so there is no answer to replay, nor is there one of a stream
		// that c.End has sent.
		if after.Unsent() || after.Gone() {
			return chainErr
		}
		if ended != nil {
			cookielayer.PutBack(c.RequestCtx(), ended)
		}

		// The retry has to be processed if this request was not. A handler may not know that the upload broke off, as
		// c.Body returns the error as the body.
		if status := c.Res().StatusCode(); status == fiber.StatusTooEarly || status == fiber.StatusMisdirectedRequest ||
			bodystream.Failed(c.Request()) {
			return chainErr
		}

		// Body reads a stream to its end, maybe never, and keeps a read error as the body. One that
		// declares no length or more than maxStoredStream, or delivers other than it declares, goes out unrecorded.
		if c.Response().IsBodyStream() {
			if n := c.Response().Header.ContentLength(); n < 0 || n > maxStoredStream || !sizedstream.Read(c.RequestCtx(), n) {
				return chainErr
			}
		}

		// Construct response
		res := &response{
			StatusCode:  c.Res().StatusCode(),
			Body:        c.Response().Body(),
			Fingerprint: digest,
			Route:       route[:],
		}
		{
			// Read the header lines as the handler wrote them. The response
			// header binder would split values on commas whenever the app sets
			// EnableSplittingOnParsers, turning one Set-Cookie with an Expires
			// date into two broken lines on replay.
			headers := make(map[string][]string)
			for k, v := range c.Response().Header.All() {
				// Judged before the name is copied, so a line that is not
				// kept costs nothing.
				if !keepHeader(utils.UnsafeString(k)) {
					continue
				}
				var found bool
				if upstream, found = takeLine(upstream, k, v); found {
					continue
				}
				name := string(k)
				headers[name] = append(headers[name], string(v))
			}
			// Earlier middleware sets the lines the handler replaced again on a replay, which drops them by the
			// name of the header, so all the lines it was sent with are stored, the unchanged ones too.
			res.Replaced = replacedHeaders(upstream)
			if len(res.Replaced) > 0 {
				for _, name := range res.Replaced {
					delete(headers, name)
				}
				for k, v := range c.Response().Header.All() {
					if slices.Contains(res.Replaced, utils.UnsafeString(k)) {
						name := string(k)
						headers[name] = append(headers[name], string(v))
					}
				}
			}
			// An empty one marks a response without a type. One that has none here has the default.
			if len(c.Response().Header.ContentType()) == 0 && keepHeader(fiber.HeaderContentType) {
				headers[fiber.HeaderContentType] = []string{""}
			}
			res.Headers = headers
		}

		// Marshal response
		bs, err := res.MarshalMsg(nil)
		if err != nil {
			return fmt.Errorf("failed to marshal response: %w", err)
		}

		// Store response
		if err := cfg.Storage.SetWithContext(c, entryKey, bs, cfg.Lifetime); err != nil {
			return fmt.Errorf("failed to save response: %w", err)
		}

		_ = ctxlocal.Set(c, localsKeyWasPutToCache, true)

		return chainErr
	}, &handlerinfo.Info{Header: cfg.KeyHeader, ReplayHeader: cfg.ReplayHeader, RequireKey: cfg.RequireKey})
}

func acquireHeldKeys() *heldKeys {
	if h, ok := heldKeysPool.Get().(*heldKeys); ok {
		return h
	}
	return new(heldKeys)
}
