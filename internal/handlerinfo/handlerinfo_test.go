package handlerinfo

import (
	"runtime"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/stretchr/testify/require"
)

// newHandler is the constructor of a middleware. Its handlers share their code and only differ in what they captured.
func newHandler(header string) fiber.Handler {
	return Describe(func(c fiber.Ctx) error {
		c.Set(header, "1")
		return c.Next()
	}, &Info{Header: header})
}

func plainHandler(c fiber.Ctx) error { return c.Next() }

// Test_Of looks up what was recorded for the handlers of routes, which hold copies of the function values.
func Test_Of(t *testing.T) {
	t.Parallel()
	app, sub := fiber.New(), fiber.New()
	app.Get("/one", newHandler("X-One"), plainHandler)
	app.Group("/two", newHandler("X-Two")).Get("/", plainHandler)
	app.Domain("api.example.com").Get("/three", newHandler("X-Three"), plainHandler)
	sub.Get("/four", newHandler("X-Four"), plainHandler)
	app.Use("/mounted", sub)
	app.Handler() // expands the mounted app
	found := map[string]string{}
	for _, route := range app.GetRoutes(false) {
		for _, handler := range route.InnerHandlers() {
			if info := Of(handler); info != nil && route.Method == fiber.MethodGet {
				found[route.Path] = info.Header
			}
		}
	}
	require.Equal(t, map[string]string{"/one": "X-One", "/two": "X-Two", "/three": "X-Three", "/mounted/four": "X-Four"}, found)
	require.Nil(t, Of(plainHandler), "a function that nothing described")
	require.Nil(t, Of(nil))
}

// Test_Describe_ForgetsCollectedHandlers pins that a record goes away with its handler, so that an app that builds
// handlers while it runs, or a test that builds many apps, does not keep them all.
func Test_Describe_ForgetsCollectedHandlers(t *testing.T) {
	t.Parallel()
	const marker = "X-Forgotten"
	count := func() int {
		infos.mu.RLock()
		defer infos.mu.RUnlock()
		n := 0
		for _, info := range infos.byClosure {
			if info.Header == marker {
				n++
			}
		}
		return n
	}
	kept := newHandler(marker)
	for range 100 {
		newHandler(marker)
		// An extractor that refers back to its handler, like the method of a server that holds the app.
		var server struct{ handler fiber.Handler }
		extractor := extractors.FromCustom("key", func(fiber.Ctx) (string, error) { return "", server.handler(nil) })
		server.handler = Describe(func(c fiber.Ctx) error {
			_, err := extractor.Extract(c)
			return err
		}, &Info{Header: marker, Sources: SourcesOf(extractor)})
	}
	require.Eventually(t, func() bool { runtime.GC(); return count() == 1 }, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, marker, Of(kept).Header)
	runtime.KeepAlive(kept)
}

// Test_Describe_AddressTakenAgain pins that the cleanup of a collected handler does not remove the record of a new
// handler that got the same address.
func Test_Describe_AddressTakenAgain(t *testing.T) {
	t.Parallel()
	handler := newHandler("X-First")
	second := &Info{Header: "X-Second"}
	Describe(handler, second) // as a new closure at the same address does
	forget(addressOf(handler), &Info{Header: "X-First"})
	require.Same(t, second, Of(handler))
	forget(addressOf(handler), second)
	require.Nil(t, Of(handler))
}

func Test_SourcesOf(t *testing.T) {
	t.Parallel()
	require.Equal(t, []Source{{Kind: extractors.SourceHeader, Key: "X-Key"}}, SourcesOf(extractors.FromHeader("X-Key")))
	nested := extractors.Chain(extractors.FromAuthHeader("Bearer"), extractors.Chain(extractors.FromQuery("q"), extractors.FromCustom("own", nil)))
	require.Equal(t, []Source{
		{Kind: extractors.SourceAuthHeader, Key: fiber.HeaderAuthorization, AuthScheme: "Bearer"},
		{Kind: extractors.SourceQuery, Key: "q"},
		{Kind: extractors.SourceCustom, Key: "own"},
	}, SourcesOf(nested))
	// A chain skips an extractor without a function, and a header has the same name in any spelling.
	repeated := extractors.Chain(extractors.Extractor{}, extractors.FromHeader("X-Key"), extractors.FromHeader("x-key"), extractors.FromQuery("Key"), extractors.FromQuery("key"))
	require.Equal(t, []Source{
		{Kind: extractors.SourceHeader, Key: "X-Key"}, {Kind: extractors.SourceQuery, Key: "Key"}, {Kind: extractors.SourceQuery, Key: "key"},
	}, SourcesOf(repeated))
}
