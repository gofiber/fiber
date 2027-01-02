package openapi

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/combine"
	"github.com/gofiber/fiber/v3/middleware/compress"
	"github.com/gofiber/fiber/v3/middleware/etag"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// answeredWith is the documented response for a body of a media type. schema is nil if the body has none.
func answeredWith(description, mediaType string, schema map[string]any) map[string]any {
	entry := map[string]any{}
	if schema != nil {
		entry["schema"] = schema
	}
	return map[string]any{"description": description, "content": map[string]any{mediaType: entry}}
}

// stubViews renders every template as a paragraph.
type stubViews struct{}

func (stubViews) Load() error { return nil }

func (stubViews) Render(w io.Writer, _ string, _ any, _ ...string) error {
	_, err := io.WriteString(w, "<p>hi</p>")
	return err //nolint:wrapcheck // the writer's own error
}

// Test_OpenAPI_LearnEveryResponse pins what each way to answer documents. The expected responses are all that GET /x
// has after it was requested, so no placeholder may be left next to them.
func Test_OpenAPI_LearnEveryResponse(t *testing.T) {
	t.Parallel()
	text, user := fiber.MIMETextPlain, componentRef("learnUser")
	files := fstest.MapFS{"a.png": {Data: []byte("\x89PNG\r\n")}}
	location := map[string]any{"Location": map[string]any{
		"description": "The URL the client is redirected to", "schema": map[string]any{"type": "string", "format": "uri-reference"},
	}}
	for _, tc := range []struct {
		handler fiber.Handler
		want    map[string]any
		name    string
	}{
		{name: "a status", handler: func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNotFound) }, want: map[string]any{
			"200": answeredWith("OK", fiber.MIMEApplicationJSON, nil), // no success has been seen yet
			"404": answeredWith("Not Found", text, stringSchema),
		}},
		{name: "no content", handler: func(c fiber.Ctx) error { return c.NoContent() }, want: map[string]any{"204": map[string]any{"description": "No Content"}}},
		{name: "a status without a body", handler: func(c fiber.Ctx) error { c.Status(fiber.StatusCreated); return nil }, want: map[string]any{"201": map[string]any{"description": "Created"}}},
		{name: "text", handler: func(c fiber.Ctx) error { return c.SendString("hi") }, want: map[string]any{"200": answeredWith("OK", text, stringSchema)}},
		{name: "a template", handler: func(c fiber.Ctx) error { return c.Render("x", nil) }, want: map[string]any{"200": answeredWith("OK", fiber.MIMETextHTML, stringSchema)}},
		{name: "a file", handler: func(c fiber.Ctx) error { return c.SendFile("a.png", fiber.SendFile{FS: files}) }, want: map[string]any{
			"200": answeredWith("OK", "image/png", map[string]any{"type": "string", "format": "binary"}),
		}},
		{name: "a stream", handler: func(c fiber.Ctx) error {
			c.Set(fiber.HeaderContentType, "text/event-stream")
			return c.SendStreamWriter(func(w *bufio.Writer) { _, _ = w.WriteString("data: 1\n\n") }) //nolint:errcheck // the test reads the answer
		}, want: map[string]any{"200": answeredWith("OK", "text/event-stream", stringSchema)}},
		{name: "JSON that was not encoded by fiber", handler: func(c fiber.Ctx) error { return c.Type("json").SendString(`{"a":1}`) }, want: map[string]any{
			"200": answeredWith("OK", fiber.MIMEApplicationJSON, nil),
		}},
		{name: "a redirect", handler: func(c fiber.Ctx) error { return c.Redirect().To("/y") }, want: map[string]any{
			"303": map[string]any{"description": "See Other", "headers": location},
		}},
		{name: "the default error handler, without the message", handler: func(fiber.Ctx) error { return fiber.NewError(fiber.StatusConflict, "john is taken") }, want: map[string]any{
			"200": answeredWith("OK", fiber.MIMEApplicationJSON, nil),
			"409": answeredWith("Conflict", text, stringSchema),
		}},
		{name: "a status set after the value", handler: func(c fiber.Ctx) error {
			err := c.JSON(learnUser{})
			c.Status(fiber.StatusCreated)
			return err
		}, want: map[string]any{"201": answeredWith("Created", fiber.MIMEApplicationJSON, user)}},
		{name: "an error after the value, which is not sent", handler: func(c fiber.Ctx) error {
			if err := c.JSON(learnUser{}); err != nil {
				return err
			}
			return fiber.ErrTeapot
		}, want: map[string]any{
			"200": answeredWith("OK", fiber.MIMEApplicationJSON, nil),
			"418": answeredWith("I'm a teapot", text, stringSchema),
		}},
		{name: "text after the value, which is not sent", handler: func(c fiber.Ctx) error {
			if err := c.JSON(learnUser{}); err != nil {
				return err
			}
			c.Set(fiber.HeaderContentType, fiber.MIMETextPlain)
			return c.SendString("hi")
		}, want: map[string]any{"200": answeredWith("OK", text, stringSchema)}},
		{name: "another body after the value, under its media type", handler: func(c fiber.Ctx) error {
			if err := c.JSON(learnUser{}); err != nil {
				return err
			}
			return c.SendString(`{"a":1}`)
		}, want: map[string]any{"200": answeredWith("OK", fiber.MIMEApplicationJSON, nil)}},
		{name: "a content type that is none", handler: func(c fiber.Ctx) error { return c.JSON(learnUser{}, "json") }, want: map[string]any{"200": answeredWith("OK", "*/*", nil)}},
		{name: "a content type that holds an ID", handler: func(c fiber.Ctx) error {
			return c.JSON(learnUser{}, "application/7f3c2a90-1111-2222-3333-444455556666")
		}, want: map[string]any{"200": answeredWith("OK", "*/*", nil)}},
		{name: "a body without a content type", handler: func(c fiber.Ctx) error {
			c.Response().Header.SetNoDefaultContentType(true)
			return c.SendString("hi")
		}, want: map[string]any{"200": answeredWith("OK", "*/*", nil)}},
		{name: "sent by c.End ahead of an error", handler: func(c fiber.Ctx) error {
			return errors.Join(c.Status(fiber.StatusAccepted).JSON(learnUser{}), c.End(), fiber.ErrConflict)
		}, want: map[string]any{"202": answeredWith("Accepted", fiber.MIMEApplicationJSON, user)}},
		{name: "a stream sent by c.End", handler: func(c fiber.Ctx) error {
			c.Set(fiber.HeaderContentType, "text/csv")
			return errors.Join(c.Status(fiber.StatusAccepted).SendStream(strings.NewReader("a,b")), c.End())
		}, want: map[string]any{"202": answeredWith("Accepted", "text/csv", stringSchema)}},
		{name: "server-sent events", handler: sse.New(sse.Config{Handler: func(_ fiber.Ctx, stream *sse.Stream) error { return stream.Event(sse.Event{Data: "1"}) }}), want: map[string]any{
			"200": answeredWith("OK", "text/event-stream", stringSchema),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{Views: stubViews{}})
			Learn(app)
			app.Get("/x", tc.handler)
			app.Use(New())
			for range 2 { // a second request adds nothing
				apptest.Do(t, app, apptest.Req(fiber.MethodGet, "/x"))
			}
			require.Equal(t, uint64(1), learnedRevision(app), "one response, learned once")
			spec := mountedSpec(t, app)
			require.Equal(t, tc.want, chainResponses(t, modelOperation(t, spec, "/x", "get")))
			document, err := json.Marshal(spec)
			require.NoError(t, err)
			require.NotContains(t, string(document), "john", "a message can hold a value")
		})
	}
}

