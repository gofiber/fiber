package openapi

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/middleware/cache"
	"github.com/gofiber/fiber/v3/middleware/csrf"
	"github.com/gofiber/fiber/v3/middleware/deprecation"
	"github.com/gofiber/fiber/v3/middleware/healthcheck"
	"github.com/gofiber/fiber/v3/middleware/idempotency"
	"github.com/gofiber/fiber/v3/middleware/keyauth"
	"github.com/gofiber/fiber/v3/middleware/limiter"
	"github.com/gofiber/fiber/v3/middleware/paginate"
	"github.com/gofiber/fiber/v3/middleware/requestid"
	"github.com/gofiber/fiber/v3/middleware/responsetime"
	"github.com/gofiber/fiber/v3/middleware/session"
	"github.com/stretchr/testify/require"
)

// keyAuthFrom is the keyauth middleware reading its key with extractor.
func keyAuthFrom(extractor extractors.Extractor) fiber.Handler {
	return keyauth.New(keyauth.Config{Extractor: extractor, Validator: func(fiber.Ctx, string) (bool, error) { return true, nil }})
}

// Test_OpenAPI_KeyAuthSettings pins that the document says where a keyauth middleware reads its key from: one scheme
// for each source, any of which lets a request in.
func Test_OpenAPI_KeyAuthSettings(t *testing.T) {
	t.Parallel()
	apiKey := func(in, name string) map[string]any { return map[string]any{"type": "apiKey", "in": in, "name": name} }
	bearer := map[string]any{"type": "http", "scheme": "bearer"}
	basic := map[string]any{"type": "http", "scheme": "basic"}
	header := extractors.FromHeader("X-API-Key")
	needs := func(schemes ...string) map[string]any {
		requirement := map[string]any{}
		for _, scheme := range schemes {
			requirement[scheme] = []any{}
		}
		return requirement
	}
	for _, tc := range []struct {
		schemes  map[string]any
		name     string
		handlers []any
		security []any
		cfg      Config
	}{
		{name: "by default", handlers: []any{chainKeyAuth()}, security: []any{needs("bearerAuth")}, schemes: map[string]any{"bearerAuth": bearer}},
		{name: "a header", handlers: []any{keyAuthFrom(header)}, security: []any{needs("apiKeyAuth")}, schemes: map[string]any{"apiKeyAuth": apiKey("header", "X-API-Key")}},
		{name: "a query parameter", handlers: []any{keyAuthFrom(extractors.FromQuery("key"))}, security: []any{needs("apiKeyAuth")}, schemes: map[string]any{"apiKeyAuth": apiKey("query", "key")}},
		{name: "a cookie", handlers: []any{keyAuthFrom(extractors.FromCookie("key"))}, security: []any{needs("apiKeyAuth")}, schemes: map[string]any{"apiKeyAuth": apiKey("cookie", "key")}},
		{name: "another scheme of Authorization", handlers: []any{keyAuthFrom(extractors.FromAuthHeader("Token"))}, security: []any{needs("tokenAuth")}, schemes: map[string]any{"tokenAuth": map[string]any{"type": "http", "scheme": "token"}}},
		{name: "Authorization as it is", handlers: []any{keyAuthFrom(extractors.FromAuthHeader(""))}, security: []any{needs("apiKeyAuth")}, schemes: map[string]any{"apiKeyAuth": apiKey("header", "Authorization")}},
		{
			name: "one of several sources", handlers: []any{keyAuthFrom(extractors.Chain(extractors.FromAuthHeader("Bearer"), extractors.Chain(header, extractors.FromForm("key"))))},
			security: []any{needs("bearerAuth"), needs("apiKeyAuth")}, schemes: map[string]any{"bearerAuth": bearer, "apiKeyAuth": apiKey("header", "X-API-Key")},
		},
		{
			name: "beside another authentication", handlers: []any{chainBasicAuth(), keyAuthFrom(extractors.Chain(extractors.FromAuthHeader("Bearer"), header))},
			security: []any{needs("basicAuth", "bearerAuth"), needs("basicAuth", "apiKeyAuth")},
			schemes:  map[string]any{"basicAuth": basic, "bearerAuth": bearer, "apiKeyAuth": apiKey("header", "X-API-Key")},
		},
		{
			name: "two keys on one route", handlers: []any{keyAuthFrom(header), keyAuthFrom(extractors.FromHeader("X-Admin-Key"))},
			security: []any{needs("apiKeyAuth", "apiKeyAuth_X-Admin-Key")},
			schemes:  map[string]any{"apiKeyAuth": apiKey("header", "X-API-Key"), "apiKeyAuth_X-Admin-Key": apiKey("header", "X-Admin-Key")},
		},
		{name: "a source OpenAPI has no scheme for", handlers: []any{keyAuthFrom(extractors.FromForm("key"))}},
		{
			name: "KeyAuthLookup wins", handlers: []any{keyAuthFrom(header)}, cfg: Config{KeyAuthLookup: &APIKeyLookup{In: "query", Name: "k"}},
			security: []any{needs("apiKeyAuth")}, schemes: map[string]any{"apiKeyAuth": apiKey("query", "k")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/x", tc.handlers[0], append(tc.handlers[1:len(tc.handlers):len(tc.handlers)], listUsers)...)
			spec := modelSpec(t, app, tc.cfg)
			op := modelOperation(t, spec, "/x", "get")
			require.Contains(t, chainResponses(t, op), "401")
			if tc.security == nil {
				require.NotContains(t, op, "security")
				require.NotContains(t, spec, "components")
				return
			}
			require.Equal(t, tc.security, op["security"])
			require.Equal(t, tc.schemes, requireMap(t, spec["components"])["securitySchemes"])
		})
	}
}

