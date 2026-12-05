// Package ignore holds the comment that silences a report.
package ignore

import (
	"bufio"

	"github.com/gofiber/fiber/v3"
)

var last string

func handler(c fiber.Ctx) error {
	//fiberlint:ignore requestlife: the test server handles one request
	last = c.Query("above")

	last = c.Query("same") //fiberlint:ignore requestlife: the test server handles one request

	// A comment at the end of a line covers that line only.
	last = c.Query("first") //fiberlint:ignore requestlife: the test server handles one request
	last = c.Query("next")  // want `request data from Ctx.Query escapes the handler: stored in package-level variable "last"`

	/* want `ignore comment needs a reason: //fiberlint:ignore requestlife: <reason>` */ //fiberlint:ignore requestlife

	last = c.Query("bare") // want `request data from Ctx.Query escapes the handler: stored in package-level variable "last"`

	//fiberlint:ignore requestlife: nothing escapes here // want `ignore comment silences no report`
	last = "constant"

	//fiberlint:ignore otherlint: a comment for another analyzer
	last = c.Query("other") // want `request data from Ctx.Query escapes the handler: stored in package-level variable "last"`
	return nil
}

// A comment above a statement covers a report on a later line of it, and
// not the statements within.
func stream(c fiber.Ctx) error {
	q := c.Query("q")
	//fiberlint:ignore requestlife: the stream ends before the next request
	return c.
		SendStreamWriter(func(*bufio.Writer) {
			last = q // want `request data from Ctx.Query escapes the handler: stored in package-level variable "last"`
		})
}