// Test_OpenAPI_LearnSkipsResponses pins which responses are not documented on any route.
func Test_OpenAPI_LearnSkipsResponses(t *testing.T) {
	t.Parallel()
	hangs := make(chan struct{})
	t.Cleanup(func() { close(hangs) })
	for _, tc := range []struct {
		register func(app *fiber.App)
		name     string
		method   string // GET when empty
		target   string // /x when empty
	}{
		{name: "to a request no route matched", target: "/api/nope", register: func(app *fiber.App) {
			app.Use("/api", passThrough)
			app.Get("/api/x", listUsers)
		}},
		{name: "to a request no route matched, not even a Use route", target: "/nope", register: func(app *fiber.App) { app.Get("/x", listUsers) }},
		{name: "to a request that was moved to a route in front", target: "/old", register: func(app *fiber.App) {
			app.Get("/news", listUsers)
			app.Get("/newest", listUsers)
			app.Get("/new", listUsers)
			app.Post("/other", listUsers)
			app.Use(func(c fiber.Ctx) error { c.Path("/new"); return c.Next() })
		}},
		{name: "a refusal of a request no route matched", target: "/api/nope", register: func(app *fiber.App) {
			app.Use("/api", func(fiber.Ctx) error { return fiber.ErrUnauthorized })
			app.Get("/api/x", listUsers)
		}},
		{name: "of a Use handler that serves its own path", register: func(app *fiber.App) { app.Use("/x", func(c fiber.Ctx) error { return c.SendString("x") }) }},
		{name: "to a request for another method", method: fiber.MethodPost, register: func(app *fiber.App) { app.Get("/x", listUsers) }},
		{name: "to a host the route does not serve", register: func(app *fiber.App) { app.Domain("api.example.com").Get("/x", listUsers) }},
		{name: "of an automatic HEAD route", method: fiber.MethodHead, register: func(app *fiber.App) { app.Get("/x", createLearnUser) }},
		{name: "with a status that is none", register: func(app *fiber.App) { app.Get("/x", func(c fiber.Ctx) error { return c.Status(700).SendString("x") }) }},
		{name: "of a dropped connection", register: func(app *fiber.App) { app.Get("/x", func(c fiber.Ctx) error { return c.Drop() }) }},
		{name: "of a handler that answers with a timeout of fasthttp", register: func(app *fiber.App) {
			app.Get("/x", func(c fiber.Ctx) error {
				c.RequestCtx().TimeoutErrorWithCode("too slow", fiber.StatusServiceUnavailable)
				return nil
			})
		}},
		{name: "of a Use handler that serves files or pages of its own in front of the route", register: func(app *fiber.App) {
			app.Use(func(c fiber.Ctx) error { return c.JSON(learnOther{}) })
			app.Get("/:slug", listUsers)
		}},
		{name: "of the document in front of the route", target: "/openapi.json", register: func(app *fiber.App) { app.Use(New()); app.Get("/:slug", listUsers) }},
		{name: "of the documentation page in front of the route", target: "/swagger", register: func(app *fiber.App) { app.Use(New()); app.Get("/:slug", listUsers) }},
		{name: "of a handler that ran out of time", register: func(app *fiber.App) {
			app.Get("/x", timeout.New(func(c fiber.Ctx) error {
				<-hangs // if it returned at its deadline, it could still win over the timeout
				return c.JSON(learnUser{})
			}, timeout.Config{Timeout: time.Millisecond}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{ErrorHandler: learnErrorHandler})
			Learn(app)
			tc.register(app)
			resp, err := app.Test(apptest.Req(cmp.Or(tc.method, fiber.MethodGet), cmp.Or(tc.target, "/x")))
			if err == nil { // a dropped connection answers nothing
				apptest.Body(t, resp)
			}
			require.Zero(t, learnedRevision(app))
		})
	}
}

// Test_OpenAPI_LearnRefusals pins that the answer of a Use handler that refuses a request is documented on the route
// the request was for, and on no other. The one here lets /login through.
func Test_OpenAPI_LearnRefusals(t *testing.T) {
	t.Parallel()
	for name, newApp := range map[string]func(config ...fiber.Config) *fiber.App{"default context": fiber.New, "custom context": learnCustomCtxApp} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := newApp()
			Learn(app)
			app.Use(func(c fiber.Ctx) error {
				if c.Path() == "/login" || c.Get(fiber.HeaderAuthorization) != "" || c.Path() == "/openapi.json" {
					return c.Next()
				}
				return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "sign in first"})
			})
			app.Post("/login", createLearnUser)
			app.Get("/orders/:id", createLearnUser)
			app.Get("/users", createLearnUser)
			app.Use(New())
			apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/login"), fiber.StatusCreated)
			apptest.Expect(t, app, "/orders/7", fiber.StatusUnauthorized)
			apptest.Expect(t, app, "/nope", fiber.StatusUnauthorized)
			spec := mountedSpec(t, app)
			require.Equal(t, learnedError(), contentSchema(t, rfResp(t, spec, "/orders/{id}", "get", "401")))
			require.Contains(t, chainResponses(t, modelOperation(t, spec, "/orders/{id}", "get")), "200", "what a success is has not been seen")
			require.ElementsMatch(t, []string{"201"}, rfKeys(chainResponses(t, modelOperation(t, spec, "/login", "post"))))
			require.ElementsMatch(t, []string{"200"}, rfKeys(chainResponses(t, modelOperation(t, spec, "/users", "get"))), "not refused yet")
		})
	}
}

