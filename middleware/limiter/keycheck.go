package limiter

import (
	"net"
	"sync/atomic"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/clientip"
	"github.com/gofiber/fiber/v3/log"
)

// ErrNoClientIP is returned for a request that RequireClientIP refuses: its default key, c.IP(), is not one IP
// address. The app's ErrorHandler answers it, by default with a plain 403 Forbidden, as it answers a request that
// ipfilter refuses. An ErrorHandler of your own can tell it apart with errors.Is.
var ErrNoClientIP = fiber.NewError(fiber.StatusForbidden)

// keyCheck tells whether the default key of a request is one IP address. Fiber's own c.IP() is anything else only
// when the app reads it from a trusted proxy's ProxyHeader without EnableIPValidation, or when the peer has no
// address, as on a Unix socket, or a malformed one. So keyCheck refuses a key that names no address outright, tests
// the rest of the key of Fiber's own context for such an app alone, and remembers what the settings of the app it
// last served say. A custom context can override IP() to return anything, so its key is always tested.
type keyCheck struct {
	mode        atomic.Pointer[appMode]
	warnedChain atomic.Bool // whether warn has logged that a key was not one IP address
	warnedEmpty atomic.Bool // whether warn has logged that a key named no address
	warnedProxy atomic.Bool // whether warn has logged that a key fell back to a trusted proxy
}

// appMode is whether app's settings can make c.IP() the raw ProxyHeader.
type appMode struct {
	app *fiber.App
	raw bool
}

// oneIP reports whether key, the c.IP() of c found from source, is one IP address and not a trusted proxy's fallback.
func (k *keyCheck) oneIP(c fiber.Ctx, key string, source clientip.Source) bool {
	if source == clientip.FellBack || noAddress(key) || (key == noPeerIP && peerless(c)) {
		return false
	}
	if _, own := c.(*fiber.DefaultCtx); !own {
		return utils.IsIPv4(key) || utils.IsIPv6(key)
	}
	app := c.App()
	mode := k.mode.Load()
	if mode == nil || mode.app != app {
		config := app.Config()
		mode = &appMode{app: app, raw: config.TrustProxy && config.ProxyHeader != "" && !config.EnableIPValidation}
		k.mode.Store(mode)
	}
	return !mode.raw || utils.IsIPv4(key) || utils.IsIPv6(key)
}

// noAddress reports whether key, a c.IP(), names no address at all, which it can under any settings. It is empty for
// a peer whose address is missing. For one whose address has neither 4 nor 16 bytes it is what net.IP writes: <nil>
// for no bytes, and ? followed by the bytes otherwise. No IP address starts with ? or <, so the test costs two
// comparisons. Besides an address, Fiber's own c.IP() answers for a peer with these and with noPeerIP.
func noAddress(key string) bool {
	return key == "" || key[0] == '?' || key[0] == '<'
}

// noPeerIP is what c.IP() writes for a peer that is on neither TCP nor UDP, as one on a Unix socket is, and so has
// no IP address. Every such peer would share the bucket of 0.0.0.0.
const noPeerIP = "0.0.0.0"

// peerless reports whether the peer of c is such a peer, for a key that is noPeerIP. A peer on TCP or UDP whose
// address is 0.0.0.0 has that address. Only a request with that key asks, so any other costs one comparison.
func peerless(c fiber.Ctx) bool {
	_, transport := clientip.PeerIP(clientip.RemoteAddr(c.RequestCtx()))
	return transport != clientip.OnIP
}

// warn logs that key, the default key of c, is not one IP address. Each of its three causes is logged once for the
// limiter, so a harmless first one, such as a health check the proxy sends without a ProxyHeader, hides no chain. The
// key is left out: the client wrote it.
func (k *keyCheck) warn(c fiber.Ctx, key string, source clientip.Source) {
	if source == clientip.FellBack {
		if !k.warnedProxy.Load() && k.warnedProxy.CompareAndSwap(false, true) {
			log.Warn("limiter: a trusted proxy names the client in the ProxyHeader in a way that is not an IP " +
				"address, such as with a port or as unknown, so c.IP(), the default key, falls back to the proxy " +
				"and such requests share a bucket; RequireClientIP refuses them")
		}
		return
	}
	if fromPeer(c, key) {
		if !k.warnedEmpty.Load() && k.warnedEmpty.CompareAndSwap(false, true) {
			log.Warn("limiter: c.IP(), the default key, is empty or names no address: the trusted proxy sent no " +
				"ProxyHeader, the peer has no IP address (as on a Unix socket) or a malformed one, or the app's " +
				"context overrides IP(), so such requests share a bucket; RequireClientIP refuses them")
		}
		return
	}
	if !k.warnedChain.Load() && k.warnedChain.CompareAndSwap(false, true) {
		log.Warn("limiter: c.IP(), the default key, is not one IP address: the app reads it from ProxyHeader without " +
			"EnableIPValidation, or its context overrides IP(), so a client can get a new bucket with every value it " +
			"sends; set EnableIPValidation when ProxyHeader is a chain such as X-Forwarded-For, or set a " +
			"KeyGenerator, and set RequireClientIP to refuse such requests")
	}
}

// fromPeer reports whether key, a c.IP() of c that is not one IP address, is one no client chose: it is empty, or it
// is what c.IP() writes for the peer of c, which has no IP address or a malformed one. A ProxyHeader a client wrote,
// or the IP() of a custom context, can start with the same ? or <, and a client can vary that. A peer whose address
// is malformed is no trusted proxy, so its ProxyHeader is not read. The peer's address is written out only when it
// is malformed.
func fromPeer(c fiber.Ctx, key string) bool {
	if key == "" || (key == noPeerIP && peerless(c)) {
		return true
	}
	if !noAddress(key) {
		return false
	}
	peer, transport := clientip.PeerIP(c.RequestCtx().RemoteAddr())
	if transport != clientip.OnIP || len(peer) == net.IPv4len || len(peer) == net.IPv6len {
		return false
	}
	return key == peer.String()
}
