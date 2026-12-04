// Package silent holds request data that never outlives the handler, or whose escape cannot be proven.
package silent

import (
	"bytes"
	"context"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

var (
	lastID     string
	lastBody   []byte
	lastMethod string
	count      int
	runner     func(func())
)

type record struct{ id string }

func process(string) {}

func watch(context.Context) {}

func cloned(c fiber.Ctx) error {
	lastID = strings.Clone(c.Get("X-Id"))
	lastID = utils.CopyString(c.Params("id"))
	lastBody = bytes.Clone(c.Body())
	lastBody = utils.CopyBytes(c.Body())
	return nil
}

func converted(c fiber.Ctx) error {
	lastID = string(c.Body())
	lastBody = []byte(c.Get("X-Id"))
	lastID = "id:" + c.Params("id")
	n, err := strconv.Atoi(c.Query("n"))
	count = n
	return err
}

func usedInsideTheHandler(c fiber.Ctx) error {
	id := strings.TrimSpace(c.Get("X-Id"))
	if id == "" {
		return fiber.ErrBadRequest
	}
	return c.SendString(id)
}

// fill stores into memory its caller owns: whether that outlives the request is not proven here.
func fill(dst *record, c fiber.Ctx) {
	dst.id = c.Get("X-Id")
}

func deferred(c fiber.Ctx) error {
	id := c.Params("id")
	defer func() { process(id) }()
	return nil
}

func contextAndLocals(c fiber.Ctx) error {
	go watch(c.Context())
	c.Locals("id", c.Get("X-Id"))
	return nil
}

// An unknown call that receives a closure, such as errgroup.Go, stops the taint: it is not proven to keep it.
func unknownCallReceivesClosure(c fiber.Ctx) error {
	id := c.Params("id")
	runner(func() { process(id) })
	return nil
}

// Method, Scheme and the like return values that do not view the request buffer.
func copiedByFiber(c fiber.Ctx) error {
	lastMethod = c.Method()
	lastID = c.Scheme()
	lastID = c.BaseURL()
	return nil
}

func nonStringGeneric(c fiber.Ctx) error {
	count = fiber.Query[int](c, "n")
	return nil
}

func localChannel(c fiber.Ctx) error {
	ch := make(chan string, 1)
	ch <- c.Get("X-Id")
	return c.SendString(<-ch)
}

func localStruct(c fiber.Ctx) error {
	r := record{id: c.Get("X-Id")}
	return c.SendString(r.id)
}

// identity returns its parameter: the analyzer does not follow values back out of calls.
func identity(s string) string { return s }

func throughIdentity(c fiber.Ctx) error {
	lastID = identity(c.Get("X-Id"))
	return nil
}

// notAHandler has no request parameter, so it is outside the analysis.
func notAHandler(s string) string {
	return strings.TrimSpace(s)
}