// learnCustomCtx is a custom context like the ones applications use to add methods.
type learnCustomCtx struct{ fiber.DefaultCtx }

func learnCustomCtxApp(config ...fiber.Config) *fiber.App {
	return fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx { return &learnCustomCtx{DefaultCtx: *fiber.NewDefaultCtx(app)} }, config...)
}

// Test_OpenAPI_LearnFillsIn pins that a declared response keeps what it says, and gets the rest from what the route
// answered.
func Test_OpenAPI_LearnFillsIn(t *testing.T) {
	t.Parallel()
	user, taken := componentRef("learnUser"), fiber.NewError(fiber.StatusConflict, "The name is taken")
	other := map[string]any{"type": "object", "x-other": true}
	marker := func(c fiber.Ctx) error { return c.Next() }
	for _, tc := range []struct {
		want    map[string]any
		declare func(doc *RouteDoc)
		name    string
		target  string // /x when empty
		status  string // 201 when empty
		cfg     Config
	}{
		{name: "a description", declare: func(doc *RouteDoc) { doc.Response(fiber.StatusCreated, "Made") }, want: answeredWith("Made", fiber.MIMEApplicationJSON, user)},
		{name: "a media type that was sent", declare: func(doc *RouteDoc) {
			doc.Response(fiber.StatusCreated, "Made", fiber.MIMEApplicationJSONCharsetUTF8)
		}, want: answeredWith("Made", fiber.MIMEApplicationJSONCharsetUTF8, user)},
		{name: "a media type that was not", declare: func(doc *RouteDoc) { doc.Response(fiber.StatusCreated, "Made", fiber.MIMETextPlain) }, want: answeredWith("Made", fiber.MIMETextPlain, nil)},
		{name: "a media type of a content map", declare: func(doc *RouteDoc) {
			doc.ResponseContent(fiber.StatusCreated, "Made", map[string]RouteMediaType{fiber.MIMEApplicationJSON: {}})
		}, want: answeredWith("Made", fiber.MIMEApplicationJSON, user)},
		{name: "not an example", declare: func(doc *RouteDoc) {
			doc.ResponseContent(fiber.StatusCreated, "Made", map[string]RouteMediaType{fiber.MIMEApplicationJSON: {Example: 1}})
		}, want: map[string]any{"description": "Made", "content": map[string]any{fiber.MIMEApplicationJSON: map[string]any{"example": 1.0}}}},
		{name: "not the media type of Produces", declare: func(doc *RouteDoc) {
			doc.Produces("application/vnd.api+json").Response(fiber.StatusCreated, "Made")
		}, want: answeredWith("Made", "application/vnd.api+json", nil)},
		{name: "not the media type of Produces, without a response", declare: func(doc *RouteDoc) { doc.Produces("application/vnd.api+json") }, want: answeredWith("Created", "application/vnd.api+json", nil)},
		{name: "the body of the media type of Produces", declare: func(doc *RouteDoc) { doc.Produces(fiber.MIMEApplicationJSON) }, want: answeredWith("Created", fiber.MIMEApplicationJSON, user)},
		{name: "a description of Defaults", cfg: Config{Defaults: []Defaults{{PathPrefix: "/", Responses: map[int]RouteResponse{fiber.StatusCreated: {Description: "Made"}}}}}, want: answeredWith("Made", fiber.MIMEApplicationJSON, user)},
		{name: "not the media type of Produces under Defaults", declare: func(doc *RouteDoc) { doc.Produces("application/vnd.api+json") }, cfg: Config{
			Defaults: []Defaults{{PathPrefix: "/", Responses: map[int]RouteResponse{fiber.StatusCreated: {Description: "Made"}}}},
		}, want: answeredWith("Made", "application/vnd.api+json", nil)},
		{name: "a description of Config.Middleware", cfg: Config{Middleware: []MiddlewareDoc{{
			Name: "marker", Handler: marker, Responses: map[int]RouteResponse{fiber.StatusCreated: {Description: "Made"}},
		}}}, want: answeredWith("Made", fiber.MIMEApplicationJSON, user)},
		{name: "not a schema", declare: func(doc *RouteDoc) { doc.ResponseWithExample(fiber.StatusCreated, "Made", other, "", nil, nil) }, want: answeredWith("Made", fiber.MIMEApplicationJSON, other)},
		{name: "a declared error", target: "/x?taken=1", status: "409", declare: func(doc *RouteDoc) { doc.ErrorsFrom(taken) }, want: answeredWith("The name is taken", fiber.MIMEApplicationJSON, learnedError())},
		{name: "a declared error status", target: "/x?taken=1", status: "409", declare: func(doc *RouteDoc) { doc.Response(fiber.StatusConflict, "Taken") }, want: answeredWith("Taken", fiber.MIMEApplicationJSON, learnedError())},
		{name: "not with an ErrorSchema", target: "/x?taken=1", status: "409", declare: func(doc *RouteDoc) { doc.ErrorsFrom(taken) }, cfg: Config{ErrorSchema: other}, want: answeredWith("The name is taken", fiber.MIMEApplicationJSON, other)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{ErrorHandler: learnErrorHandler})
			Learn(app)
			route := app.Get("/x", marker, createLearnUser)
			if tc.declare != nil {
				tc.declare(Doc(route))
			}
			app.Use(New(tc.cfg))
			apptest.Do(t, app, apptest.Req(fiber.MethodGet, cmp.Or(tc.target, "/x")))
			require.Equal(t, tc.want, rfResp(t, mountedSpec(t, app), "/x", "get", cmp.Or(tc.status, "201")))
		})
	}
}

