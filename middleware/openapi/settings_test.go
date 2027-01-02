package openapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"html"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/basicauth"
	"github.com/gofiber/fiber/v3/middleware/cache"
	"github.com/gofiber/fiber/v3/middleware/combine"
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
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/require"
)

// keyAuthFrom is a keyauth middleware that reads its key with extractor.
func keyAuthFrom(extractor extractors.Extractor) fiber.Handler {
	return keyauth.New(keyauth.Config{Extractor: extractor, Validator: func(fiber.Ctx, string) (bool, error) { return true, nil }})
}

// Test_OpenAPI_KeyAuthSettings pins that the document says where a keyauth middleware reads its key from, with one
// scheme for each source. Any one of them is enough.
func Test_OpenAPI_KeyAuthSettings(t *testing.T) {
	t.Parallel()
	apiKey := func(in, name string) map[string]any { return map[string]any{"type": "apiKey", "in": in, "name": name} }
	bearer := map[string]any{"type": "http", "scheme": "bearer"}
	basic := map[string]any{"type": "http", "scheme": "basic"}
	header := extractors.FromHeader("X-API-Key")
	tenant := func(c fiber.Ctx) error { return c.Next() }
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
			security: []any{needs("apiKeyAuth_X-API-Key", "apiKeyAuth_X-Admin-Key")},
			schemes:  map[string]any{"apiKeyAuth_X-API-Key": apiKey("header", "X-API-Key"), "apiKeyAuth_X-Admin-Key": apiKey("header", "X-Admin-Key")},
		},
		{
			name: "a header in two spellings", handlers: []any{keyAuthFrom(header), keyAuthFrom(extractors.FromHeader("x-api-key"))},
			security: []any{needs("apiKeyAuth")}, schemes: map[string]any{"apiKeyAuth": apiKey("header", "X-API-Key")},
		},
		{
			name: "two keys of one name", handlers: []any{keyAuthFrom(extractors.FromQuery("key")), keyAuthFrom(extractors.FromCookie("key"))},
			security: []any{needs("apiKeyAuth_key", "apiKeyAuth_key_2")},
			schemes:  map[string]any{"apiKeyAuth_key": apiKey("cookie", "key"), "apiKeyAuth_key_2": apiKey("query", "key")},
		},
		{
			name: "a scheme declared for the key", handlers: []any{keyAuthFrom(header)}, security: []any{needs("shopKey")},
			cfg:     Config{SecuritySchemes: map[string]any{"shopKey": fiber.Map{"type": "apiKey", "in": "header", "name": "x-api-key", "description": "Ask us"}}},
			schemes: map[string]any{"shopKey": map[string]any{"type": "apiKey", "in": "header", "name": "x-api-key", "description": "Ask us"}},
		},
		{
			name: "a scheme declared for another scheme of Authorization", handlers: []any{keyAuthFrom(extractors.FromAuthHeader("Token"))}, security: []any{needs("legacy")},
			cfg:     Config{SecuritySchemes: map[string]any{"legacy": map[string]any{"type": "http", "scheme": "Token"}, "header": apiKey("header", "X-API-Key")}},
			schemes: map[string]any{"legacy": map[string]any{"type": "http", "scheme": "Token"}, "header": apiKey("header", "X-API-Key")},
		},
		{
			name: "schemes declared for something else", handlers: []any{keyAuthFrom(header)}, security: []any{needs("apiKeyAuth")},
			cfg:     Config{SecuritySchemes: map[string]any{"mtls": map[string]any{"type": "mutualTLS"}, "bearer": bearer}},
			schemes: map[string]any{"mtls": map[string]any{"type": "mutualTLS"}, "bearer": bearer, "apiKeyAuth": apiKey("header", "X-API-Key")},
		},
		{
			name: "a scheme declared with the name for another key", handlers: []any{keyAuthFrom(header)}, security: []any{needs("apiKeyAuth_X-API-Key")},
			cfg:     Config{Components: map[string]any{"securitySchemes": map[string]any{"apiKeyAuth": apiKey("header", "X-Tenant")}}},
			schemes: map[string]any{"apiKeyAuth": apiKey("header", "X-Tenant"), "apiKeyAuth_X-API-Key": apiKey("header", "X-API-Key")},
		},
		{
			name: "a scheme of Config.Middleware with the name", handlers: []any{tenant, keyAuthFrom(header)}, security: []any{needs("apiKeyAuth", "apiKeyAuth_X-API-Key")},
			cfg: Config{Middleware: []MiddlewareDoc{{
				Name: "tenant", Handler: tenant, Security: map[string][]string{"apiKeyAuth": {}}, SecuritySchemes: map[string]any{"apiKeyAuth": apiKey("header", "X-Tenant")},
				Responses: map[int]RouteResponse{fiber.StatusUnauthorized: {Description: "Unauthorized"}},
			}}},
			schemes: map[string]any{"apiKeyAuth": apiKey("header", "X-Tenant"), "apiKeyAuth_X-API-Key": apiKey("header", "X-API-Key")},
		},
		{name: "a source OpenAPI has no scheme for", handlers: []any{keyAuthFrom(extractors.FromForm("key"))}},
		{
			name: "such a source beside another authentication", handlers: []any{chainBasicAuth(), keyAuthFrom(extractors.FromForm("key"))},
			security: []any{needs("basicAuth")}, schemes: map[string]any{"basicAuth": basic},
		},
		{
			name: "two keys in a group", handlers: []any{combine.Any(keyAuthFrom(header), keyAuthFrom(extractors.FromHeader("X-Admin-Key")))},
			security: []any{needs("apiKeyAuth_X-API-Key"), needs("apiKeyAuth_X-Admin-Key")},
			schemes:  map[string]any{"apiKeyAuth_X-API-Key": apiKey("header", "X-API-Key"), "apiKeyAuth_X-Admin-Key": apiKey("header", "X-Admin-Key")},
		},
		{
			name:     "one of several sources in a group",
			handlers: []any{combine.Any(keyAuthFrom(extractors.FromForm("key")), chainBasicAuth(), keyAuthFrom(extractors.Chain(extractors.FromAuthHeader("Bearer"), header)))},
			security: []any{needs("basicAuth"), needs("bearerAuth"), needs("apiKeyAuth")},
			schemes:  map[string]any{"basicAuth": basic, "bearerAuth": bearer, "apiKeyAuth": apiKey("header", "X-API-Key")},
		},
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

