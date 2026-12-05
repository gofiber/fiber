// Package immutable is checked with the -immutable flag, which describes an
// application that sets fiber.Config.Immutable.
package immutable

import "github.com/gofiber/fiber/v3"

var (
	text    string
	raw     []byte
	lastCtx fiber.Ctx
)

type input struct {
	Name string `query:"name"`
}

func handler(c fiber.Ctx) error {
	// The getters of the context return copies.
	text = c.Query("q")
	raw = c.Body()
	text = c.App().GetString(c.Get("X-Name"))
	text = fiber.Query[string](c, "q")

	// A comment may silence a report that the same code gets without the flag.
	//fiberlint:ignore requestlife: this handler also runs without Immutable
	text = c.Query("ignored")

	// Everything else still belongs to the request.
	raw = c.Res().Body()            // want `request data from Res.Body escapes the handler: stored in package-level variable "raw"`
	raw = c.RequestCtx().PostBody() // want `request data from RequestCtx.PostBody escapes the handler: stored in package-level variable "raw"`
	lastCtx = c                     // want `fiber.Ctx escapes the handler: stored in package-level variable "lastCtx"`

	var in input
	if err := c.Bind().Query(&in); err != nil {
		return err
	}
	text = in.Name // want `request data from Bind.Query escapes the handler: stored in package-level variable "text"`
	return nil
}