// Test_OpenAPI_LearnFillsInNoBody pins that a declared response that was sent with a Location and without a body is
// documented like that.
func Test_OpenAPI_LearnFillsInNoBody(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	Doc(app.Post("/x", func(c fiber.Ctx) error { c.Location("/x/7"); c.Status(fiber.StatusCreated); return nil })).
		Response(fiber.StatusCreated, "Made")
	app.Use(New())
	apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/x"), fiber.StatusCreated)
	made := rfResp(t, mountedSpec(t, app), "/x", "post", "201")
	require.Equal(t, "Made", made["description"])
	require.NotContains(t, made, "content")
	require.Contains(t, chainHeaders(t, made), fiber.HeaderLocation)
}

// Test_OpenAPI_LearnTypedRouteAnswers pins that a typed route keeps what it documents and learns the other statuses:
// its errors, and the 400 that the app's error handler sends for a request that does not bind.
func Test_OpenAPI_LearnTypedRouteAnswers(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: learnErrorHandler})
	Learn(app)
	Typed(app, fiber.MethodPost, "/t", func(_ fiber.Ctx, req *learnUser) (*learnOther, error) {
		if req.Name == "taken" {
			return nil, fiber.ErrConflict
		}
		return &learnOther{}, nil
	})
	app.Use(New())
	apptest.Expect(t, app, rfJSONPost("/t", `{"name":"a"}`), fiber.StatusOK)
	apptest.Expect(t, app, rfJSONPost("/t", `{"name":"taken"}`), fiber.StatusConflict)
	apptest.Expect(t, app, rfJSONPost("/t", `{"name":`), fiber.StatusBadRequest)
	spec := mountedSpec(t, app)
	require.Equal(t, componentRef("learnOther"), contentSchema(t, rfResp(t, spec, "/t", "post", "200")))
	require.Equal(t, learnedError(), contentSchema(t, rfResp(t, spec, "/t", "post", "409")))
	require.Equal(t, learnedError(), contentSchema(t, rfResp(t, spec, "/t", "post", "400")))
}

