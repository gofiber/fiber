// Package summary holds values that travel through declared functions.
package summary

import (
	"sync"

	"github.com/gofiber/fiber/v3"

	"fiberlint.test/summary/dep"
)

var (
	text   string
	names  []string
	shared input
)

type input struct {
	Name string `query:"name"`
}

func use(...any) {}

// token is a source: it returns request data that it reads itself.
func token(c fiber.Ctx) string {
	return c.Get("Authorization")
}

// first returns a part of its argument.
func first(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// keep stores its argument where it outlives the handler.
func keep(name string) {
	names = append(names, name)
}

// forward does what keep does, one call away.
func forward(name string) {
	keep(name)
}

// detach uses its argument in a goroutine that it does not wait for.
func detach(work func()) {
	go work()
}

// join waits for the goroutine that uses its argument.
func join(work func()) {
	var wg sync.WaitGroup
	wg.Go(work)
	wg.Wait()
}

// bind fills its argument with request data.
func bind(c fiber.Ctx, out *input) error {
	return c.Bind().Query(out)
}

// last walks a list, and calls itself.
func last(values []string) string {
	if len(values) > 1 {
		return last(values[1:])
	}
	return first(values)
}

// owned returns a copy.
func owned(c fiber.Ctx) string {
	return string(c.Body())
}

type service interface {
	Remember(name string)
}

func local(c fiber.Ctx, svc service) error {
	text = token(c)                           // want `request data from summary.token escapes the handler: stored in package-level variable "text"`
	text = first([]string{c.Query("q")})      // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`
	text = last([]string{"a", c.Params("b")}) // want `request data from Ctx.Params escapes the handler: stored in package-level variable "text"`
	keep(c.Query("name"))                     // want `request data from Ctx.Query escapes the handler: kept by summary.keep`
	forward(c.Query("name"))                  // want `request data from Ctx.Query escapes the handler: kept by summary.forward`
	detach(func() { use(c.Body()) })          // want `fiber.Ctx escapes the handler: used by a goroutine that is not waited for`

	var in input
	if err := bind(c, &in); err != nil {
		return err
	}
	go use(in.Name) // want `request data from summary.bind escapes the handler: used by a goroutine that is not waited for`

	if err := bind(c, &shared); err != nil { // want `request data from summary.bind escapes the handler: stored in package-level variable "shared"`
		return err
	}

	// A copy, a constant and a call through an interface end the trail.
	text = owned(c)
	keep("constant")
	svc.Remember(c.Query("name"))
	join(func() { use(c.Body()) })
	return nil
}

// A method of a custom context is a declared function like any other.
type appCtx struct {
	fiber.DefaultCtx
}

func (c *appCtx) tenant() string {
	return c.Get("X-Tenant")
}

func custom(c *appCtx) error {
	text = c.tenant() // want `request data from appCtx.tenant escapes the handler: stored in package-level variable "text"`
	return nil
}

func imported(c fiber.Ctx) error {
	text = dep.Token(c)                      // want `request data from dep.Token escapes the handler: stored in package-level variable "text"`
	text = dep.Clean(c.Query("q"))           // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`
	dep.Remember(c.Params("id"), "constant") // want `request data from Ctx.Params escapes the handler: kept by dep.Remember`
	dep.Background(func() { use(c.Body()) }) // want `fiber.Ctx escapes the handler: used by a goroutine that is not waited for`
	text = dep.Owned(c)
	return nil
}
