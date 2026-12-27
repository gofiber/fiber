package fiber

import (
	"github.com/gofiber/fiber/v3/internal/clientip"
)

// A middleware that decides by c.IP(), as ipfilter does, has to know where that
// address came from. Behind trusted proxies, c.IP() can be a proxy's own address,
// standing in for a client whose ProxyHeader entry is not an IP address, or the
// 0.0.0.0 that stands in for the missing address of a peer on a Unix socket. Only
// package fiber can read that for a context, and internal/clientip cannot import
// fiber without a cycle, so fiber installs the reader there.
//
// It is installed from init rather than New, so no request can reach the reader
// before it is set.
func init() {
	clientip.SetReader(func(c any) clientip.Address {
		if d, ok := c.(*DefaultCtx); ok {
			return d.clientAddress()
		}
		// Every other Ctx embeds DefaultCtx, so its DefaultReq has clientAddress, but
		// it can override IP() and IsFromUnixSocket(). The app uses what those return,
		// so the reader answers with them.
		r, ok := c.(interface {
			IP() string
			IsFromUnixSocket() bool
			clientAddress() clientip.Address
			askedIP() bool
		})
		if !ok {
			return clientip.Address{}
		}
		client := r.clientAddress()
		client.UnixSocket = r.IsFromUnixSocket()
		// An override can return the address the walk chose without having asked for it, such as a literal 0.0.0.0. The
		// walk's source describes the address only when it came from DefaultReq.IP, now or earlier in the request.
		if own := r.IP(); own != client.IP || !r.askedIP() {
			client.IP, client.Source = own, clientip.Custom
		}
		return client
	})
}