// Test_OpenAPI_SettingsPerRoute pins that each route documents the instances in front of it, whether they are on the
// route, a group, a mounted app or a domain, and that its answers agree. The name of a key must not depend on the order
// of the routes.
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
	for path, header := range map[string]string{"/app": "", "/route": "X-Route", "/group/x": "X-Group", "/sub/x": "X-Sub", "/domain": "X-Domain"} {
		want := []string{"X-App"}
		if header != "" {
			want = append(want, header)
		}
		require.ElementsMatch(t, want, rfKeys(chainHeaders(t, rfResp(t, spec, path, "get", "200"))), path)
		resp := apptest.Do(t, app, apptest.Req(fiber.MethodGet, path, apptest.WithHost("api.example.com")))
		for _, name := range want {
			require.NotEmpty(t, resp.Header.Get(name), path)
		}
	}
	for path, scheme := range map[string]string{"/one": "apiKeyAuth_X-One", "/two": "apiKeyAuth_X-Two", "/one-again": "apiKeyAuth_X-One"} {
		require.Equal(t, []any{map[string]any{scheme: []any{}}}, modelOperation(t, spec, path, "get")["security"], path)
	}
}

// Test_OpenAPI_MiddlewareSettings compares the documented parameters, response headers and statuses for an instance of
// each middleware with settings of its own.
func Test_OpenAPI_MiddlewareSettings(t *testing.T) {
	t.Parallel()
	limited := limiter.New(limiter.Config{DisableHeaders: true})
	replacedSession, store := session.NewWithStore(session.Config{Extractor: extractors.FromHeader("X-Session")})
	store.Extractor = extractors.FromCookie("sid")
	byDefault := []any{requestid.New(), cache.New(), responsetime.New(), idempotency.New(), limiter.New(), csrf.New(), session.New(), listUsers}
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
		{name: "requestid, configured with the default", handler: requestid.New(requestid.Config{Header: "X-Correlation-Id"}), cfg: Config{RequestIDHeader: "X-Request-ID"}, headers: []string{"X-Request-ID"}},
		{name: "cache, configured with the default", handler: cache.New(cache.Config{CacheHeader: "X-Saved"}), cfg: Config{CacheHeader: "X-Cache"}, headers: []string{"X-Cache"}},
		{name: "responsetime, configured with the default", handler: responsetime.New(responsetime.Config{Header: "X-Took"}), cfg: Config{ResponseTimeHeader: "X-Response-Time"}, headers: []string{"X-Response-Time"}},
		{name: "idempotency, configured with the default", handler: idempotency.New(idempotency.Config{KeyHeader: "X-Once"}), cfg: Config{IdempotencyKeyHeader: "Idempotency-Key"}, params: map[string]bool{"header:Idempotency-Key": false}},
		{name: "csrf, configured with the default", handler: csrf.New(csrf.Config{Extractor: extractors.FromQuery("t")}), cfg: Config{CSRFHeader: "X-Csrf-Token"}, params: map[string]bool{"header:X-Csrf-Token": true}, statuses: []string{"200", "403"}},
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
		{
			name: "csrf from one header, named twice", handler: csrf.New(csrf.Config{Extractor: extractors.Chain(extractors.FromHeader("X-Token"), extractors.FromHeader("x-token"))}),
			params: map[string]bool{"header:X-Token": true}, statuses: []string{"200", "403"},
		},
		{name: "csrf, configured", handler: csrf.New(csrf.Config{Extractor: extractors.FromForm("t")}), cfg: Config{CSRFHeader: "X-Edge-Token"}, params: map[string]bool{"header:X-Edge-Token": true}, statuses: []string{"200", "403"}},
		{name: "csrf without a token", handler: csrf.NewCrossOriginProtection(), statuses: []string{"200", "403"}},
		{name: "session in a header", handler: session.New(session.Config{Extractor: extractors.FromHeader("X-Session")}), params: map[string]bool{"header:X-Session": false}, headers: []string{"X-Session"}},
		{
			name: "session of a store", handler: session.New(session.Config{Store: session.NewStore(session.Config{Extractor: extractors.FromHeader("X-Session")})}),
			params: map[string]bool{"header:X-Session": false}, headers: []string{"X-Session"},
		},
		{name: "session whose store got another extractor", handler: replacedSession, params: map[string]bool{"cookie:sid": false}, headers: []string{"Set-Cookie"}},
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
			app.Post("/default", byDefault[0], byDefault[1:]...)
			app.Post("/x", tc.handler, listUsers)
			spec := modelSpec(t, app, tc.cfg)
			if beside := modelOperation(t, spec, "/default", "post"); reflect.DeepEqual(tc.cfg, Config{}) {
				require.ElementsMatch(t, []string{"header:X-Csrf-Token", "header:Idempotency-Key", "cookie:session_id"}, rfKeys(chainParams(t, beside)))
				require.ElementsMatch(t, []string{
					"X-Request-ID", "X-Cache", "X-Response-Time", "X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset", "Set-Cookie",
				}, rfKeys(chainHeaders(t, chainResponses(t, beside)["200"])))
			}
			op := modelOperation(t, spec, "/x", "post")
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
	app.Get("/two", healthcheck.New(), healthcheck.New(healthcheck.Config{ResponseFormat: healthcheck.FormatJSON}))
	require.Equal(t, []string{fiber.MIMETextPlainCharsetUTF8}, mediaTypes(modelSpec(t, app), "/two", "200"), "the first one answers")
	app = fiber.New()
	app.Get("/json", healthcheck.New(healthcheck.Config{ResponseFormat: healthcheck.FormatJSON}))
	for _, produces := range []string{fiber.MIMEApplicationXML, fiber.MIMETextPlainCharsetUTF8} {
		data, err := Generate(app, Config{HealthcheckProduces: produces})
		require.NoError(t, err)
		var configured map[string]any
		require.NoError(t, json.Unmarshal(data, &configured))
		require.Equal(t, []string{produces}, mediaTypes(configured, "/json", "200"), "the config wins, also with the default")
	}
	data, err := Generate(app, Config{HealthcheckProduces: "Text/Plain; charset=utf-8"})
	require.NoError(t, err)
	var mixedCase map[string]any
	require.NoError(t, json.Unmarshal(data, &mixedCase))
	content := requireMap(t, rfResp(t, mixedCase, "/json", "get", "200")["content"])
	mtObj := requireMap(t, content["Text/Plain; charset=utf-8"])
	schema := requireMap(t, mtObj["schema"])
	require.Equal(t, "string", schema["type"], "text/* media types must be matched case-insensitively")
}

