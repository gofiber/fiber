package fiber

import (
	"github.com/gofiber/fiber/v3/internal/underway"
)

// A middleware such as logger notes on the context that it runs, to know it again when the routing is restarted. The
// field is private, and internal/underway cannot import fiber without a cycle, so fiber installs the accessor there. It
// does so from init rather than New, so no request can reach the accessor before it is set.
func init() {
	underway.SetAccessor(func(ctx any) *underway.Notes {
		if c := (settingsAccessor{}).defaultOf(ctx); c != nil {
			return &c.underway
		}
		return &underway.Notes{}
	})
}