// Test_OpenAPI_LearnManyMediaTypes pins that a route that serves files of many types is documented with any type.
func Test_OpenAPI_LearnManyMediaTypes(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Get("/files/:type", func(c fiber.Ctx) error {
		if c.Params("type") == "json" {
			return c.JSON(learnUser{})
		}
		c.Set(fiber.HeaderContentType, "image/"+c.Params("type"))
		return c.SendString("x")
	})
	app.Use(New())
	mediaTypes := func() []string {
		content := requireMap(t, rfResp(t, mountedSpec(t, app), "/files/{type}", "get", "200")["content"])
		return slices.Sorted(slices.Values(rfKeys(content)))
	}
	apptest.Expect(t, app, "/files/json", fiber.StatusOK)
	want := []string{fiber.MIMEApplicationJSON}
	for i := range maxMediaTypes {
		apptest.Expect(t, app, fmt.Sprintf("/files/t%d", i), fiber.StatusOK)
		want = append(want, fmt.Sprintf("image/t%d", i))
	}
	require.Equal(t, want, mediaTypes())
	apptest.Expect(t, app, "/files/other", fiber.StatusOK)
	require.Equal(t, []string{"*/*", fiber.MIMEApplicationJSON}, mediaTypes(), "the encoded one keeps its schema")
}

// Test_OpenAPI_LearnUpgrade pins that a WebSocket upgrade documents its 101. If a handler takes over the connection for
// something else, its answer is not known and nothing is documented.
func Test_OpenAPI_LearnUpgrade(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Get("/ws/:status<int>", func(c fiber.Ctx) error {
		c.RequestCtx().Hijack(func(net.Conn) {})
		c.Status(fiber.Params[int](c, "status"))
		return nil
	})
	app.Use(New())
	for _, status := range []string{"200", "101"} {
		if resp, err := app.Test(apptest.Req(fiber.MethodGet, "/ws/"+status)); err == nil { // no response comes over the connection
			apptest.Body(t, resp)
		}
	}
	require.Equal(t, map[string]any{"101": map[string]any{"description": "Switching Protocols"}},
		chainResponses(t, modelOperation(t, mountedSpec(t, app), "/ws/{status}", "get")))
}

// Test_OpenAPI_LearnNotModified pins what a conditional request adds to the documented response.
func Test_OpenAPI_LearnNotModified(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Use(etag.New())
	app.Get("/x", func(c fiber.Ctx) error { return c.JSON(learnUser{}) })
	app.Use(New())
	tag := apptest.Expect(t, app, "/x", fiber.StatusOK).Header.Get(fiber.HeaderETag)
	apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/x", apptest.WithHeader(fiber.HeaderIfNoneMatch, tag)), fiber.StatusNotModified)
	spec := mountedSpec(t, app)
	require.NotContains(t, rfResp(t, spec, "/x", "get", "304"), "content")
	require.Contains(t, chainHeaders(t, rfResp(t, spec, "/x", "get", "304")), fiber.HeaderETag)
	require.Equal(t, componentRef("learnUser"), contentSchema(t, rfResp(t, spec, "/x", "get", "200")))
}

// Test_OpenAPI_LearnNotModifiedAlone pins that a 304 does not count as a success. A client that has the document
// already may be the first one to ask.
func Test_OpenAPI_LearnNotModifiedAlone(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Get("/x", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNotModified) })
	app.Use(New())
	apptest.Expect(t, app, "/x", fiber.StatusNotModified)
	require.ElementsMatch(t, []string{"200", "304"}, rfKeys(chainResponses(t, modelOperation(t, mountedSpec(t, app), "/x", "get"))))
}

// Test_OpenAPI_LearnRefusalsByRedirect pins that a redirect by a Use handler does not count as a success of the route,
// while a redirect by the route itself does.
func Test_OpenAPI_LearnRefusalsByRedirect(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Use("/dashboard", func(c fiber.Ctx) error {
		if c.Get(fiber.HeaderAuthorization) != "" {
			return c.Next()
		}
		return c.Redirect().To("/login")
	})
	app.Get("/dashboard", func(c fiber.Ctx) error { return c.Redirect().To("/dashboard/home") })
	app.Use(New())
	statuses := func() []string {
		return rfKeys(chainResponses(t, modelOperation(t, mountedSpec(t, app), "/dashboard", "get")))
	}
	apptest.Expect(t, app, "/dashboard", fiber.StatusSeeOther)
	require.ElementsMatch(t, []string{"200", "303"}, statuses())
	apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/dashboard", apptest.WithHeader(fiber.HeaderAuthorization, "x")), fiber.StatusSeeOther)
	require.ElementsMatch(t, []string{"303"}, statuses())
}