// Test_OpenAPI_SettingsAddUp pins that a route behind two instances of one middleware documents what both of them do,
// and that its answers agree.
func Test_OpenAPI_SettingsAddUp(t *testing.T) {
	t.Parallel()
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	retired := deprecation.New(deprecation.Config{Deprecation: past})
	for _, tc := range []struct {
		check   func(t *testing.T, op map[string]any)
		name    string
		params  map[string]bool // by location and name, whether each is required
		headers []string        // documented and sent
		outer   []any
		inner   []any
		status  int // of a request without anything, 200 when 0
	}{
		{name: "a deprecated group and the end of a route", outer: []any{retired}, inner: []any{deprecation.New(deprecation.Config{Sunset: future})}, headers: []string{"Deprecation", "Sunset"}, check: func(t *testing.T, op map[string]any) {
			t.Helper()
			require.Equal(t, true, op["deprecated"])
		}},
		{name: "a policy and a deprecated route", outer: []any{deprecation.New(deprecation.Config{Link: "/policy"})}, inner: []any{retired}, headers: []string{"Deprecation", "Link"}},
		{name: "a deprecated group and a route that is not yet", outer: []any{retired}, inner: []any{deprecation.New(deprecation.Config{Deprecation: future})}, headers: []string{"Deprecation"}, check: func(t *testing.T, op map[string]any) {
			t.Helper()
			require.NotContains(t, op, "deprecated", "the closest date is the one sent")
		}},
		{name: "a token and the origin", outer: []any{csrf.New()}, inner: []any{csrf.NewCrossOriginProtection()}, params: map[string]bool{"header:X-Csrf-Token": true}, status: fiber.StatusForbidden},
		{name: "two tokens", outer: []any{csrf.New()}, inner: []any{csrf.New(csrf.Config{Extractor: extractors.FromHeader("X-Token")})}, params: map[string]bool{"header:X-Csrf-Token": true, "header:X-Token": true}, status: fiber.StatusForbidden},
		{
			name: "a token and one that a form can hold too", outer: []any{csrf.New()}, status: fiber.StatusForbidden, params: map[string]bool{"header:X-Csrf-Token": true},
			inner: []any{csrf.New(csrf.Config{Extractor: extractors.Chain(extractors.FromHeader("x-csrf-token"), extractors.FromForm("t"))})},
		},
		{name: "a limit and a silent one", outer: []any{limiter.New()}, inner: []any{limiter.New(limiter.Config{DisableHeaders: true})}, headers: []string{"X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset"}, check: func(t *testing.T, op map[string]any) {
			t.Helper()
			require.Contains(t, chainHeaders(t, chainResponses(t, op)["429"]), fiber.HeaderRetryAfter)
		}},
		{name: "two IDs and two times", outer: []any{requestid.New(), responsetime.New()}, inner: []any{requestid.New(requestid.Config{Header: "X-Job"}), responsetime.New(responsetime.Config{Header: "X-Took"})}, headers: []string{"X-Request-ID", "X-Job", "X-Response-Time", "X-Took"}},
		{name: "a key that is required and one that is not", outer: []any{idempotency.New(idempotency.Config{RequireKey: true})}, inner: []any{idempotency.New()}, params: map[string]bool{"header:Idempotency-Key": true}, status: fiber.StatusBadRequest},
		{name: "such keys in a group", outer: []any{combine.Any(idempotency.New(idempotency.Config{RequireKey: true}), idempotency.New())}, inner: []any{passThrough}, params: map[string]bool{"header:Idempotency-Key": false}},
		{name: "one token in every way through a group", outer: []any{combine.Any(csrf.New(), combine.All(passThrough, csrf.New()))}, inner: []any{passThrough}, params: map[string]bool{"header:X-Csrf-Token": true}, status: fiber.StatusForbidden},
		{
			name: "another token in every way through a group", status: fiber.StatusForbidden, params: map[string]bool{"header:X-Csrf-Token": false, "header:X-Token": false},
			outer: []any{combine.Any(csrf.New(), csrf.New(csrf.Config{Extractor: extractors.FromHeader("X-Token")}))}, inner: []any{passThrough},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(tc.outer...)
			app.Post("/x", tc.inner[0], append(tc.inner[1:len(tc.inner):len(tc.inner)], listUsers)...)
			op := modelOperation(t, modelSpec(t, app), "/x", "post")
			params := map[string]bool{}
			for key, param := range chainParams(t, op) {
				required, ok := param["required"].(bool)
				params[key] = ok && required
			}
			if tc.params == nil {
				tc.params = map[string]bool{}
			}
			require.Equal(t, tc.params, params)
			require.ElementsMatch(t, tc.headers, rfKeys(chainHeaders(t, chainResponses(t, op)["200"])))
			if tc.check != nil {
				tc.check(t, op)
			}
			status := cmp.Or(tc.status, fiber.StatusOK)
			require.Contains(t, chainResponses(t, op), strconv.Itoa(status))
			resp := apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/x"), status)
			for _, name := range tc.headers {
				require.NotEmpty(t, resp.Header.Get(name), name)
			}
		})
	}
}

