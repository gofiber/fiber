// Package handlerinfo lets the constructor of a middleware record how it configured the handler it returns.
//
// The OpenAPI middleware documents a route from the handlers it finds on it. A handler is a function and does not
// reveal the settings it captured, so the constructor records those that matter to a client. A record must not hold
// anything that can refer back to the handler, such as a function of the application that holds the app: neither could
// ever be collected.
package handlerinfo

import (
	"runtime"
	"slices"
	"sync"
	"time"
	"unsafe"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/utils/v2"
)

// Info holds the settings of a middleware that matter to a client. Fields that do not apply to the middleware are left
// empty.
type Info struct {
	// Deprecation and Sunset are the dates that deprecation announces, or zero.
	Deprecation time.Time
	Sunset      time.Time
	// Header is the header that requestid, cache and responsetime set, and the one that idempotency reads its key from.
	Header string
	// ReplayHeader is the header that idempotency sets on a replayed response, or "".
	ReplayHeader string
	// Cookie is the cookie that csrf keeps its token in.
	Cookie string
	// MediaType is the media type of the answers of healthcheck, and of the refusals that keyauth, basicauth, limiter
	// and timeout write themselves. It is "" if a handler of the application writes the refusal.
	MediaType string
	// Parameters are the query parameters that paginate reads.
	Parameters []Parameter
	// SessionSources returns the places that session reads the session ID from. Any one of them can hold it. It looks at
	// the store, which can get another extractor after the middleware was made, but must not keep the store alive.
	SessionSources func() []Source
	// Sources are the places that keyauth and csrf read their key or token from. Any one of them can hold it.
	Sources []Source
	// NoToken is set for the csrf middleware that checks the origin of a request instead of a token.
	NoToken bool
	// NoHeaders is set for a limiter that does not report its window.
	NoHeaders bool
	// RequireKey is set for an idempotency middleware that refuses a request without a key.
	RequireKey bool
	// Links is set for a deprecation or paginate middleware that adds links to the Link header.
	Links bool
}

// Source is a place an extractor reads a value from.
type Source struct {
	// Key is the name of the header, parameter, cookie or field.
	Key string
	// AuthScheme is the scheme of the Authorization header, such as "Bearer".
	AuthScheme string
	Kind       extractors.Source
}

// is reports whether two sources are the same place. The spelling of a header can differ, and so can that of a scheme.
func (s Source) is(other Source) bool {
	sameKey := s.Key == other.Key || (s.Kind == extractors.SourceHeader && utils.EqualFold(s.Key, other.Key))
	return s.Kind == other.Kind && sameKey && utils.EqualFold(s.AuthScheme, other.AuthScheme)
}

// SourcesOf lists the places an extractor reads from, including those of nested chains, each of them once.
func SourcesOf(extractor extractors.Extractor) []Source {
	var sources []Source
	extractor.Walk(func(leaf extractors.Extractor) bool {
		if len(leaf.Chain) > 0 || leaf.Extract == nil { // a chain skips an extractor without a function
			return true
		}
		source := Source{Kind: leaf.Source, Key: leaf.Key, AuthScheme: leaf.AuthScheme}
		if !slices.ContainsFunc(sources, source.is) {
			sources = append(sources, source)
		}
		return true
	})
	return sources
}

// Parameter is a query parameter a middleware reads.
type Parameter struct {
	// Schema is its JSON schema, including the default that applies when the parameter is missing.
	Schema map[string]any
	// Name is its name in the query, and Description says what it does.
	Name        string
	Description string
}

// infos holds the records by the address of the closure of their handler. A record is removed when its handler is
// collected.
var infos = struct {
	byClosure map[uintptr]*Info
	mu        sync.RWMutex
}{byClosure: make(map[uintptr]*Info)}

// Describe records info for handler and returns handler. The record applies to every copy of handler, such as the ones
// that routes hold. handler has to be a closure that the caller has just made and that captured something. A function
// that captured nothing is one value for the whole program, so Describe panics for it.
func Describe(handler fiber.Handler, info *Info) fiber.Handler {
	address := addressOf(handler)
	infos.mu.Lock()
	infos.byClosure[address] = info
	infos.mu.Unlock()
	runtime.AddCleanup(closureOf(handler), func(info *Info) { forget(address, info) }, info)
	return handler
}

// forget removes info once its handler has been collected, unless a newer closure at the same address has recorded its
// own by then.
func forget(address uintptr, info *Info) {
	infos.mu.Lock()
	defer infos.mu.Unlock()
	if infos.byClosure[address] == info {
		delete(infos.byClosure, address)
	}
}

// Of returns what was recorded for handler, or nil. Only call it for handlers of a constructor that describes every
// handler it returns. Between the collection of a handler and its cleanup, another closure can get the same address,
// and Of would return the old record for it.
func Of(handler fiber.Handler) *Info {
	if handler == nil {
		return nil
	}
	infos.mu.RLock()
	defer infos.mu.RUnlock()
	return infos.byClosure[addressOf(handler)]
}

// closureOf returns the closure of a handler. A func value is a pointer to its closure. All copies of the value share
// that pointer, and no other closure has it, not even one with the same code that captured other variables.
func closureOf(handler fiber.Handler) *byte {
	return *(**byte)(unsafe.Pointer(&handler)) //nolint:gosec // G103: only its address is used, it is never read
}

// addressOf returns the address that identifies a handler. It does not keep the handler alive.
func addressOf(handler fiber.Handler) uintptr {
	return uintptr(unsafe.Pointer(closureOf(handler))) //nolint:gosec // G103: an identity, never turned back into a pointer
}
