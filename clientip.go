package fiber

import (
	"github.com/gofiber/fiber/v3/internal/clientip"
)

// A middleware that decides by c.IP(), as ipfilter does, has to know where that
// address came from: behind trusted proxies it can be a proxy's own address,
// standing in for a client whose entry in the ProxyHeader is not an IP address.
// Only the walk that chose it knows, and the middleware cannot ask it directly:
// the walk is unexported, and importing the middleware here would be a cycle.
//
// From init rather than New, so no request can reach it before it is set.
func init() {
	clientip.SetReader(func(c any) (string, clientip.Source) {
		// Every Ctx embeds DefaultCtx, whose DefaultReq has this unexported method.
		r, ok := c.(interface {
			clientIP() (string, clientip.Source)
		})
		if !ok {
			return "", clientip.Peer
		}
		return r.clientIP()
	})
}