// Test_OpenAPI_DeprecationDatePasses pins that the document of a running app marks a route as deprecated once its date
// has passed, even if nothing else about the app has changed.
func Test_OpenAPI_DeprecationDatePasses(t *testing.T) {
	t.Parallel()
	deprecated := func(app *fiber.App, path string) bool {
		return modelOperation(t, mountedSpec(t, app), path, "get")["deprecated"] != nil
	}
	var app *fiber.App
	var soon time.Time
	for wait := time.Second; ; wait *= 2 { // a slow machine can need longer than that for the first document
		soon = time.Now().Add(wait)
		app = fiber.New()
		app.Get("/later", deprecation.New(deprecation.Config{Deprecation: time.Now().Add(time.Hour)}), listUsers)
		app.Get("/soon", deprecation.New(deprecation.Config{Deprecation: soon}), listUsers)
		app.Use(New())
		if early := deprecated(app, "/soon"); time.Now().Before(soon) {
			require.False(t, early)
			break
		}
	}
	for !deprecated(app, "/soon") { // not require.Eventually, whose goroutine deprecated cannot fail the test from
		require.Less(t, time.Since(soon), 30*time.Second)
		time.Sleep(50 * time.Millisecond)
	}
	require.False(t, deprecated(app, "/later"))
}