// Test_OpenAPI_SettingsPerRoute pins that each route shows the instance it is behind, on the route, a group, a mounted
// app or a domain, and that the closest one wins where two of a kind are.
func Test_OpenAPI_SettingsPerRoute(t *testing.T) {
	t.Parallel()
	id := func(header string) fiber.Handler { return requestid.New(requestid.Config{Header: header}) }
	app, sub := fiber.New(), fiber.New()
	app.Use(id("X-App"))
	app.Get("/app", listUsers)
	app.Get("/route", id("X-Route"), listUsers)
	app.Group("/group", id("X-Group")).Get("/x", listUsers)
	sub.Use(id("X-Sub"))
	sub.Get("/x", listUsers)
	app.Use("/sub", sub)
	app.Domain("api.example.com").Get("/domain", id("X-Domain"), listUsers)
	app.Get("/one", keyAuthFrom(extractors.FromHeader("X-One")), listUsers)
	app.Get("/two", keyAuthFrom(extractors.FromHeader("X-Two")), listUsers)
	app.Get("/one-again", keyAuthFrom(extractors.FromHeader("X-One")), listUsers)
	spec := modelSpec(t, app)
	for path, header := range map[string]string{"/app": "X-App", "/route": "X-Route", "/group/x": "X-Group", "/sub/x": "X-Sub", "/domain": "X-Domain"} {
		headers := chainHeaders(t, rfResp(t, spec, path, "get", "200"))
		require.ElementsMatch(t, []string{header}, rfKeys(headers), path)
	}
	for path, scheme := range map[string]string{"/one": "apiKeyAuth", "/two": "apiKeyAuth_X-Two", "/one-again": "apiKeyAuth"} {
		require.Equal(t, []any{map[string]any{scheme: []any{}}}, modelOperation(t, spec, path, "get")["security"], path)
	}
}

