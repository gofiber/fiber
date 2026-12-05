// Package copies holds what ends the trail of a value: every way to copy it,
// and every call that the analyzer does not know.
package copies

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

var (
	text   string
	raw    []byte
	number int
	parts  []string
)

func unknown(s string) string { return strings.Repeat(s, 2) }

func copies(c fiber.Ctx) error {
	text = utils.CopyString(c.Query("q"))
	raw = utils.CopyBytes(c.Body())
	text = strings.Clone(c.Get("X-Name"))
	raw = bytes.Clone(c.Body())
	text = string(c.Body())
	raw = []byte(c.Query("q"))
	raw = append([]byte(nil), c.Body()...)
	raw = append(raw[:0], c.Query("q")...)
	text = "id:" + c.Params("id")
	text = fmt.Sprintf("%s", c.Query("q"))
	text = strings.Join([]string{c.Query("a"), c.Query("b")}, ",")
	number, _ = strconv.Atoi(c.Query("n"))
	number = copy(raw, c.Body())
	parts = append(parts, utils.CopyString(c.Query("q")))
	text = unknown(c.Query("q"))

	name := c.Query("name")
	name = utils.CopyString(name)
	text = name
	return nil
}
