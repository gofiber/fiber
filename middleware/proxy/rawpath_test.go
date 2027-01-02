package proxy

import (
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func Test_Proxy_Do_KeepsEscapedSlashBesideBytesAPathCannotHold(t *testing.T) {
	t.Parallel()
	base := "http://" + echoTarget(t)

	app := fiber.New()
	app.Use("/admin", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusUnauthorized) })
	app.Use("/do", func(c fiber.Ctx) error { return Do(c, base+strings.TrimPrefix(c.Path(), "/do")) })
	app.Use("/timeout", func(c fiber.Ctx) error { return DoTimeout(c, base+strings.TrimPrefix(c.Path(), "/timeout"), 5e9) })
	app.Use("/redirects", func(c fiber.Ctx) error { return DoRedirects(c, base+strings.TrimPrefix(c.Path(), "/redirects"), 3) })

	for _, mount := range []string{"/do", "/timeout", "/redirects"} {
		for _, tc := range []struct{ raw, want string }{
			{`"`, "%22"},
			{"|", "%7C"},
			{"<", "%3C"},
			{"^", "%5E"},
			{"`", "%60"},
			{"{", "%7B"},
			{"}", "%7D"},
			{"\xc3\xa9", "%C3%A9"},
			{"", ""}, // the control: nothing to escape
		} {
			t.Run(mount+"/"+tc.want, func(t *testing.T) {
				t.Parallel()
				resp := rawRequest(t, app, mount+"/pub"+tc.raw+"lic/..%2Fadmin/x", "example.com")
				require.Equal(t, fiber.StatusOK, resp.StatusCode())
				require.Equal(t, "/pub"+tc.want+"lic/..%2Fadmin/x", string(resp.Body()))
			})
		}
	}
}

func Test_Proxy_BalancerForward_KeepsEscapedSlashInTheBasePath(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(BalancerForward([]string{"http://" + echoTarget(t) + `/pre|fix%2Fx`}))
	apptest.ExpectBody(t, app, "/y", fiber.StatusOK, "/pre%7Cfix%2Fx/y")
}

// Test_Proxy_Balancer_EscapesWhatEndsTheTarget pins that the target stays whole if ModifyRequest writes into it what c.Query
// returns: a space would end it in the request line (RFC 9112 Section 3.2).
func Test_Proxy_Balancer_EscapesWhatEndsTheTarget(t *testing.T) {
	t.Parallel()
	addr := echoTarget(t)
	for want, hook := range map[string]func(req *fasthttp.Request, value string){
		"/?q=a%20b:\xfc":    func(req *fasthttp.Request, value string) { req.URI().SetQueryString("q=" + value) },
		"/new?q=a%20b:\xfc": func(req *fasthttp.Request, value string) { req.SetRequestURI("/new?q=" + value) },
		"/a%20b:\xfc":       func(req *fasthttp.Request, value string) { req.SetRequestURI("/" + value) },
		"/?q=a+b%3A%FC&x=1": func(req *fasthttp.Request, value string) {
			req.URI().SetQueryString("q=" + value)
			req.URI().QueryArgs().Set("x", "1") // sent in place of the query, and escaped by fasthttp
		},
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			policy := proxyTestAllowPrivatePolicy()
			app := fiber.New()
			app.Use(Balancer(Config{Servers: []string{addr}, SecurityPolicy: &policy, ModifyRequest: func(c fiber.Ctx) error {
				hook(c.Request(), "a b:\xfc")
				return nil
			}}))
			apptest.ExpectBody(t, app, "/", fiber.StatusOK, want)
		})
	}
}

// Test_Proxy_Do_EncodesASpaceInTheQuery pins that a space in the query of an address, as c.Query returns one, does not end
// the target in the request line (RFC 9112 Section 3.2), nor does one in a Location.
func Test_Proxy_Do_EncodesASpaceInTheQuery(t *testing.T) {
	t.Parallel()
	_, addr := createProxyTestServerIPv4(t, func(c fiber.Ctx) error {
		if c.Query("redirect") != "" {
			c.Set(fiber.HeaderLocation, "/?q=c d")
			return c.SendStatus(fiber.StatusFound)
		}
		return c.SendString(c.OriginalURL())
	})
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		return DoRedirects(c, "http://"+addr+"/?"+c.Query("name")+"="+c.Query("q"), 1)
	})
	apptest.ExpectBody(t, app, "/?name=q&q=a%20b", fiber.StatusOK, "/?q=a%20b")
	apptest.ExpectBody(t, app, "/?name=redirect&q=a%20b", fiber.StatusOK, "/?q=c%20d")
}
