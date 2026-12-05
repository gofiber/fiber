// Package basic holds the plain cases: a request value goes straight to a
// package-level variable or to a goroutine.
package basic

import "github.com/gofiber/fiber/v3"

type job struct {
	name string
	id   int
}

var (
	lastBody   []byte
	lastName   string
	lastJob    job
	lastCtx    fiber.Ctx
	lastMethod string
	lastLen    int
	isJSON     bool
	anything   any
	tenants    []string
	counts     = map[string]int{}
	jobs       = make(chan string, 8)
)

func use(...any) {}

func stores(c fiber.Ctx) error {
	lastBody = c.Body() // want `request data from Ctx.Body escapes the handler: stored in package-level variable "lastBody"`

	name := c.Query("name")
	lastName = name[1:] // want `request data from Ctx.Query escapes the handler: stored in package-level variable "lastName"`

	counts[c.Params("id")]++ // want `request data from Ctx.Params escapes the handler: stored in package-level variable "counts"`

	tenants = append(tenants, c.Get("X-Tenant")) // want `request data from Ctx.Get escapes the handler: stored in package-level variable "tenants"`

	lastJob = job{name: c.Hostname(), id: 1} // want `request data from Ctx.Hostname escapes the handler: stored in package-level variable "lastJob"`

	anything = c.Queries() // want `request data from Ctx.Queries escapes the handler: stored in package-level variable "anything"`

	lastCtx = c // want `fiber.Ctx escapes the handler: stored in package-level variable "lastCtx"`
	return nil
}

func sends(c fiber.Ctx) error {
	jobs <- c.Get("X-Job") // want `request data from Ctx.Get escapes the handler: sent on package-level variable "jobs"`

	select {
	case jobs <- c.Query("job"): // want `request data from Ctx.Query escapes the handler: sent on package-level variable "jobs"`
	default:
	}
	return nil
}

func spawns(c fiber.Ctx) error {
	go use(c.Query("q")) // want `request data from Ctx.Query escapes the handler: used by a goroutine that is not waited for`

	go func() { // want `fiber.Ctx escapes the handler: used by a goroutine that is not waited for`
		use(c.SendString("late"))
	}()

	go c.SendStatus(200) // want `fiber.Ctx escapes the handler: used by a goroutine that is not waited for`
	return nil
}

// A value that leaves through the request and its response does not escape.
func stays(c fiber.Ctx) error {
	local := map[string]string{}
	local[c.Params("id")] = c.Query("q")
	use(local)

	lastLen = len(c.Body())
	isJSON = c.Get("Content-Type") == "application/json"
	lastMethod = c.Method()

	defer use(c.Query("q"))
	c.Locals("user", c.Get("X-User"))
	if err := c.Next(); err != nil {
		return err
	}
	use(c.Get("X-After"))
	return c.SendString(c.Query("q"))
}

// A handler in a package-level variable is checked too.
var literal = func(c fiber.Ctx) error {
	lastName = c.Query("name") // want `request data from Ctx.Query escapes the handler: stored in package-level variable "lastName"`
	return nil
}

type database struct{}

func (*database) ping() {}

type scope struct {
	c    fiber.Ctx
	db   *database
	name string
}

func (*scope) run() {}

var (
	shared = &database{}
	queue  = make(chan scope, 8)
)

// A struct that holds the context drags it along. Its other fields do not.
func wrappers(c fiber.Ctx) error {
	s := &scope{c: c, db: shared}
	go s.run()             // want `fiber.Ctx escapes the handler: used by a goroutine that is not waited for`
	queue <- scope{c: c}   // want `fiber.Ctx escapes the handler: sent on package-level variable "queue"`
	anything = []*scope{s} // want `fiber.Ctx escapes the handler: stored in package-level variable "anything"`
	go s.db.ping()
	anything = s.db
	return nil
}