// Test_OpenAPI_LearnChangedAnswers pins that a value only documents the body it was sent as. A body that a Use handler
// or the app's error handler sends in its place does not get its schema, even under the same media type. It makes no
// difference whether the compress middleware runs, before that or afterwards.
func Test_OpenAPI_LearnChangedAnswers(t *testing.T) {
	t.Parallel()
	user := map[string]any{"schema": componentRef("learnUser")}
	for _, tc := range []struct {
		use    fiber.Handler
		want   map[string]any // what is documented for the media type of the status
		name   string
		media  string // application/json when empty
		status int    // 200 when 0
	}{
		{name: "as it is", use: passThrough, want: user},
		{name: "in an envelope", want: map[string]any{}, use: func(c fiber.Ctx) error {
			err := c.Next()
			c.Response().SetBodyString(`{"data":` + string(c.Response().Body()) + "}")
			return err
		}},
		{name: "as another text of that length", want: map[string]any{}, use: func(c fiber.Ctx) error {
			err := c.Next()
			c.Response().SetBodyString(strings.ToUpper(string(c.Response().Body())))
			return err
		}},
		{name: "written over", want: map[string]any{}, use: func(c fiber.Ctx) error {
			err := c.Next()
			copy(c.Response().Body(), strings.ToUpper(string(c.Response().Body())))
			return err
		}},
		{name: "with something behind it", want: map[string]any{}, use: func(c fiber.Ctx) error {
			err := c.Next()
			c.Response().AppendBodyString("\n")
			return err
		}},
		{name: "refused after all", status: fiber.StatusInternalServerError, want: map[string]any{}, use: func(c fiber.Ctx) error {
			if err := c.Next(); err != nil {
				return err
			}
			return fiber.ErrInternalServerError
		}},
		{name: "under another status", status: fiber.StatusAccepted, want: user, use: func(c fiber.Ctx) error {
			err := c.Next()
			c.Status(fiber.StatusAccepted)
			return err
		}},
		{name: "under another media type for JSON", media: "application/problem+json", want: user, use: retyped("application/problem+json")},
		{name: "under a media type for another format", media: fiber.MIMEApplicationXML, want: map[string]any{}, use: retyped(fiber.MIMEApplicationXML)},
	} {
		for name, chain := range map[string][]any{
			tc.name: {tc.use}, tc.name + ", then compressed": {compress.New(), tc.use}, "compressed, then " + tc.name: {tc.use, compress.New()},
			tc.name + ", in a group": {combine.All(compress.New(), tc.use)},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
					return c.Status(fiber.StatusInternalServerError).Type("json").SendString(`{"error":"internal"}`)
				}})
				Learn(app)
				app.Get("/x", chain[0], append(chain[1:], func(c fiber.Ctx) error {
					c.Locals("user", "john") // a user value next to the note of what was encoded
					return c.JSON(learnUser{Name: strings.Repeat("a", 1000)})
				})...)
				app.Use(New())
				status := cmp.Or(tc.status, fiber.StatusOK)
				for range 2 { // the first value of a route, and one that is known
					apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/x", apptest.WithHeader(fiber.HeaderAcceptEncoding, "gzip")), status)
					content := requireMap(t, rfResp(t, mountedSpec(t, app), "/x", "get", strconv.Itoa(status))["content"])
					require.Equal(t, map[string]any{cmp.Or(tc.media, fiber.MIMEApplicationJSON): tc.want}, content)
				}
			})
		}
	}
}

// retyped returns a middleware that changes the media type of a complete response.
func retyped(mediaType string) fiber.Handler {
	return func(c fiber.Ctx) error {
		err := c.Next()
		c.Set(fiber.HeaderContentType, mediaType)
		return err
	}
}

// Test_OpenAPI_LearnStatusAfterTheValue pins that if the status or the media type is set after the value was encoded,
// the final one only gets that value, and not the other values known for the earlier one.
func Test_OpenAPI_LearnStatusAfterTheValue(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change        func(c fiber.Ctx)
		status, media string
	}{
		"status":     {status: "201", media: fiber.MIMEApplicationJSON, change: func(c fiber.Ctx) { c.Status(fiber.StatusCreated) }},
		"media type": {status: "200", media: "application/problem+json", change: func(c fiber.Ctx) { c.Set(fiber.HeaderContentType, "application/problem+json") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			Learn(app)
			app.Put("/x", func(c fiber.Ctx) error {
				if c.Query("list") != "" {
					return c.JSON([]learnOther{})
				}
				err := c.JSON(learnUser{})
				if c.Query("changed") != "" {
					tc.change(c)
				}
				return err
			})
			app.Use(New())
			for _, target := range []string{"/x?list=1", "/x", "/x?changed=1", "/x?changed=1"} {
				apptest.Do(t, app, apptest.Req(fiber.MethodPut, target))
			}
			spec := mountedSpec(t, app)
			content := func(status, media string) map[string]any {
				return requireMap(t, requireMap(t, requireMap(t, rfResp(t, spec, "/x", "put", status)["content"])[media])["schema"])
			}
			require.Equal(t, componentRef("learnUser"), content(tc.status, tc.media))
			require.Len(t, content("200", fiber.MIMEApplicationJSON)["anyOf"], 2)
		})
	}
}

