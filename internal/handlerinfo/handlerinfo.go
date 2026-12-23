// Package handlerinfo lets the constructor of a middleware record how it configured the handler it returns.
//
// The OpenAPI middleware documents a route by the handlers it finds on it. A handler is a function, which tells nothing
// of the settings it captured, so the constructor says what a client sees of them. What it says is plain data: a record
// that led back to the handler, as a function of the application that holds the app does, would keep both forever.
package handlerinfo

import (
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
)

// Info is what a middleware was configured with, as far as a client sees it. A field that means nothing for the
// middleware is left out.
type Info struct {
	// Deprecation and Sunset are the dates that deprecation announces, zero for none.
	Deprecation time.Time
	Sunset      time.Time
	// Header is the header that requestid, cache and responsetime set, and the one that idempotency reads its key from.
	Header string
	// ReplayHeader is the header that idempotency sets on a replayed response, or "" for none.
	ReplayHeader string
	// Cookie is the cookie that csrf keeps its token in.
	Cookie string
	// MediaType is the media type that healthcheck answers with, and the one that keyauth, basicauth, limiter and timeout
	// refuse a request with themselves, or "" when a handler of the application refuses it.
	MediaType string
	// Parameters are the query parameters that paginate reads.
	Parameters []Parameter
	// Sources are where keyauth, csrf and session read their key, token or session ID from, any of which can hold it.
	Sources []Source
	// NoToken is set for the csrf middleware that checks where a request comes from instead of a token.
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

// SourcesOf lists the places an extractor reads, those of the extractors a chain nests included.
func SourcesOf(extractor extractors.Extractor) []Source {
	var sources []Source
	extractor.Walk(func(source extractors.Extractor) bool {
		if len(source.Chain) == 0 {
			sources = append(sources, Source{Kind: source.Source, Key: source.Key, AuthScheme: source.AuthScheme})
		}
		return true
	})
	return sources
}

// Parameter is a query parameter a middleware reads.
type Parameter struct {
	// Schema is its JSON schema, with the default the middleware uses without it.
	Schema map[string]any
	// Name is its name in the query, and Description says what it does.
	Name        string
	Description string
}

// infos holds what was recorded, by the address of the handler's closure. An entry goes when its handler is collected.
var infos = struct {
	byClosure map[uintptr]*Info
	mu        sync.RWMutex
}{byClosure: make(map[uintptr]*Info)}

// Describe records info for handler, a closure its caller just made, and returns handler. Every copy of the handler,
// such as those the routes hold, finds it. The closure must have captured something: a function that did not is one
// value for the whole program, which nothing tells apart and which panics here.
func Describe(handler fiber.Handler, info *Info) fiber.Handler {
	address := addressOf(handler)
	infos.mu.Lock()
	infos.byClosure[address] = info
	infos.mu.Unlock()
	runtime.AddCleanup(closureOf(handler), func(info *Info) { forget(address, info) }, info)
	return handler
}

// forget drops info once the handler it was recorded for is collected, unless a closure made at the same address since
// has recorded its own.
func forget(address uintptr, info *Info) {
	infos.mu.Lock()
	defer infos.mu.Unlock()
	if infos.byClosure[address] == info {
		delete(infos.byClosure, address)
	}
}

// Of returns what was recorded for handler, or nil. Between the collection of a described handler and its cleanup, the
// closure of another function can get its address and so its info: use it only for a handler known to come from a
// constructor that describes every handler it returns.
func Of(handler fiber.Handler) *Info {
	if handler == nil {
		return nil
	}
	infos.mu.RLock()
	defer infos.mu.RUnlock()
	return infos.byClosure[addressOf(handler)]
}

// closureOf returns the closure of a handler. A func value is a pointer to it, which all copies of the value share, and
// which no other closure has, also not one of the same code that captured other variables.
func closureOf(handler fiber.Handler) *byte {
	return *(**byte)(unsafe.Pointer(&handler)) //nolint:gosec // G103: only its address is used, it is never read
}

// addressOf identifies a handler. The address keeps nothing alive.
func addressOf(handler fiber.Handler) uintptr {
	return uintptr(unsafe.Pointer(closureOf(handler))) //nolint:gosec // G103: an identity, never turned back into a pointer
}
