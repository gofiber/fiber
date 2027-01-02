// Package cookielayertest has a simple cookielayer.Codec for tests.
package cookielayertest

import (
	"strings"

	"github.com/gofiber/fiber/v3/internal/cookielayer"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/valyala/fasthttp"
)

// Codec returns one whose layer is mark, in front of the value of a cookie. Like encryptcookie, it drops a request cookie that
// is without the layer. A cookie named "skipped" gets none, and any other one gets err as well.
func Codec(mark string, err error) *cookielayer.Codec {
	skips := func(line string) bool { return strings.HasPrefix(line, "skipped=") }
	decrypt := func(header *fasthttp.RequestHeader) bool {
		var cookies []string
		for name, value := range header.Cookies() {
			if inner, ok := strings.CutPrefix(string(value), mark); ok {
				cookies = append(cookies, string(name)+"="+inner)
			}
		}
		fieldname.Detach(header)
		header.DelAllCookies()
		header.Set(fasthttp.HeaderCookie, strings.Join(cookies, "; "))
		return true
	}
	encrypt := func(line string) (string, error) {
		if skips(line) {
			return line, nil
		}
		return strings.Replace(line, "=", "="+mark, 1), err
	}
	return cookielayer.New(decrypt, encrypt, skips)
}