// Test_OpenAPI_MiddlewareSettings compares, for each middleware, the parameters, the response headers and the statuses
// documented for an instance with settings of its own.
func Test_OpenAPI_MiddlewareSettings(t *testing.T) {
	t.Parallel()
	limited := limiter.New(limiter.Config{DisableHeaders: true})
	for _, tc := range []struct {
		handler  fiber.Handler
		name     string
		params   map[string]bool // by location and name, whether each is required
		headers  []string        // of the success response
		statuses []string        // 200 when empty
		cfg      Config
	}{
		{name: "requestid", handler: requestid.New(requestid.Config{Header: "X-Correlation-Id"}), headers: []string{"X-Correlation-Id"}},
		{name: "requestid, configured", handler: requestid.New(requestid.Config{Header: "X-Correlation-Id"}), cfg: Config{RequestIDHeader: "X-Edge-Id"}, headers: []string{"X-Edge-Id"}},
		{name: "cache", handler: cache.New(cache.Config{CacheHeader: "X-Saved"}), headers: []string{"X-Saved"}},
		{name: "responsetime", handler: responsetime.New(responsetime.Config{Header: "X-Took"}), headers: []string{"X-Took"}},
		{name: "idempotency", handler: idempotency.New(idempotency.Config{KeyHeader: "X-Once"}), params: map[string]bool{"header:X-Once": false}},
		{
			name: "idempotency that requires a key and marks a replay", handler: idempotency.New(idempotency.Config{RequireKey: true, ReplayHeader: "X-Replayed"}),
			params: map[string]bool{"header:Idempotency-Key": true}, headers: []string{"X-Replayed"}, statuses: []string{"200", "400"},
		},
		{name: "limiter without headers", handler: limited, statuses: []string{"200", "429"}},
		{name: "csrf from a header", handler: csrf.New(csrf.Config{Extractor: extractors.FromHeader("X-Token")}), params: map[string]bool{"header:X-Token": true}, statuses: []string{"200", "403"}},
		{name: "csrf from a query parameter", handler: csrf.New(csrf.Config{Extractor: extractors.FromQuery("t")}), params: map[string]bool{"query:t": true}, statuses: []string{"200", "403"}},
		{name: "csrf from a form", handler: csrf.New(csrf.Config{Extractor: extractors.FromForm("t")}), statuses: []string{"200", "403"}},
		{
			name: "csrf from one of two", handler: csrf.New(csrf.Config{Extractor: extractors.Chain(extractors.FromHeader("X-Token"), extractors.FromForm("t"))}),
			params: map[string]bool{"header:X-Token": false}, statuses: []string{"200", "403"},
		},
		{name: "csrf, configured", handler: csrf.New(csrf.Config{Extractor: extractors.FromForm("t")}), cfg: Config{CSRFHeader: "X-Edge-Token"}, params: map[string]bool{"header:X-Edge-Token": true}, statuses: []string{"200", "403"}},
		{name: "csrf without a token", handler: csrf.NewCrossOriginProtection(), statuses: []string{"200", "403"}},
		{name: "session in a header", handler: session.New(session.Config{Extractor: extractors.FromHeader("X-Session")}), params: map[string]bool{"header:X-Session": false}, headers: []string{"X-Session"}},
		{
			name: "session of a store", handler: session.New(session.Config{Store: session.NewStore(session.Config{Extractor: extractors.FromHeader("X-Session")})}),
			params: map[string]bool{"header:X-Session": false}, headers: []string{"X-Session"},
		},
		{name: "session read from a query parameter only", handler: session.New(session.Config{Extractor: extractors.FromQuery("sid")}), params: map[string]bool{"query:sid": false}},
		{
			name: "session in a cookie or a header", handler: session.New(session.Config{Extractor: extractors.Chain(extractors.FromCookie("sid"), extractors.FromHeader("X-Session"))}),
			params: map[string]bool{"cookie:sid": false, "header:X-Session": false}, headers: []string{"Set-Cookie", "X-Session"},
		},
		{
			name: "session, configured", handler: session.New(session.Config{Extractor: extractors.FromHeader("X-Session")}), cfg: Config{SessionLookup: &APIKeyLookup{In: "cookie", Name: "edge"}},
			params: map[string]bool{"cookie:edge": false}, headers: []string{"Set-Cookie"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Post("/x", tc.handler, listUsers)
			op := modelOperation(t, modelSpec(t, app, tc.cfg), "/x", "post")
			params := map[string]bool{}
			for key, param := range chainParams(t, op) {
				required, ok := param["required"].(bool)
				params[key] = ok && required
			}
			if tc.params == nil {
				tc.params = map[string]bool{}
			}
			require.Equal(t, tc.params, params)
			responses := chainResponses(t, op)
			if tc.statuses == nil {
				tc.statuses = []string{"200"}
			}
			require.ElementsMatch(t, tc.statuses, rfKeys(responses))
			require.ElementsMatch(t, tc.headers, rfKeys(chainHeaders(t, responses["200"])))
			for status, resp := range responses {
				require.NotContains(t, chainHeaders(t, resp), fiber.HeaderRetryAfter, status)
			}
		})
	}
}

func Test_OpenAPI_HealthcheckSettings(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	for path, format := range map[string]healthcheck.ResponseFormat{
		"/text": healthcheck.FormatText, "/json": healthcheck.FormatJSON, "/xml": healthcheck.FormatXML, "/msgpack": healthcheck.FormatMsgPack, "/cbor": healthcheck.FormatCBOR,
	} {
		app.Get(path, healthcheck.New(healthcheck.Config{ResponseFormat: format}))
	}
	mediaTypes := func(spec map[string]any, path, status string) []string {
		return rfKeys(requireMap(t, rfResp(t, spec, path, "get", status)["content"]))
	}
	spec := modelSpec(t, app)
	for path, mediaType := range map[string]string{
		"/text": fiber.MIMETextPlainCharsetUTF8, "/json": fiber.MIMEApplicationJSON, "/xml": fiber.MIMEApplicationXML, "/msgpack": fiber.MIMEApplicationMsgPack, "/cbor": fiber.MIMEApplicationCBOR,
	} {
		require.Equal(t, []string{mediaType}, mediaTypes(spec, path, "200"), path)
		require.Equal(t, []string{mediaType}, mediaTypes(spec, path, "503"), path)
	}
	app = fiber.New()
	app.Get("/json", healthcheck.New(healthcheck.Config{ResponseFormat: healthcheck.FormatJSON}))
	spec = modelSpec(t, app, Config{HealthcheckProduces: fiber.MIMEApplicationXML})
	require.Equal(t, []string{fiber.MIMEApplicationXML}, mediaTypes(spec, "/json", "200"), "the config wins")
}