// Test_OpenAPI_LearnValueInTime pins that a value is learned if a handler in timeout.New answers in time.
func Test_OpenAPI_LearnValueInTime(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Get("/x", timeout.New(func(c fiber.Ctx) error { return c.JSON(learnUser{}) }, timeout.Config{Timeout: time.Minute}))
	app.Use(New())
	apptest.Expect(t, app, "/x", fiber.StatusOK)
	require.Equal(t, componentRef("learnUser"), contentSchema(t, rfResp(t, mountedSpec(t, app), "/x", "get", "200")))
}

// Test_OpenAPI_LearnEmptyAnswers pins that an answer without a body does not remove the documented body of the others.
func Test_OpenAPI_LearnEmptyAnswers(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Get("/x/:kind", func(c fiber.Ctx) error {
		if c.Params("kind") == "none" {
			return nil
		}
		return c.JSON(learnUser{})
	})
	app.Use(New())
	apptest.Expect(t, app, "/x/none", fiber.StatusOK)
	apptest.Expect(t, app, "/x/some", fiber.StatusOK)
	want := map[string]any{"200": answeredWith("OK", fiber.MIMEApplicationJSON, componentRef("learnUser"))}
	require.Equal(t, want, chainResponses(t, modelOperation(t, mountedSpec(t, app), "/x/{kind}", "get")))
}

// Test_OpenAPI_LearnTimedOutValue pins that learning the value of a handler that runs out of time does not touch the user
// values, which the handlers in front already use for the timeout's answer. If this breaks, the race detector fails the
// test.
func Test_OpenAPI_LearnTimedOutValue(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		c.Locals("took", 1)
		return err
	})
	rows := make([]any, maxShapeElements)
	for i := range rows {
		rows[i] = numberedMap(8)
	}
	var sent atomic.Int64
	app.Get("/x", timeout.New(func(c fiber.Ctx) error {
		time.Sleep(time.Duration(600+100*(sent.Add(1)%8)) * time.Microsecond) // about as long as the timeout
		return c.JSON(fiber.Map{"rows": rows})
	}, timeout.Config{Timeout: time.Millisecond}))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				resp, err := app.Test(apptest.Req(fiber.MethodGet, "/x"))
				if err != nil || resp.Body.Close() != nil {
					t.Error("no answer", err)
				}
			}
		})
	}
	wg.Wait()
}

// Test_OpenAPI_LearnMediaTypesOfClients pins that a route that answers with media types from the request only keeps a
// few of them, whether it encodes the value or not, and that it still learns its other answers.
func Test_OpenAPI_LearnMediaTypesOfClients(t *testing.T) {
	t.Parallel()
	for name, send := range map[string]func(c fiber.Ctx, mediaType string) error{
		"encoded": func(c fiber.Ctx, mediaType string) error { return c.JSON(learnUser{}, mediaType) },
		"bytes": func(c fiber.Ctx, mediaType string) error {
			c.Set(fiber.HeaderContentType, mediaType)
			return c.SendString("x")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			Learn(app)
			app.Get("/x", func(c fiber.Ctx) error {
				if c.Get(fiber.HeaderContentType) == "" {
					return fiber.ErrNotFound
				}
				return send(c, c.Get(fiber.HeaderContentType))
			})
			app.Use(New())
			for i := range 2 * maxLearnedResponses {
				apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/x", apptest.WithHeader(fiber.HeaderContentType, fmt.Sprintf("image/t%d", i))), fiber.StatusOK)
			}
			learned := learnedRevision(app)
			require.Equal(t, uint64(maxMediaTypes+1), learned, "and any type for the others")
			apptest.Expect(t, app, apptest.Req(fiber.MethodGet, "/x", apptest.WithHeader(fiber.HeaderContentType, "image/"+strings.Repeat("a", 4000))), fiber.StatusOK)
			require.Equal(t, learned, learnedRevision(app))
			apptest.Expect(t, app, "/x", fiber.StatusNotFound)
			require.Contains(t, chainResponses(t, modelOperation(t, mountedSpec(t, app), "/x", "get")), "404")
		})
	}
}

