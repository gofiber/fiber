package limiter

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/loggertest"
	"github.com/gofiber/fiber/v3/internal/storagetest"
)

// rawProxied is the config of an app that takes c.IP() from X-Forwarded-For as its trusted proxy, the in-memory
// peer (0.0.0.0), sent it: without EnableIPValidation the limiter's default key is that header, chain and all.
var rawProxied = fiber.Config{
	TrustProxy:       true,
	ProxyHeader:      fiber.HeaderXForwardedFor,
	TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}},
}

// keyCheckApp returns an app built from a copy of config that answers GET / with 200 behind limiter, and a refusal
// for ErrNoClientIP with 403 and "no client ip".
func keyCheckApp(config *fiber.Config, limiter fiber.Handler) *fiber.App {
	appConfig := *config
	appConfig.ErrorHandler = func(c fiber.Ctx, err error) error {
		if errors.Is(err, ErrNoClientIP) {
			return c.Status(fiber.StatusForbidden).SendString("no client ip")
		}
		return fiber.DefaultErrorHandler(c, err)
	}
	app := fiber.New(appConfig)
	app.Use(limiter)
	app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	return app
}

// forwardedFor returns a GET / whose X-Forwarded-For is value, or that has none when value is empty.
func forwardedFor(value string) *http.Request {
	return apptest.Req(fiber.MethodGet, "/", apptest.WithHeaderIf(fiber.HeaderXForwardedFor, value))
}

// servePeer serves a GET / from peer to handler, with X-Forwarded-For set to header unless that is empty, and
// returns the status of the answer. It is for a peer app.Test cannot be: one with an address of its own.
func servePeer(handler fasthttp.RequestHandler, peer net.Addr, header string) int {
	var req fasthttp.Request
	req.SetRequestURI("http://example.com/")
	if header != "" {
		req.Header.Set(fiber.HeaderXForwardedFor, header)
	}
	fctx := &fasthttp.RequestCtx{}
	fctx.Init(&req, peer, nil)
	handler(fctx)
	return fctx.Response.StatusCode()
}

// Test_Limiter_RequireClientIP pins that RequireClientIP refuses a request whose default key is not one IP address
// before it is counted, and limits a request whose key is one address as before.
func Test_Limiter_RequireClientIP(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			cfg := limiterTestStrategy(t, strategy.handler, &Config{Max: 1, Storage: storagetest.New(), RequireClientIP: true})
			storage, ok := cfg.Storage.(interface {
				Calls(op string) []storagetest.Call
			})
			require.True(t, ok)
			calls := func() int {
				n := 0
				for _, op := range []string{storagetest.OpGet, storagetest.OpSet, storagetest.OpDelete, storagetest.OpIncrement} {
					n += len(storage.Calls(op))
				}
				return n
			}
			app := keyCheckApp(&rawProxied, New(cfg))

			// A header that names one address is the client's key, limited as ever.
			apptest.Expect(t, app, forwardedFor("203.0.113.7"), fiber.StatusOK)
			apptest.Expect(t, app, forwardedFor("203.0.113.7"), fiber.StatusTooManyRequests)

			counted := calls()
			for _, value := range []string{"junk, 203.0.113.7", "203.0.113.7, 198.51.100.1", "unknown", "203.0.113.7:51234", "fe80::1%eth0", ""} {
				resp := apptest.ExpectBody(t, app, forwardedFor(value), fiber.StatusForbidden, "no client ip")
				require.Empty(t, resp.Header.Get("X-RateLimit-Limit"), "%q: a refused request was not counted", value)
				require.Empty(t, resp.Header.Get(fiber.HeaderRetryAfter), "%q: waiting does not help", value)
			}
			require.Equal(t, counted, calls(), "a refused request reaches no storage")

			for _, value := range []string{"2001:db8::1", "::ffff:203.0.113.9"} {
				apptest.Expect(t, app, forwardedFor(value), fiber.StatusOK)
			}
		})
	}
}

