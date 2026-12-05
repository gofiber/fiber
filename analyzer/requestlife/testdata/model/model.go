// Package model holds one case for each kind of entry in the model of the
// Fiber, fasthttp and standard library APIs.
package model

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"unsafe"

	"github.com/gofiber/fiber/v3"
)

var (
	text    string
	raw     []byte
	failure error
	reader  io.Reader
	parent  context.Context
	lastReq fiber.Req
)

type input struct {
	Name string `query:"name"`
	Age  int    `query:"age"`
}

func use(...any) {}

func fasthttpObjects(c fiber.Ctx) error {
	raw = c.RequestCtx().PostBody()            // want `request data from RequestCtx.PostBody escapes the handler: stored in package-level variable "raw"`
	raw = c.RequestCtx().QueryArgs().Peek("q") // want `request data from Args.Peek escapes the handler: stored in package-level variable "raw"`
	raw = c.Request().Header.Peek("X-Name")    // want `request data from RequestHeader.Peek escapes the handler: stored in package-level variable "raw"`
	raw = c.Request().URI().Path()             // want `request data from URI.Path escapes the handler: stored in package-level variable "raw"`
	raw = c.Response().Body()                  // want `request data from Response.Body escapes the handler: stored in package-level variable "raw"`
	go use(c.RequestCtx())                     // want `Ctx.RequestCtx escapes the handler: used by a goroutine that is not waited for`
	go use(&c.RequestCtx().Request)            // want `Ctx.RequestCtx escapes the handler: used by a goroutine that is not waited for`

	// These return new memory, or memory of the caller.
	raw, _ = c.Request().BodyGunzip()
	raw = c.Request().Header.AppendBytes(nil)
	text = c.Request().URI().String()
	go use(c.RequestCtx().UserValue("job"))
	return nil
}

func halves(c fiber.Ctx) error {
	text = c.Req().Get("X-Name") // want `request data from Ctx.Get escapes the handler: stored in package-level variable "text"`
	text = c.Res().Get("X-Name") // want `request data from Res.Get escapes the handler: stored in package-level variable "text"`
	raw = c.Res().Body()         // want `request data from Res.Body escapes the handler: stored in package-level variable "raw"`
	lastReq = c.Req()            // want `fiber.Req escapes the handler: stored in package-level variable "lastReq"`
	text = c.Req().Method()
	return nil
}

func binders(c fiber.Ctx) error {
	var in input
	if err := c.Bind().Query(&in); err != nil {
		return err
	}
	text = in.Name // want `request data from Bind.Query escapes the handler: stored in package-level variable "text"`
	go use(in.Age)

	var decoded input
	if err := c.Bind().JSON(&decoded); err != nil {
		return err
	}
	text = decoded.Name

	var all input
	if err := c.Bind().All(&all); err != nil {
		return err
	}
	text = all.Name // want `request data from Bind.All escapes the handler: stored in package-level variable "text"`
	return nil
}

func generics(c fiber.Ctx) error {
	text = fiber.Query[string](c, "q") // want `request data from fiber.Query escapes the handler: stored in package-level variable "text"`
	go use(fiber.Query[int](c, "n"))
	return nil
}

func library(c fiber.Ctx) error {
	text = strings.ToLower(strings.TrimSpace(c.Get("X-Name")))    // want `request data from Ctx.Get escapes the handler: stored in package-level variable "text"`
	raw = bytes.TrimPrefix(c.Body(), []byte("data:"))             // want `request data from Ctx.Body escapes the handler: stored in package-level variable "raw"`
	_, text, _ = strings.Cut(c.Query("pair"), "=")                // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`
	failure = errors.New(c.Query("reason"))                       // want `request data from Ctx.Query escapes the handler: stored in package-level variable "failure"`
	failure = fiber.NewError(400, c.Query("reason"))              // want `request data from Ctx.Query escapes the handler: stored in package-level variable "failure"`
	reader = bytes.NewReader(c.Body())                            // want `request data from Ctx.Body escapes the handler: stored in package-level variable "reader"`
	parent = context.WithValue(c.Context(), key{}, c.Query("id")) // want `request data from Ctx.Query escapes the handler: stored in package-level variable "parent"`
	text = c.App().GetString(c.Query("q"))                        // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`
	text = max(c.Query("a"), "b")                                 // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`

	// The context that Fiber hands out is safe to keep, and so is an error on its way out.
	parent = c.Context()
	go use(c.Context())
	return fiber.NewError(400, c.Query("reason"))
}

type key struct{}

func conversions(c fiber.Ctx) error {
	body := c.Body()
	text = unsafe.String(unsafe.SliceData(body), len(body)) // want `request data from Ctx.Body escapes the handler: stored in package-level variable "text"`
	text = *(*string)(unsafe.Pointer(&body))                // want `request data from Ctx.Body escapes the handler: stored in package-level variable "text"`
	return nil
}

// A context type of the application is a context wherever it embeds one of Fiber's.
type appCtx struct {
	fiber.DefaultCtx
	tenant *tenant
}

type tenant struct{ name string }

type wideCtx interface {
	fiber.Ctx
	Tenant() string
}

var lastTenant *tenant

func custom(c *appCtx, wide wideCtx) error {
	text = c.Query("q")    // want `request data from Ctx.Query escapes the handler: stored in package-level variable "text"`
	go use(c)              // want `model.appCtx escapes the handler: used by a goroutine that is not waited for`
	go use(wide)           // want `model.wideCtx escapes the handler: used by a goroutine that is not waited for`
	text = wide.Get("X-T") // want `request data from Ctx.Get escapes the handler: stored in package-level variable "text"`

	// What the context points to belongs to the application.
	lastTenant = c.tenant
	go use(c.tenant.name)
	return c.Next()
}
