// Package escapes holds request data that provably outlives the handler that read it.
package escapes

import (
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
)

var (
	seen     = map[string]int{}
	cache    = map[string]string{}
	events   = make(chan string, 16)
	lastID   string
	lastBody []byte
	anyValue any
	current  fiber.Ctx
	jobs     []*job
	hooks    []func()
	registry struct{ owner string }
)

type job struct{ id string }

func process(string) {}

// The FAQ case, simplified: a header kept as the key of a package-level map.
func headerAsMapKey(c fiber.Ctx) error {
	seen[c.Get("X-Request-Id")]++ // want `request data from c\.Get escapes the handler through a package-level variable`
	return nil
}

func queryAsMapValue(c fiber.Ctx) error {
	cache["q"] = c.Query("q") // want `request data from c\.Query escapes the handler through a package-level variable`
	return nil
}

func capturedByGoroutine(c fiber.Ctx) error {
	id := c.Params("id")
	go func() { process(id) }() // want `request data from c\.Params escapes the handler through a goroutine`
	return nil
}

func passedToGoroutine(c fiber.Ctx) error {
	go process(c.Params("id")) // want `request data from c\.Params escapes the handler through a goroutine`
	return nil
}

func contextCapturedByGoroutine(c fiber.Ctx) error {
	go func() { process(c.Path()) }() // want `the request context c escapes the handler through a goroutine`
	return nil
}

func rawContextCapturedByGoroutine(c fiber.Ctx) error {
	fctx := c.RequestCtx()
	go func() { _ = fctx.UserValue("k") }() // want `the request context c escapes the handler through a goroutine`
	return nil
}

func sentOnGlobalChannel(c fiber.Ctx) error {
	events <- c.Get("X-Event") // want `request data from c\.Get escapes the handler through a channel send`
	return nil
}

// newAudit sends on a channel the handler did not create, so a reader may hold the value past the handler.
func newAudit(out chan<- string) fiber.Handler {
	return func(c fiber.Ctx) error {
		out <- c.Path() // want `request data from c\.Path escapes the handler through a channel send`
		return nil
	}
}

func storedInGlobal(c fiber.Ctx) error {
	lastID = c.Params("id") // want `request data from c\.Params escapes the handler through a package-level variable`
	return nil
}

func storedInGlobalField(c fiber.Ctx) error {
	registry.owner = c.Get("X-Owner") // want `request data from c\.Get escapes the handler through a package-level variable`
	return nil
}

func bodyStoredInGlobal(c fiber.Ctx) error {
	lastBody = c.Body() // want `request data from c\.Body escapes the handler through a package-level variable`
	return nil
}

func storedAsInterface(c fiber.Ctx) error {
	anyValue = c.Get("X-Any") // want `request data from c\.Get escapes the handler through a package-level variable`
	return nil
}

func contextStoredInGlobal(c fiber.Ctx) error {
	current = c // want `the request context c escapes the handler through a package-level variable`
	return nil
}

func trimmedKeepsTheView(c fiber.Ctx) error {
	lastID = strings.TrimSpace(c.Get("X-Id")) // want `request data from c\.Get escapes the handler through a package-level variable`
	return nil
}

func slicedKeepsTheView(c fiber.Ctx) error {
	lastID = c.Path()[1:] // want `request data from c\.Path escapes the handler through a package-level variable`
	return nil
}

func cutKeepsTheView(c fiber.Ctx) error {
	before, _, _ := strings.Cut(c.Get("X-Pair"), ",")
	lastID = before // want `request data from c\.Get escapes the handler through a package-level variable`
	return nil
}

func elementOfSlice(c fiber.Ctx) error {
	lastID = c.GetAll("Accept")[0] // want `request data from c\.GetAll escapes the handler through a package-level variable`
	return nil
}

func rangeOverMap(c fiber.Ctx) error {
	for k, v := range c.Queries() {
		cache[k] = v // want `request data from c\.Queries escapes the handler through a package-level variable`
	}
	return nil
}

func genericParam(c fiber.Ctx) error {
	lastID = fiber.Params[string](c, "id") // want `request data from fiber\.Params\[string\] escapes the handler through a package-level variable`
	return nil
}

func throughReq(c fiber.Ctx) error {
	lastID = c.Req().Get("X-Id") // want `request data from c\.Req\(\)\.Get escapes the handler through a package-level variable`
	return nil
}

func authorizationCredentials(c fiber.Ctx) error {
	_, lastID = c.Authorization() // want `request data from c\.Authorization escapes the handler through a package-level variable`
	return nil
}

func insideAStruct(c fiber.Ctx) error {
	j := &job{id: c.Get("X-Job")}
	jobs = append(jobs, j) // want `request data from c\.Get escapes the handler through a package-level variable`
	return nil
}

func afterFunc(c fiber.Ctx) error {
	id := c.Params("id")
	time.AfterFunc(time.Second, func() { process(id) }) // want `request data from c\.Params escapes the handler through time\.AfterFunc`
	return nil
}

func closureStoredInGlobal(c fiber.Ctx) error {
	id := c.Params("id")
	hooks = append(hooks, func() { process(id) }) // want `request data from c\.Params escapes the handler through a package-level variable`
	return nil
}

func immediatelyCalledClosure(c fiber.Ctx) error {
	func(s string) {
		lastID = s // want `request data from c\.Get escapes the handler through a package-level variable`
	}(c.Get("X-Id"))
	return nil
}

// newCache keeps request data in a map every request shares.
func newCache() fiber.Handler {
	hits := map[string]int{}
	return func(c fiber.Ctx) error {
		hits[c.Path()]++ // want `request data from c\.Path escapes the handler through a variable shared across requests`
		return nil
	}
}

// joinedGoroutine is a known false positive: the goroutine ends before the handler returns, but proving that a
// join runs on every path needs post-dominance, which the analyzer does not compute. It is documented, and the
// suppression comment covers it.
func joinedGoroutine(c fiber.Ctx) error {
	id := c.Params("id")
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { process(id); wg.Done() }() // want `request data from c\.Params escapes the handler through a goroutine`
	wg.Wait()
	return nil
}

// The handlers of the other request shapes adapter.go accepts are found by their parameter types.
func expressStyle(req fiber.Req, _ fiber.Res) error {
	lastID = req.Get("X-Id") // want `request data from req\.Get escapes the handler through a package-level variable`
	return nil
}

// appCtx is a context made for NewWithCustomCtx; it is a request context because it implements fiber.Ctx.
type appCtx struct{ *fiber.DefaultCtx }

func customContext(c *appCtx) error {
	lastID = c.Get("X-Id") // want `request data from c\.Get escapes the handler through a package-level variable`
	return nil
}