// Test_OpenAPI_StrictRouteLeavesOutMiddlewareQueries pins that a strict typed route does not document the query
// parameters of the middleware in front of it, because it refuses every query parameter that its request does not
// declare.
func Test_OpenAPI_StrictRouteLeavesOutMiddlewareQueries(t *testing.T) {
	t.Parallel()
	type filter struct {
		Page int `query:"page"`
	}
	list := func(_ fiber.Ctx, in *filter) (*filter, error) { return in, nil }
	app := fiber.New()
	Learn(app)
	app.Use(func(c fiber.Ctx) error {
		var in struct {
			Debug string `query:"debug"`
		}
		return errors.Join(c.Bind().Query(&in), c.Next())
	})
	Typed(app, fiber.MethodGet, "/strict", list, WithMiddleware(paginate.New()), WithStrict())
	Typed(app, fiber.MethodGet, "/typed", list, WithMiddleware(paginate.New()))
	app.Use(New())
	apptest.Expect(t, app, "/strict?debug=1", fiber.StatusBadRequest)
	spec := mountedSpec(t, app)
	require.ElementsMatch(t, []string{"query:page"}, rfKeys(chainParams(t, modelOperation(t, spec, "/strict", "get"))))
	require.ElementsMatch(t, []string{"query:page", "query:limit", "query:offset", "query:cursor", "query:debug"}, rfKeys(chainParams(t, modelOperation(t, spec, "/typed", "get"))))
	apptest.Expect(t, app, "/strict?page=2", fiber.StatusOK)
	apptest.Expect(t, app, "/strict?limit=5", fiber.StatusBadRequest)
}

// Test_OpenAPI_CrossOriginProtectionOfQuery pins that the origin check, unlike a token, also refuses a QUERY.
func Test_OpenAPI_CrossOriginProtectionOfQuery(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Query("/origin", csrf.NewCrossOriginProtection(), listUsers)
	app.Query("/token", csrf.New(), listUsers)
	spec := modelSpec(t, app, Config{OpenAPIVersion: "3.2.0"})
	require.ElementsMatch(t, []string{"200", "403"}, rfKeys(chainResponses(t, modelOperation(t, spec, "/origin", "query"))))
	require.ElementsMatch(t, []string{"200"}, rfKeys(chainResponses(t, modelOperation(t, spec, "/token", "query"))))
	apptest.Expect(t, app, apptest.Req(fiber.MethodQuery, "/origin", apptest.WithHeader("Sec-Fetch-Site", "cross-site")), fiber.StatusForbidden)
}

// Test_OpenAPI_DeprecationSettings pins that a route behind the deprecation middleware is deprecated once its date has
// passed, and that it documents the configured headers.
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
// reads, with their configured names and defaults, and with their bounds if it refuses other values.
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

// Test_OpenAPI_TitleFromAppName pins that the document and the UI page have the name of the app as their title, unless
// Config.Title is set, and that two apps that share a handler keep their own titles.
func Test_OpenAPI_TitleFromAppName(t *testing.T) {
	t.Parallel()
	shared := New()
	for _, tc := range []struct {
		handler fiber.Handler
		name    string
		app     string
		want    string
	}{
		{name: "an app with a name", handler: shared, app: "Shop <v2>", want: "Shop <v2>"},
		{name: "another app with the same handler", handler: shared, app: "Bank", want: "Bank"},
		{name: "an app without a name", handler: shared, want: "Fiber API"},
		{name: "Config.Title", handler: New(Config{Title: "Public API"}), app: "Shop", want: "Public API"},
		{name: "Config.Title that is the default", handler: New(Config{Title: "Fiber API"}), app: "Shop", want: "Fiber API"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{AppName: tc.app})
			app.Get("/x", listUsers)
			app.Use(tc.handler)
			require.Equal(t, tc.want, requireMap(t, mountedSpec(t, app)["info"])["title"])
			page := apptest.Body(t, apptest.Expect(t, app, "/swagger", fiber.StatusOK))
			require.Contains(t, page, "<title>"+html.EscapeString(tc.want)+" - Swagger UI</title>")
		})
	}
	named := fiber.New(fiber.Config{AppName: "Shop"})
	data, err := Generate(named)
	require.NoError(t, err)
	require.Contains(t, string(data), `"title":"Shop"`)
}

