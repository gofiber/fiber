package openapi

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/etag"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/require"
)

// answeredWith is the response documented for a body of a media type, described by schema, or by none when it is nil.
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

// Test_OpenAPI_LearnEveryResponse pins what each way to answer documents: the responses of GET /x once it was requested,
// and nothing else, so no placeholder is left beside them.
func Test_OpenAPI_LearnEveryResponse(t *testing.T) {
	t.Parallel()
	text, user := fiber.MIMETextPlain, componentRef("learnUser")
	files := fstest.MapFS{"a.png": {Data: []byte("\x89PNG\r\n")}}
	location := map[string]any{"Location": map[string]any{
		"description": "Where the client is sent", "schema": map[string]any{"type": "string", "format": "uri-reference"},
	}}
	for _, tc := range []struct {
		handler fiber.Handler
		want    map[string]any
		name    string
	}{
		{name: "a status", handler: func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNotFound) }, want: map[string]any{
			"200": answeredWith("OK", fiber.MIMEApplicationJSON, nil), // what a success is has not been seen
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
		{name: "a content type that is none", handler: func(c fiber.Ctx) error { return c.JSON(learnUser{}, "json") }, want: map[string]any{"200": map[string]any{"description": "OK"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{Views: stubViews{}})
			Learn(app)
			app.Get("/x", tc.handler)
			app.Use(New())
			for range 2 { // what a second request shows is known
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

// Test_OpenAPI_LearnSkipsResponses pins the responses no route documents.
func Test_OpenAPI_LearnSkipsResponses(t *testing.T) {
	t.Parallel()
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
		{name: "a refusal of a request no route matched", target: "/api/nope", register: func(app *fiber.App) {
			app.Use("/api", func(fiber.Ctx) error { return fiber.ErrUnauthorized })
			app.Get("/api/x", listUsers)
		}},
		{name: "of a Use handler that serves its own path", register: func(app *fiber.App) { app.Use("/x", func(c fiber.Ctx) error { return c.SendString("x") }) }},
		{name: "to a request for another method", method: fiber.MethodPost, register: func(app *fiber.App) { app.Get("/x", listUsers) }},
		{name: "to a host the route does not serve", register: func(app *fiber.App) { app.Domain("api.example.com").Get("/x", listUsers) }},
		{name: "of an automatic HEAD route", method: fiber.MethodHead, register: func(app *fiber.App) { app.Get("/x", createLearnUser) }},
		{name: "of a dropped connection", register: func(app *fiber.App) { app.Get("/x", func(c fiber.Ctx) error { return c.Drop() }) }},
		{name: "of a handler that ran out of time", register: func(app *fiber.App) {
			app.Get("/x", timeout.New(func(c fiber.Ctx) error {
				<-c.Context().Done()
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

// Test_OpenAPI_LearnRefusals pins that what a Use handler answers in place of a route is documented on the route the
// request was for, and on no other: this one lets /login through.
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

// learnCustomCtx is a custom context, as an application adds methods to it.
type learnCustomCtx struct{ fiber.DefaultCtx }

func learnCustomCtxApp(config ...fiber.Config) *fiber.App {
	return fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx { return &learnCustomCtx{DefaultCtx: *fiber.NewDefaultCtx(app)} }, config...)
}

// Test_OpenAPI_LearnFillsIn pins that a declared response keeps what it says, and gets what it leaves open from what
// the route answered.
func Test_OpenAPI_LearnFillsIn(t *testing.T) {
	t.Parallel()
	user, taken := componentRef("learnUser"), fiber.NewError(fiber.StatusConflict, "The name is taken")
	other := map[string]any{"type": "object", "x-other": true}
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
		{name: "not a schema", declare: func(doc *RouteDoc) { doc.ResponseWithExample(fiber.StatusCreated, "Made", other, "", nil, nil) }, want: answeredWith("Made", fiber.MIMEApplicationJSON, other)},
		{name: "a declared error", target: "/x?taken=1", status: "409", declare: func(doc *RouteDoc) { doc.ErrorsFrom(taken) }, want: answeredWith("The name is taken", fiber.MIMEApplicationJSON, learnedError())},
		{name: "a declared error status", target: "/x?taken=1", status: "409", declare: func(doc *RouteDoc) { doc.Response(fiber.StatusConflict, "Taken") }, want: answeredWith("Taken", fiber.MIMEApplicationJSON, learnedError())},
		{name: "not with an ErrorSchema", target: "/x?taken=1", status: "409", declare: func(doc *RouteDoc) { doc.ErrorsFrom(taken) }, cfg: Config{ErrorSchema: other}, want: answeredWith("The name is taken", fiber.MIMEApplicationJSON, other)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{ErrorHandler: learnErrorHandler})
			Learn(app)
			tc.declare(Doc(app.Get("/x", createLearnUser)))
			app.Use(New(tc.cfg))
			apptest.Do(t, app, apptest.Req(fiber.MethodGet, cmp.Or(tc.target, "/x")))
			require.Equal(t, tc.want, rfResp(t, mountedSpec(t, app), "/x", "get", cmp.Or(tc.status, "201")))
		})
	}
}

// Test_OpenAPI_LearnFillsInNoBody pins that a declared response sent without a body, and with a Location, says so.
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

// Test_OpenAPI_LearnTypedRouteAnswers pins that a typed route keeps what it documents, and learns the statuses it does
// not: its errors, and the 400 of a request that does not bind as the app's error handler answers it.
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

// Test_OpenAPI_LearnManyMediaTypes pins that a route that serves files of many types documents any type.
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
	for i := range maxPlainMediaTypes {
		apptest.Expect(t, app, fmt.Sprintf("/files/t%d", i), fiber.StatusOK)
		want = append(want, fmt.Sprintf("image/t%d", i))
	}
	require.Equal(t, want, mediaTypes())
	apptest.Expect(t, app, "/files/other", fiber.StatusOK)
	require.Equal(t, []string{"*/*", fiber.MIMEApplicationJSON}, mediaTypes(), "the encoded one keeps its schema")
}

// Test_OpenAPI_LearnUpgrade pins that a WebSocket upgrade documents its 101, while a connection a handler took over for
// something else, whose answer is not known, documents nothing.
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
		if resp, err := app.Test(apptest.Req(fiber.MethodGet, "/ws/"+status)); err == nil { // the connection is not answered over
			apptest.Body(t, resp)
		}
	}
	require.Equal(t, map[string]any{"101": map[string]any{"description": "Switching Protocols"}},
		chainResponses(t, modelOperation(t, mountedSpec(t, app), "/ws/{status}", "get")))
}

// Test_OpenAPI_LearnNotModified pins what a conditional request adds beside the response it saves.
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
