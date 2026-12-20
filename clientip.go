package fiber

import (
	"github.com/gofiber/fiber/v3/internal/clientip"
)

// A middleware that decides by c.IP(), as ipfilter does, has to know where that
// address came from: behind trusted proxies it can be a proxy's own address,
// standing in for a client whose entry in the ProxyHeader is not an IP address,
// or the 0.0.0.0 that stands for the address a peer on a Unix socket does not
// have. Client-address resolution knows, and the middleware cannot ask it for a
// context directly: importing the middleware here would be a cycle.
//
// From init rather than New, so no request can reach it before it is set.
func init() {
	clientip.SetReader(func(c any) clientip.Address {
		if d, ok := c.(*DefaultCtx); ok {
			return d.clientAddress()
		}
		// Every other Ctx embeds DefaultCtx, whose DefaultReq has clientAddress, and
		// can override IP() and IsFromUnixSocket(). What they return is what the app
		// uses, so they are what is judged.
		r, ok := c.(interface {
			IP() string
			IsFromUnixSocket() bool
			clientAddress() clientip.Address
		})
		if !ok {
			return clientip.Address{}
		}
		client := r.clientAddress()
		client.UnixSocket = r.IsFromUnixSocket()
		if own := r.IP(); own != client.IP {
			client.IP, client.Source = own, clientip.Custom
		}
		return client
	})
}