// Test_OpenAPI_LearnLeavesNoOrphans pins that if the config describes an error, no unused schema of the value that was
// sent is left in the document.
func Test_OpenAPI_LearnLeavesNoOrphans(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	Doc(app.Get("/x", func(c fiber.Ctx) error { return c.Status(fiber.StatusConflict).JSON(learnOther{}) })).Response(fiber.StatusConflict, "Taken")
	app.Use(New(Config{ErrorSchema: Problem{}}))
	apptest.Expect(t, app, "/x", fiber.StatusConflict)
	spec := mountedSpec(t, app)
	require.Equal(t, componentRef("Problem"), contentSchema(t, rfResp(t, spec, "/x", "get", "409")))
	require.NotContains(t, modelSchemas(t, spec), "learnOther")
}

// Test_OpenAPI_LearnOverTheAppsErrorFormat pins that what a route was seen to send wins over an error format that was
// only taken from the app's error handler.
func Test_OpenAPI_LearnOverTheAppsErrorFormat(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
	Learn(app)
	Doc(app.Get("/x", func(c fiber.Ctx) error { return c.Status(fiber.StatusConflict).JSON(learnOther{}) })).
		Response(fiber.StatusConflict, "Taken").ErrorsFrom(fiber.ErrGone)
	app.Use(New())
	problem := componentRef("Problem")
	require.Equal(t, map[string]any{
		"409": answeredWith("Taken", MIMEApplicationProblemJSON, problem), "410": answeredWith("Gone", MIMEApplicationProblemJSON, problem),
	}, chainResponses(t, modelOperation(t, mountedSpec(t, app), "/x", "get")))
	apptest.Expect(t, app, "/x", fiber.StatusConflict)
	require.Equal(t, map[string]any{
		"409": answeredWith("Taken", fiber.MIMEApplicationJSON, componentRef("learnOther")), "410": answeredWith("Gone", MIMEApplicationProblemJSON, problem),
	}, chainResponses(t, modelOperation(t, mountedSpec(t, app), "/x", "get")))
}

// Test_OpenAPI_LearnErrorsBesideProduces pins that an error keeps the format of the app's errors after the route was
// seen to answer it, even if the route declares a media type for its success.
func Test_OpenAPI_LearnErrorsBesideProduces(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
	Learn(app)
	Doc(app.Get("/x", func(fiber.Ctx) error { return fiber.ErrNotFound })).
		Produces(fiber.MIMEApplicationJSON).Response(fiber.StatusOK, "Found").Response(fiber.StatusNotFound, "Missing")
	app.Use(New())
	want := answeredWith("Missing", MIMEApplicationProblemJSON, componentRef("Problem"))
	require.Equal(t, want, chainResponses(t, modelOperation(t, mountedSpec(t, app), "/x", "get"))["404"])
	apptest.Expect(t, app, "/x", fiber.StatusNotFound)
	require.Equal(t, want, chainResponses(t, modelOperation(t, mountedSpec(t, app), "/x", "get"))["404"])
}

// Test_OpenAPI_LearnForgetsTheLastRequest pins that what one request of a connection encoded does not affect the next
// one, not even if that one is compressed, which hides whether its body is the encoded value.
func Test_OpenAPI_LearnForgetsTheLastRequest(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	Learn(app)
	app.Get("/value", func(c fiber.Ctx) error { return c.JSON(learnUser{}) })
	app.Get("/text", compress.New(), func(c fiber.Ctx) error { return c.Type("json").SendString(`{"a":"` + strings.Repeat("a", 1000) + `"}`) })
	app.Use(New())
	ln := fasthttputil.NewInmemoryListener()
	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }() //nolint:errcheck // it ends with the app
	t.Cleanup(func() { require.NoError(t, app.Shutdown()) })
	conn, err := ln.Dial()
	require.NoError(t, err)
	reader := bufio.NewReader(conn)
	for _, target := range []string{"/value", "/text", "/value", "/text"} {
		_, err = conn.Write([]byte("GET " + target + " HTTP/1.1\r\nHost: example.com\r\nAccept-Encoding: gzip\r\n\r\n"))
		require.NoError(t, err)
		var resp fasthttp.Response
		require.NoError(t, resp.Read(reader))
		require.Equal(t, fiber.StatusOK, resp.StatusCode())
		require.Equal(t, target == "/text", len(resp.Header.ContentEncoding()) > 0)
	}
	require.NoError(t, conn.Close())
	content := requireMap(t, rfResp(t, mountedSpec(t, app), "/text", "get", "200")["content"])
	require.Equal(t, map[string]any{fiber.MIMEApplicationJSON: map[string]any{}}, content)
}

func Test_baseMediaType(t *testing.T) {
	t.Parallel()
	for contentType, want := range map[string]string{
		fiber.MIMEApplicationJSONCharsetUTF8: fiber.MIMEApplicationJSON, "text/html ;charset=x": fiber.MIMETextHTML, "": "", ";": "",
	} {
		require.Equal(t, want, baseMediaType(contentType), contentType)
	}
	require.Equal(t, "string", unencodedSchema("text/csv")["type"])
	require.Equal(t, "binary", unencodedSchema("application/pdf")["format"])
	require.Nil(t, unencodedSchema(strings.ToUpper(fiber.MIMEApplicationJSON)))
}