// Test_OpenAPI_TagsFromPaths pins the tags of routes without a group tag: the first segment of the path that names
// something, if at least two operations share it.
func Test_OpenAPI_TagsFromPaths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		register func(app *fiber.App)
		want     map[string][]any // the tags by the path of a GET operation; none for an untagged one
		name     string
		cfg      Config
	}{
		{name: "shared by two paths", register: func(app *fiber.App) {
			app.Get("/api/v1/users", listUsers)
			app.Get("/api/v1/users/:id", listUsers)
			app.Get("/login", listUsers)
			app.Get("/:tenant/orders", listUsers)
			app.Get("/orders/:id", listUsers)
			app.Get("/", listUsers)
		}, want: map[string][]any{
			"/api/v1/users": {"users"}, "/api/v1/users/{id}": {"users"}, "/login": nil, "/{tenant}/orders": {"orders"}, "/orders/{id}": {"orders"}, "/": nil,
		}},
		{name: "shared by two methods", register: func(app *fiber.App) { app.Get("/login", listUsers); app.Post("/login", listUsers) }, want: map[string][]any{"/login": {"login"}}},
		{name: "shared with a group or a declared tag", register: func(app *fiber.App) {
			app.Get("/users", listUsers)
			app.Group("/users").Get("/:id", listUsers)
			app.Get("/carts", listUsers)
			Doc(app.Get("/basket", listUsers)).Tags("carts")
		}, want: map[string][]any{"/users": {"users"}, "/users/{id}": {"users"}, "/carts": {"carts"}, "/basket": {"carts"}}},
		{name: "described in the config", cfg: Config{Tags: []Tag{{Name: "login", Description: "Sign in"}}}, register: func(app *fiber.App) { app.Get("/login", listUsers) }, want: map[string][]any{"/login": {"login"}}},
		{name: "shared by the two paths of one route", register: func(app *fiber.App) { app.Get("/users/:id?", listUsers) }, want: map[string][]any{"/users": {"users"}, "/users/{id}": {"users"}}},
		{name: "not by a route of two hosts, which is one operation", register: func(app *fiber.App) {
			app.Domain("a.example.com").Get("/login", listUsers)
			app.Domain("b.example.com").Get("/login", listUsers)
		}, want: map[string][]any{"/login": nil}},
		{name: "behind other versions", register: func(app *fiber.App) {
			app.Get("/v1beta1/users", listUsers)
			app.Get("/2024-06-01/users", listUsers)
		}, want: map[string][]any{"/v1beta1/users": {"users"}, "/2024-06-01/users": {"users"}}},
		{name: "not by a route that is hidden", register: func(app *fiber.App) {
			app.Get("/users", listUsers)
			Doc(app.Get("/users/:id", listUsers)).Hidden()
		}, want: map[string][]any{"/users": nil}},
		{name: "Defaults win", cfg: Config{Defaults: []Defaults{{PathPrefix: "/", Tags: []string{"all"}}}}, register: func(app *fiber.App) {
			app.Get("/users", listUsers)
			app.Get("/users/:id", listUsers)
		}, want: map[string][]any{"/users": {"all"}, "/users/{id}": {"all"}}},
		{name: "disabled", cfg: Config{DisablePathTags: true}, register: func(app *fiber.App) {
			app.Get("/users", listUsers)
			app.Get("/users/:id", listUsers)
			app.Group("/orders").Name("orders.").Get("/:id", listUsers)
		}, want: map[string][]any{"/users": nil, "/users/{id}": nil, "/orders/{id}": {"orders"}}},
		{name: "disabled together with those of groups", cfg: Config{DisableGroupTags: true}, register: func(app *fiber.App) {
			app.Get("/users", listUsers)
			app.Group("/users").Name("users.").Get("/:id", listUsers)
		}, want: map[string][]any{"/users": nil, "/users/{id}": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			tc.register(app)
			spec := modelSpec(t, app, tc.cfg)
			got := map[string][]any{}
			for path := range tc.want {
				tags, ok := modelOperation(t, spec, path, "get")["tags"].([]any)
				if got[path] = nil; ok {
					got[path] = tags
				}
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// Test_OpenAPI_ProblemDetailsFromTheApp pins that errors are documented as problem details if the app uses
// ProblemErrorHandler, unless the config describes them.
func Test_OpenAPI_ProblemDetailsFromTheApp(t *testing.T) {
	t.Parallel()
	wrapped := func(c fiber.Ctx, err error) error { c.Set("X-Failed", "1"); return ProblemErrorHandler(c, err) }
	for _, tc := range []struct {
		handler fiber.ErrorHandler
		name    string
		want    string // the media type of a failed bind
		cfg     Config
	}{
		{name: "ProblemErrorHandler", handler: ProblemErrorHandler, want: MIMEApplicationProblemJSON},
		{name: "without default media types", handler: ProblemErrorHandler, cfg: Config{DisableDefaultMediaTypes: true}, want: MIMEApplicationProblemJSON},
		{name: "a handler that calls it cannot be seen", handler: wrapped, want: fiber.MIMETextPlainCharsetUTF8},
		{name: "the default handler", want: fiber.MIMETextPlainCharsetUTF8},
		{name: "a schema in the config", handler: ProblemErrorHandler, cfg: Config{ErrorSchema: modelAddress{}}, want: fiber.MIMEApplicationJSON},
		{name: "a media type in the config", handler: ProblemErrorHandler, cfg: Config{ErrorProduces: fiber.MIMETextHTML}, want: fiber.MIMETextHTML},
		{name: "the default media type in the config", handler: ProblemErrorHandler, cfg: Config{ErrorProduces: fiber.MIMETextPlainCharsetUTF8}, want: fiber.MIMETextPlainCharsetUTF8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New(fiber.Config{ErrorHandler: tc.handler})
			Typed(app, fiber.MethodPost, "/x", func(fiber.Ctx, *modelUser) (*modelUser, error) { return &modelUser{}, nil })
			spec := modelSpec(t, app, tc.cfg)
			content := requireMap(t, rfResp(t, spec, "/x", "post", "400")["content"])
			require.Equal(t, []string{tc.want}, rfKeys(content))
			if tc.want == MIMEApplicationProblemJSON {
				require.Equal(t, componentRef("Problem"), requireMap(t, content[tc.want])["schema"])
			}
		})
	}
}

// Test_OpenAPI_ProblemDetailsOverConfigDefault pins that New without a Config also documents errors in the format of
// the app, unless ConfigDefault has a schema for them.
//
// conventions:ignore parallel: it sets ConfigDefault, which every test that calls New() without a Config reads
func Test_OpenAPI_ProblemDetailsOverConfigDefault(t *testing.T) {
	saved := ConfigDefault
	t.Cleanup(func() { ConfigDefault = saved })
	for _, tc := range []struct {
		name string
		want string // the schema of a failed bind
		set  Config
	}{
		{name: "nothing", want: "Problem"},
		{name: "problem details", set: Config{ProblemDetails: true}, want: "Problem"},
		{name: "a schema", set: Config{ErrorSchema: modelAddress{}}, want: "modelAddress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ConfigDefault.ProblemDetails, ConfigDefault.ErrorSchema = tc.set.ProblemDetails, tc.set.ErrorSchema
			app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
			Typed(app, fiber.MethodPost, "/x", func(fiber.Ctx, *modelUser) (*modelUser, error) { return &modelUser{}, nil })
			app.Use(New())
			content := requireMap(t, rfResp(t, mountedSpec(t, app), "/x", "post", "400")["content"])
			require.Len(t, content, 1)
			for mediaType, entry := range content {
				require.Equal(t, componentRef(tc.want), requireMap(t, entry)["schema"], mediaType)
			}
		})
	}
}

// Test_OpenAPI_ProblemDetailsAndRefusals pins that a refusal that a middleware writes itself, as text, is not
// documented as the problem details of the app's error handler, unless the config says that every error is one.
func Test_OpenAPI_ProblemDetailsAndRefusals(t *testing.T) {
	t.Parallel()
	valid := func(fiber.Ctx, string) (bool, error) { return true, nil }
	hangs := make(chan struct{})
	t.Cleanup(func() { close(hangs) })
	late := func(fiber.Ctx) error { <-hangs; return nil }
	returns := func(err error) fiber.Handler { return func(fiber.Ctx) error { return err } }
	text, problem := fiber.MIMETextPlainCharsetUTF8, MIMEApplicationProblemJSON
	for _, tc := range []struct {
		handler fiber.Handler
		behind  fiber.Handler // the handler behind it, passThrough when nil
		name    string
		want    string // the media type of the answer to the request below
		also    string // the media type of another possible answer
		before  int    // how many requests are let through before one is refused
		status  int
	}{
		{name: "keyauth", handler: chainKeyAuth(), status: fiber.StatusUnauthorized, want: text},
		{name: "keyauth, by the app", status: fiber.StatusUnauthorized, want: problem, handler: keyauth.New(keyauth.Config{
			Validator: valid, ErrorHandler: func(fiber.Ctx, error) error { return fiber.ErrUnauthorized },
		})},
		{name: "keyauth, by its own handler", status: fiber.StatusUnauthorized, want: text, handler: keyauth.New(keyauth.Config{
			Validator: valid, ErrorHandler: keyauth.ConfigDefault.ErrorHandler,
		})},
		{name: "basicauth", handler: chainBasicAuth(), status: fiber.StatusUnauthorized, want: text},
		{name: "basicauth, by the app", handler: basicauth.New(basicauth.Config{Unauthorized: returns(fiber.ErrUnauthorized)}), status: fiber.StatusUnauthorized, want: problem},
		{name: "limiter", handler: limiter.New(limiter.Config{Max: 1}), before: 1, status: fiber.StatusTooManyRequests, want: text},
		{name: "limiter, by the app", handler: limiter.New(limiter.Config{Max: 1, LimitReached: returns(fiber.ErrTooManyRequests)}), before: 1, status: fiber.StatusTooManyRequests, want: problem},
		{name: "two keys, one by the app", behind: chainKeyAuth(), status: fiber.StatusUnauthorized, want: problem, also: text, handler: keyauth.New(keyauth.Config{
			Validator: valid, ErrorHandler: func(fiber.Ctx, error) error { return fiber.ErrUnauthorized },
		})},
		{name: "timeout", handler: timeout.New(late, timeout.Config{Timeout: time.Millisecond}), status: fiber.StatusServiceUnavailable, want: text, also: problem},
		{name: "timeout, which sends the error of OnTimeout itself", status: fiber.StatusServiceUnavailable, want: text, also: problem, handler: timeout.New(late, timeout.Config{
			Timeout: time.Millisecond, OnTimeout: returns(fiber.ErrServiceUnavailable),
		})},
		{name: "timeout of what the handler calls", status: fiber.StatusServiceUnavailable, want: problem, also: text, handler: timeout.New(returns(context.DeadlineExceeded), timeout.Config{Timeout: time.Minute})},
		{name: "csrf, which leaves it to the app", handler: csrf.New(), status: fiber.StatusForbidden, want: problem},
		{name: "paginate, which leaves it to the app", handler: paginate.New(), status: fiber.StatusBadRequest, want: problem},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			newApp := func() *fiber.App {
				app := fiber.New(fiber.Config{ErrorHandler: ProblemErrorHandler})
				handlers := []any{passThrough, func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) }}
				if tc.behind != nil {
					handlers[0] = tc.behind
				}
				app.Post("/x", tc.handler, handlers...)
				Doc(app.Post("/declared", tc.handler, handlers...)).Errors(tc.status)
				Doc(app.Post("/described", tc.handler, handlers...)).Response(tc.status, "Refused")
				return app
			}
			mediaTypes := func(cfg Config, path string) []string {
				responses := chainResponses(t, modelOperation(t, modelSpec(t, newApp(), cfg), path, "post"))
				return rfKeys(requireMap(t, requireMap(t, responses[strconv.Itoa(tc.status)])["content"]))
			}
			want := []string{tc.want}
			if tc.also != "" {
				want = append(want, tc.also)
			}
			require.ElementsMatch(t, want, mediaTypes(Config{}, "/x"))
			if !slices.Contains(want, problem) {
				want = append(want, problem) // the route declares that it answers with this status too
			}
			for _, path := range []string{"/declared", "/described"} {
				require.ElementsMatch(t, want, mediaTypes(Config{}, path), path)
				require.Equal(t, []string{problem}, mediaTypes(Config{ProblemDetails: true}, path), "the config says so")
			}

			// The answer has to match the document.
			app := newApp()
			for range tc.before {
				apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/x"), fiber.StatusOK)
			}
			resp := apptest.Expect(t, app, apptest.Req(fiber.MethodPost, "/x?cursor=@@"), tc.status)
			require.Equal(t, tc.want, resp.Header.Get(fiber.HeaderContentType))
		})
	}
	jwt := routeFacts{links: []chainLink{{kind: kindJWT}}, chain: 1 << kindJWT}
	own, byApp := jwt.refusals("401")
	require.Equal(t, []string{text}, own, "contrib/jwt answers with text, and cannot say when it does not")
	require.False(t, byApp)
}
