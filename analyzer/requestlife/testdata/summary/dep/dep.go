// Package dep holds helpers that another package calls, so that their
// summaries travel as facts.
package dep

import (
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

var cache = map[string]string{}

// Token returns a view of a request header.
func Token(c fiber.Ctx) string { // want Token:"source:true returns:0 results:1 fills:0 retains:0 spawns:0"
	return strings.TrimPrefix(c.Get("Authorization"), "Bearer ")
}

// Clean returns a part of its argument.
func Clean(s string) string { // want Clean:"source:false returns:1 results:1 fills:0 retains:0 spawns:0"
	return utils.TrimSpace(s)
}

// Remember keeps its arguments.
func Remember(key, value string) { // want Remember:"source:false returns:0 results:0 fills:0 retains:11 spawns:0"
	cache[key] = value
}

// Background uses its argument in a goroutine.
func Background(work func()) { // want Background:"source:false returns:0 results:0 fills:0 retains:0 spawns:1"
	go work()
}

// Owned returns a copy.
func Owned(c fiber.Ctx) string {
	return utils.CopyString(c.Get("Authorization"))
}