// Test_Limiter_RequireClientIP_Rules pins when the check applies: with the option, for the default KeyGenerator,
// after Next and MaxFunc have had their say, and by what the app's own settings make of c.IP().
func Test_Limiter_RequireClientIP_Rules(t *testing.T) {
	t.Parallel()
	validated := rawProxied
	validated.EnableIPValidation = true
	defaults := ConfigDefault
	defaults.RequireClientIP = true
	const (
		ok      = fiber.StatusOK
		limited = fiber.StatusTooManyRequests
		refused = fiber.StatusForbidden
	)
	for _, tc := range []struct {
		appConfig fiber.Config
		name      string
		want      []int
		config    Config
	}{
		// Without the option nothing is refused: every value the client sends opens a bucket of its own.
		{name: "option off", appConfig: rawProxied, config: Config{Max: 2}, want: []int{ok, ok, ok, ok, ok, ok}},
		{name: "option on", appConfig: rawProxied, config: Config{Max: 2, RequireClientIP: true}, want: []int{refused, refused, refused}},
		{name: "ConfigDefault with the option", appConfig: rawProxied, config: defaults, want: []int{refused}},
		// With EnableIPValidation c.IP() is the client the chain names, which is limited.
		{name: "validated chain", appConfig: validated, config: Config{Max: 2, RequireClientIP: true}, want: []int{ok, ok, limited, limited}},
		{name: "no ProxyHeader", config: Config{Max: 2, RequireClientIP: true}, want: []int{ok, ok, limited}},
		// A key the app generates is the app's own.
		{name: "custom KeyGenerator", appConfig: rawProxied, config: Config{Max: 100, RequireClientIP: true, KeyGenerator: func(c fiber.Ctx) string { return c.IP() }}, want: []int{ok, ok}},
		{name: "Next skips the limiter", appConfig: rawProxied, config: Config{RequireClientIP: true, Next: func(fiber.Ctx) bool { return true }}, want: []int{ok}},
		{name: "a zero MaxFunc skips the limiter", appConfig: rawProxied, config: Config{RequireClientIP: true, MaxFunc: func(fiber.Ctx) int { return 0 }}, want: []int{ok}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := keyCheckApp(&tc.appConfig, New(tc.config))
			got := make([]int, 0, len(tc.want))
			for i := range tc.want {
				got = append(got, apptest.Do(t, app, forwardedFor(fmt.Sprintf("junk%d, 203.0.113.7", i))).StatusCode)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// Test_Limiter_RequireClientIP_StrategyNew pins that a config handed straight to a strategy's New is checked too.
func Test_Limiter_RequireClientIP_StrategyNew(t *testing.T) {
	t.Parallel()
	for _, strategy := range lifecycleStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			app := keyCheckApp(&rawProxied, strategy.handler.New(&Config{RequireClientIP: true}))
			apptest.Expect(t, app, forwardedFor("junk, 203.0.113.7"), fiber.StatusForbidden)
			apptest.Expect(t, app, forwardedFor("203.0.113.7"), fiber.StatusOK)
		})
	}
}

// Test_Limiter_RequireClientIP_TwoApps pins that a limiter used by two apps judges each request by the settings of
// the app that serves it.
func Test_Limiter_RequireClientIP_TwoApps(t *testing.T) {
	t.Parallel()
	validated := rawProxied
	validated.EnableIPValidation = true
	limiter := New(Config{Max: 100, RequireClientIP: true})
	raw, walked := keyCheckApp(&rawProxied, limiter), keyCheckApp(&validated, limiter)
	for range 2 {
		apptest.Expect(t, walked, forwardedFor("junk, 203.0.113.7"), fiber.StatusOK)
		apptest.Expect(t, raw, forwardedFor("junk, 203.0.113.7"), fiber.StatusForbidden)
	}
}

// Test_Limiter_RequireClientIP_NoPeerAddress pins that a request whose c.IP() is no address of its peer is refused
// under any settings of the app, and not only when the app reads c.IP() from a ProxyHeader. That is a peer with no
// address, for which c.IP() is empty, one with a malformed address, which c.IP() writes as ? and its bytes or, when
// it has no bytes, as <nil>, and one on neither TCP nor UDP, such as a Unix socket, for which c.IP() is 0.0.0.0.
func Test_Limiter_RequireClientIP_NoPeerAddress(t *testing.T) {
	t.Parallel()
	const (
		ok      = fiber.StatusOK
		refused = fiber.StatusForbidden
	)
	socket := &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}
	// behindSocket trusts the proxy on the Unix socket and reads the client from its X-Forwarded-For.
	behindSocket := fiber.Config{
		TrustProxy: true, ProxyHeader: fiber.HeaderXForwardedFor, EnableIPValidation: true,
		TrustProxyConfig: fiber.TrustProxyConfig{UnixSocket: true},
	}
	proxy := &net.TCPAddr{IP: net.IPv4(10, 0, 0, 1)}
	// behindProxy trusts the proxy at 10.0.0.1 and reads the client from its X-Forwarded-For.
	behindProxy := fiber.Config{
		TrustProxy: true, ProxyHeader: fiber.HeaderXForwardedFor, EnableIPValidation: true,
		TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"10.0.0.1"}},
	}
	for _, tc := range []struct {
		config fiber.Config
		peer   net.Addr
		name   string
		header string
		want   int
	}{
		{name: "a peer with no address", peer: &net.TCPAddr{}, want: refused},
		{name: "a peer with a malformed address", peer: &net.TCPAddr{IP: net.IP{1, 2, 3}}, want: refused},
		{name: "a peer with an address of no bytes", peer: &net.TCPAddr{IP: net.IP{}}, want: refused},
		{name: "a peer on a Unix socket", peer: socket, want: refused},
		{name: "a peer of no known transport", peer: &net.IPAddr{IP: net.IPv4(203, 0, 113, 7)}, want: refused},
		{name: "a trusted Unix socket that sent no header", config: behindSocket, peer: socket, want: refused},
		{name: "a trusted Unix socket that names no client", config: behindSocket, peer: socket, header: "junk", want: refused},
		{name: "a trusted Unix socket that names the client", config: behindSocket, peer: socket, header: "203.0.113.7", want: ok},
		{name: "a trusted proxy that names the client with a port", config: behindProxy, peer: proxy, header: "203.0.113.7:51234", want: refused},
		{name: "a trusted proxy that names no client", config: behindProxy, peer: proxy, header: "unknown", want: refused},
		{name: "a trusted proxy that names the client", config: behindProxy, peer: proxy, header: "203.0.113.7", want: ok},
		{name: "a trusted proxy that sent no header", config: behindProxy, peer: proxy, want: ok},
		{name: "a peer whose address is 0.0.0.0", peer: &net.TCPAddr{IP: net.IPv4zero}, want: ok},
		{name: "a peer on UDP whose address is 0.0.0.0", peer: &net.UDPAddr{IP: net.IPv4zero}, want: ok},
		{name: "a peer with an IPv6 address", peer: &net.TCPAddr{IP: net.ParseIP("2001:db8::1")}, want: ok},
		{name: "a peer with an address", peer: &net.TCPAddr{IP: net.IPv4(203, 0, 113, 7)}, want: ok},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			handler := keyCheckApp(&tc.config, New(Config{Max: 100, RequireClientIP: true})).Handler()
			require.Equal(t, tc.want, servePeer(handler, tc.peer, tc.header))
		})
	}
}