// Test_OpenAPI_DeprecationSettings pins that a route behind the deprecation middleware is deprecated once its date has
// passed, and documents the headers that are configured.
func Test_OpenAPI_DeprecationSettings(t *testing.T) {
	t.Parallel()
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	for _, tc := range []struct {
		config     deprecation.Config
		name       string
		headers    []string
		cfg        Config
		deprecated bool
	}{
		{name: "deprecated", config: deprecation.Config{Deprecation: past}, deprecated: true, headers: []string{"Deprecation"}},
		{name: "to be deprecated", config: deprecation.Config{Deprecation: future, Sunset: future}, headers: []string{"Deprecation", "Sunset"}},
		{name: "to end", config: deprecation.Config{Sunset: future, SunsetLink: "/policy"}, headers: []string{"Sunset", "Link"}},
		{name: "a policy", config: deprecation.Config{Link: "/policy"}, headers: []string{"Link"}},
		{name: "left out", config: deprecation.Config{Deprecation: past}, cfg: Config{InferMiddleware: func(_ *fiber.Route, name string) bool { return name != MiddlewareDeprecation }}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Group("/old", deprecation.New(tc.config)).Get("/x", listUsers)
			Doc(app.Get("/declared", listUsers)).Deprecated()
			spec := modelSpec(t, app, tc.cfg)
			op := modelOperation(t, spec, "/old/x", "get")
			require.Equal(t, tc.deprecated, op["deprecated"] != nil)
			require.ElementsMatch(t, tc.headers, rfKeys(chainHeaders(t, chainResponses(t, op)["200"])))
			require.Equal(t, true, modelOperation(t, spec, "/declared", "get")["deprecated"])
		})
	}
}

// Test_OpenAPI_PaginateSettings pins that a route behind the paginate middleware documents the query parameters it
// reads, with the names, the defaults and, where it refuses other values, the bounds it is configured with.
func Test_OpenAPI_PaginateSettings(t *testing.T) {
	t.Parallel()
	integer := func(keywords map[string]any) map[string]any {
		schema := map[string]any{"type": "integer"}
		maps.Copy(schema, keywords)
		return schema
	}
	for _, tc := range []struct {
		schemas map[string]map[string]any // by parameter name
		name    string
		headers []string
		config  paginate.Config
	}{
		{name: "by default", schemas: map[string]map[string]any{
			"page": integer(map[string]any{"default": 1.0}), "limit": integer(map[string]any{"default": 10.0}), "offset": integer(map[string]any{"default": 0.0}), "cursor": stringSchema,
		}},
		{
			name: "configured",
			config: paginate.Config{
				PageKey: "p", LimitKey: "size", OffsetKey: "skip", CursorKey: "after", PreviousCursorKey: "before", SortKey: "order", AllowedSorts: []string{"name", "id"},
				DefaultSort: "name", DefaultPage: 2, DefaultLimit: 20, MaxLimit: 50, Strict: true, LinkHeader: true,
			},
			schemas: map[string]map[string]any{
				"p": integer(map[string]any{"default": 2.0, "minimum": 1.0}), "size": integer(map[string]any{"default": 20.0, "minimum": 1.0, "maximum": 50.0}),
				"skip": integer(map[string]any{"default": 0.0, "minimum": 0.0}), "after": stringSchema, "before": stringSchema,
				"order": {"type": "string", "default": "name"},
			},
			headers: []string{"Link"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/x", paginate.New(tc.config), listUsers)
			app.Get("/left-out", paginate.New(tc.config), listUsers)
			spec := modelSpec(t, app, Config{InferMiddleware: func(r *fiber.Route, name string) bool { return name != MiddlewarePaginate || r.Path == "/x" }})
			op := modelOperation(t, spec, "/x", "get")
			schemas := map[string]map[string]any{}
			for key, param := range chainParams(t, op) {
				in, name, _ := strings.Cut(key, ":")
				require.Equal(t, "query", in)
				require.NotEqual(t, true, param["required"], name)
				require.NotEmpty(t, param["description"], name)
				schemas[name] = requireMap(t, param["schema"])
			}
			require.Equal(t, tc.schemas, schemas)
			require.ElementsMatch(t, []string{"200", "400"}, rfKeys(chainResponses(t, op)))
			require.ElementsMatch(t, tc.headers, rfKeys(chainHeaders(t, chainResponses(t, op)["200"])))
			require.Empty(t, chainParams(t, modelOperation(t, spec, "/left-out", "get")))
		})
	}
}
