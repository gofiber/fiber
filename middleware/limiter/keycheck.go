package limiter

import (
	"sync/atomic"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/log"
)

// ErrNoClientIP is returned for a request that RequireClientIP refuses: its default key, c.IP(), is not one IP
// address. The app's ErrorHandler answers it, by default with a plain 403 Forbidden, as it answers a request that
// ipfilter refuses. An ErrorHandler of your own can tell it apart with errors.Is.
var ErrNoClientIP = fiber.NewError(fiber.StatusForbidden)

// keyCheck tells whether the default key of a request is one IP address. c.IP() is anything else only when the app
// reads it from a trusted proxy's ProxyHeader without EnableIPValidation, so keyCheck tests the key for such an app
// alone and remembers what the settings of the app it last served say.
type keyCheck struct {
	mode   atomic.Pointer[appMode]
	warned atomic.Bool // whether warn has logged its warning
}

// appMode is whether app's settings can make c.IP() the raw ProxyHeader.
type appMode struct {
	app *fiber.App
	raw bool
}

// oneIP reports whether key, the c.IP() of c, is one IP address.
func (k *keyCheck) oneIP(c fiber.Ctx, key string) bool {
	app := c.App()
	mode := k.mode.Load()
	if mode == nil || mode.app != app {
		config := app.Config()
		mode = &appMode{app: app, raw: config.TrustProxy && config.ProxyHeader != "" && !config.EnableIPValidation}
		k.mode.Store(mode)
	}
	return !mode.raw || utils.IsIPv4(key) || utils.IsIPv6(key)
}

// warn logs, once for the limiter, that a default key was not one IP address. It leaves the key out: the client
// wrote it.
func (k *keyCheck) warn() {
	if k.warned.Load() || !k.warned.CompareAndSwap(false, true) {
		return
	}
	log.Warn("limiter: c.IP(), the default key, is not one IP address: the app reads it from ProxyHeader without " +
		"EnableIPValidation, so a client gets a new bucket with every value it sends; set EnableIPValidation when " +
		"ProxyHeader is a chain such as X-Forwarded-For, or set a KeyGenerator, and set RequireClientIP to refuse " +
		"such requests")
}