// Test_Limiter_DefaultKey_Network pins whom the default key takes for one client: an IPv4 address however it is
// written, and the /64 of an IPv6 address, all of which is one customer's to send from. What is not an address, as the
// chain an app without EnableIPValidation takes for one, is the key as it is. The second request is limited if it
// counts for the client of the first.
func Test_Limiter_DefaultKey_Network(t *testing.T) {
	t.Parallel()
	validated := rawProxied
	validated.EnableIPValidation = true
	const (
		same  = fiber.StatusTooManyRequests
		other = fiber.StatusOK
	)
	for _, tc := range []struct {
		name          string
		first, second string
		want          int
		raw           bool
	}{
		{name: "an IPv4 address", first: "203.0.113.7", second: "203.0.113.7", want: same},
		{name: "another IPv4 address", first: "203.0.113.7", second: "203.0.113.8", want: other},
		{name: "another address of an IPv6 /64", first: "2001:db8:1:2::1", second: "2001:db8:1:2:ffff:ffff:ffff:ffff", want: same},
		{name: "another spelling of an IPv6 address", first: "2001:db8:1:2::1", second: "2001:0DB8:1:2:0:0:0:1", want: same},
		{name: "another IPv6 /64", first: "2001:db8:1:2::1", second: "2001:db8:1:3::1", want: other},
		{name: "an IPv4-mapped spelling", first: "203.0.113.7", second: "::ffff:203.0.113.7", want: same},
		{name: "another IPv4-mapped address", first: "::ffff:203.0.113.7", second: "::ffff:203.0.113.8", want: other},
		{name: "an IPv4 address behind NAT64", first: "64:ff9b::203.0.113.7", second: "203.0.113.7", want: same},
		{name: "another IPv4 address behind NAT64", first: "64:ff9b::203.0.113.7", second: "64:ff9b::203.0.113.8", want: other},
		{name: "a chain", raw: true, first: "2001:db8:1:2::1, 192.0.2.1", second: "2001:db8:1:2::1, 192.0.2.1", want: same},
		{name: "another chain", raw: true, first: "2001:db8:1:2::1, 192.0.2.1", second: "2001:db8:1:2::2, 192.0.2.1", want: other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			appConfig := &validated
			if tc.raw {
				appConfig = &rawProxied
			}
			app := keyCheckApp(appConfig, New(Config{Max: 1, RequireClientIP: !tc.raw}))
			apptest.Expect(t, app, forwardedFor(tc.first), fiber.StatusOK)
			apptest.Expect(t, app, forwardedFor(tc.second), tc.want)
		})
	}
}

// Test_Limiter_DefaultKey_NetworkOfPeer pins that a client that connects from one address after another of its IPv6
// /64 is limited by every strategy, and that a KeyGenerator of the app's own decides what is one client instead.
func Test_Limiter_DefaultKey_NetworkOfPeer(t *testing.T) {
	t.Parallel()
	const requests, limit = 50, 5
	admitted := func(limiter fiber.Handler) int {
		handler := keyCheckApp(&fiber.Config{}, limiter).Handler()
		n := 0
		for i := range requests {
			peer := &net.TCPAddr{IP: net.ParseIP(fmt.Sprintf("2001:db8:1:2::%x", i+1))}
			if servePeer(handler, peer, "") == fiber.StatusOK {
				n++
			}
		}
		return n
	}
	for _, strategy := range lifecycleStrategies {
		t.Run(strategy.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, limit, admitted(New(limiterTestStrategy(t, strategy.handler, &Config{Max: limit}))))
		})
	}
	t.Run("an app that builds on the default key", func(t *testing.T) {
		t.Parallel()
		perRoute := func(c fiber.Ctx) string { return ConfigDefault.KeyGenerator(c) + c.Path() }
		require.Equal(t, limit, admitted(New(Config{Max: limit, KeyGenerator: perRoute})))
	})
	t.Run("an app that keys by address", func(t *testing.T) {
		t.Parallel()
		perAddress := func(c fiber.Ctx) string { return c.IP() }
		require.Equal(t, requests, admitted(New(Config{Max: limit, KeyGenerator: perAddress})))
	})
}

// fixedIPCtx is a context whose IP() returns ip, whatever the request says.
type fixedIPCtx struct {
	ip string
	fiber.DefaultCtx
}

func (c *fixedIPCtx) IP() string { return c.ip }

// embeddingCtx is a custom context that overrides nothing.
type embeddingCtx struct {
	fiber.DefaultCtx
}

// customCtxApp returns an app of newCtx's contexts, with settings that make c.IP() the peer's address, that answers
// GET / with 200 behind limiter.
func customCtxApp(newCtx func(app *fiber.App) fiber.CustomCtx, limiter fiber.Handler) *fiber.App {
	app := fiber.NewWithCustomCtx(newCtx)
	app.Use(limiter)
	app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	return app
}

// withIP returns the constructor of a fixedIPCtx whose IP() returns ip.
func withIP(ip string) func(app *fiber.App) fiber.CustomCtx {
	return func(app *fiber.App) fiber.CustomCtx {
		return &fixedIPCtx{DefaultCtx: *fiber.NewDefaultCtx(app), ip: ip}
	}
}

// Test_Limiter_RequireClientIP_CustomCtx pins that the default key of a custom context, whose IP() can return
// anything, is checked whatever the app's settings are.
func Test_Limiter_RequireClientIP_CustomCtx(t *testing.T) {
	t.Parallel()
	const (
		ok      = fiber.StatusOK
		limited = fiber.StatusTooManyRequests
		refused = fiber.StatusForbidden
	)
	for _, tc := range []struct {
		newCtx func(app *fiber.App) fiber.CustomCtx
		name   string
		want   []int
	}{
		{name: "an IP() that returns a chain", newCtx: withIP("junk, 203.0.113.7"), want: []int{refused, refused}},
		{name: "an IP() that returns nothing", newCtx: withIP(""), want: []int{refused}},
		{name: "an IP() that returns one address", newCtx: withIP("2001:db8::1"), want: []int{ok, limited}},
		{name: "a context that overrides nothing", want: []int{ok, limited}, newCtx: func(app *fiber.App) fiber.CustomCtx {
			return &embeddingCtx{DefaultCtx: *fiber.NewDefaultCtx(app)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := customCtxApp(tc.newCtx, New(Config{Max: 1, RequireClientIP: true}))
			got := make([]int, 0, len(tc.want))
			for range tc.want {
				got = append(got, apptest.Do(t, app, "/").StatusCode)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// Test_Limiter_ErrNoClientIP pins that the app's default ErrorHandler answers a refusal as it answers ipfilter's, with
// a plain 403 Forbidden.
func Test_Limiter_ErrNoClientIP(t *testing.T) {
	t.Parallel()
	app := fiber.New(rawProxied)
	app.Use(New(Config{RequireClientIP: true}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	apptest.ExpectBody(t, app, forwardedFor("junk, 203.0.113.7"), fiber.StatusForbidden, "Forbidden")
}

// Test_Limiter_WarnsOnceWhenKeyIsNotOneIP pins that a limiter logs one warning the first time its default key is
// not one IP address, another the first time it is empty, and none for a key that is one address or a key the app
// generates. It runs serially because it captures the package-global logger.
// conventions:ignore parallel: replaces the package-global logger output and context format
func Test_Limiter_WarnsOnceWhenKeyIsNotOneIP(t *testing.T) {
	logged := loggertest.CaptureContextLog(t, "")
	warnings := func() int { return strings.Count(logged.String(), "limiter:") }
	validated := rawProxied
	validated.EnableIPValidation = true

	for _, quiet := range []struct {
		appConfig fiber.Config
		name      string
		header    string
		config    Config
	}{
		{name: "a header that names one address", appConfig: rawProxied, config: Config{Max: 100}, header: "203.0.113.7"},
		{name: "a validated chain", appConfig: validated, config: Config{Max: 100}, header: "junk, 203.0.113.7"},
		{name: "no ProxyHeader", config: Config{Max: 100}, header: "junk, 203.0.113.7"},
		{name: "a custom KeyGenerator", appConfig: rawProxied, config: Config{Max: 100, KeyGenerator: func(c fiber.Ctx) string { return c.IP() }}, header: "junk, 203.0.113.7"},
		{name: "Next skips the limiter", appConfig: rawProxied, config: Config{Next: func(fiber.Ctx) bool { return true }}, header: "junk, 203.0.113.7"},
	} {
		app := keyCheckApp(&quiet.appConfig, New(quiet.config))
		for range 2 {
			apptest.Expect(t, app, forwardedFor(quiet.header), fiber.StatusOK)
		}
		require.Zero(t, warnings(), quiet.name)
	}

	// A trusted proxy that sends no ProxyHeader, as for a health check of its own, leaves c.IP() empty. That is no
	// client varying a chain, so it has a warning of its own.
	app := keyCheckApp(&rawProxied, New(Config{Max: 100}))
	for range 2 {
		apptest.Expect(t, app, forwardedFor(""), fiber.StatusOK)
	}
	require.Equal(t, 1, warnings(), "one warning for an empty key")
	require.Contains(t, logged.String(), "is empty")
	require.Contains(t, logged.String(), "RequireClientIP")
	require.NotContains(t, logged.String(), "EnableIPValidation", "an empty key is no chain")

	// ...and does not hide a chain, which warns once too.
	for range 3 {
		apptest.Expect(t, app, forwardedFor("junk7, 203.0.113.7"), fiber.StatusOK)
	}
	require.Equal(t, 2, warnings(), "one warning per cause, however many requests")
	require.Contains(t, logged.String(), "EnableIPValidation")
	require.NotContains(t, logged.String(), "junk7", "the client's header is not logged")
	require.NotContains(t, logged.String(), "203.0.113.7", "the client's header is not logged")

	refusing := keyCheckApp(&rawProxied, New(Config{RequireClientIP: true}))
	for range 2 {
		apptest.Expect(t, refusing, forwardedFor("junk, 203.0.113.7"), fiber.StatusForbidden)
		apptest.Expect(t, refusing, forwardedFor(""), fiber.StatusForbidden)
	}
	require.Equal(t, 4, warnings(), "each limiter warns for itself, also when it refuses")

	// A custom context's IP() is warned about under any settings.
	custom := customCtxApp(withIP("junk, 203.0.113.7"), New(Config{Max: 100}))
	for range 2 {
		apptest.Expect(t, custom, "/", fiber.StatusOK)
	}
	require.Equal(t, 5, warnings())
	require.Contains(t, logged.String(), "overrides IP()")

	// Requests that arrive together warn once between them.
	handler := keyCheckApp(&rawProxied, New(Config{Max: 1000})).Handler()
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() { servePeer(handler, &net.TCPAddr{IP: net.IPv4zero, Port: 1234}, "junk, 203.0.113.7") })
	}
	wg.Wait()
	require.Equal(t, 6, warnings())
}

// Test_Limiter_WarningTellsAClientsValueFromThePeers pins which of the two warnings a key that names no address gets.
// A ProxyHeader a client wrote, or what a custom IP() returns, can start like the ? and < that c.IP() writes for a
// malformed peer address, and the client gets a new bucket with each such value, so that is warned about as a chain
// is. It runs serially because it captures the package-global logger.
// conventions:ignore parallel: replaces the package-global logger output and context format
func Test_Limiter_WarningTellsAClientsValueFromThePeers(t *testing.T) {
	logged := loggertest.CaptureContextLog(t, "")
	const (
		chain    = "a client can get a new bucket"
		empty    = "share a bucket"
		fellBack = "falls back to the proxy"
	)
	proxy := &net.TCPAddr{IP: net.IPv4zero, Port: 1234}
	validated := fiber.Config{
		TrustProxy: true, ProxyHeader: fiber.HeaderXForwardedFor, EnableIPValidation: true,
		TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"10.0.0.1"}, UnixSocket: true},
	}
	trusting := rawProxied
	trusting.TrustProxyConfig = fiber.TrustProxyConfig{Loopback: true, Private: true, LinkLocal: true, UnixSocket: true}
	socketProxied := rawProxied
	socketProxied.TrustProxyConfig = fiber.TrustProxyConfig{UnixSocket: true}
	for _, tc := range []struct {
		peer   net.Addr
		app    *fiber.App
		name   string
		header string
		want   string
	}{
		{name: "a header that starts with <", app: keyCheckApp(&rawProxied, New(Config{Max: 100})), peer: proxy, header: "<a, 203.0.113.7", want: chain},
		{name: "a header that starts with ?", app: keyCheckApp(&rawProxied, New(Config{Max: 100})), peer: proxy, header: "?b", want: chain},
		{name: "a header that reads <nil>", app: keyCheckApp(&rawProxied, New(Config{Max: 100})), peer: proxy, header: "<nil>", want: chain},
		{name: "a custom IP() that starts with <", app: customCtxApp(withIP("<a>"), New(Config{Max: 100})), peer: proxy, want: chain},
		{name: "a malformed peer address", app: keyCheckApp(&fiber.Config{}, New(Config{Max: 100})), peer: &net.TCPAddr{IP: net.IP{1, 2, 3}}, want: empty},
		{name: "a peer address of no bytes", app: keyCheckApp(&fiber.Config{}, New(Config{Max: 100})), peer: &net.TCPAddr{IP: net.IP{}}, want: empty},
		{name: "a malformed peer address, raw ProxyHeader", app: keyCheckApp(&rawProxied, New(Config{Max: 100})), peer: &net.TCPAddr{IP: net.IP{1, 2, 3}}, header: "203.0.113.7", want: empty},
		{name: "a malformed peer address, every kind of proxy trusted", app: keyCheckApp(&trusting, New(Config{Max: 100})), peer: &net.TCPAddr{IP: net.IP{127, 0, 0}}, header: "203.0.113.7", want: empty},
		{name: "a custom IP() that starts with <, malformed peer address", app: customCtxApp(withIP("<a>"), New(Config{Max: 100})), peer: &net.TCPAddr{IP: net.IP{1, 2, 3}}, want: chain},
		{name: "a malformed peer address on UDP", app: keyCheckApp(&fiber.Config{}, New(Config{Max: 100})), peer: &net.UDPAddr{IP: net.IP{1, 2, 3}}, want: empty},
		{name: "a header that reads <nil> from a Unix socket", app: keyCheckApp(&socketProxied, New(Config{Max: 100})), peer: &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}, header: "<nil>", want: chain},
		{name: "a peer on a Unix socket", app: keyCheckApp(&fiber.Config{}, New(Config{Max: 100})), peer: &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}, want: empty},
		{name: "a custom IP() that returns 0.0.0.0 on a Unix socket", app: customCtxApp(withIP("0.0.0.0"), New(Config{Max: 100})), peer: &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}, want: empty},
		{name: "no ProxyHeader from the proxy", app: keyCheckApp(&rawProxied, New(Config{Max: 100})), peer: proxy, want: empty},
		{name: "a client with a port from a trusted proxy", app: keyCheckApp(&validated, New(Config{Max: 100})), peer: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 1)}, header: "203.0.113.7:51234", want: fellBack},
		{name: "a client with a port from a trusted Unix socket", app: keyCheckApp(&validated, New(Config{Max: 100})), peer: &net.UnixAddr{Name: "/run/app.sock", Net: "unix"}, header: "203.0.113.7:51234", want: fellBack},
	} {
		before := logged.Len()
		handler := tc.app.Handler()
		for range 2 {
			require.Equal(t, fiber.StatusOK, servePeer(handler, tc.peer, tc.header), tc.name)
		}
		got := logged.String()[before:]
		require.Equal(t, 1, strings.Count(got, "limiter:"), "%s: one warning, got %q", tc.name, got)
		require.Contains(t, got, tc.want, tc.name)
	}
}
