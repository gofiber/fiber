package proxy

import (
	"net/http"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
)

func Test_JoinUpstreamPath_QueryMerge(t *testing.T) {
	t.Parallel()
	baseWithQuery := proxyTestParseUpstream(t, "http://upstream.example/api?version=1")
	baseWithoutQuery := proxyTestParseUpstream(t, "http://upstream.example/api")

	t.Run("default replaces the base query with the client query", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "http://upstream.example/api?version=1", joinUpstreamPath(baseWithQuery, ""))
		require.Equal(t, "http://upstream.example/api/items", joinUpstreamPath(baseWithQuery, "/items"))
		require.Equal(t, "http://upstream.example/api/items?filter=active", joinUpstreamPath(baseWithQuery, "/items?filter=active"))
		require.Equal(t, "http://upstream.example/api/items?version=2", joinUpstreamPath(baseWithQuery, "/items?version=2"))
		require.Equal(t, "http://upstream.example/api/%25zz", joinUpstreamPath(baseWithQuery, "/%zz"))
		require.Equal(t, "http://upstream.example/api/%25zz?filter=a", joinUpstreamPath(baseWithQuery, "/%zz?filter=a"))
		require.Equal(t, "http://upstream.example/api/items?x=%00", joinUpstreamPath(baseWithQuery, "/items?x=\x00"))
		require.Equal(t, "http://upstream.example/api/items?filter=active", joinUpstreamPath(baseWithoutQuery, "/items?filter=active"))

		withMarker := proxyTestParseUpstream(t, "http://upstream.example/api?")
		require.Equal(t, "http://upstream.example/api?", joinUpstreamPath(withMarker, ""))
		require.Equal(t, "http://upstream.example/api/items?", joinUpstreamPath(withMarker, "/items"))
		require.Equal(t, "http://upstream.example/api/items?", joinUpstreamPath(withMarker, "/items?"))
		require.Equal(t, "http://upstream.example/api/%25zz?", joinUpstreamPath(withMarker, "/%zz"))
	})

	t.Run("allowQueryMerge merges upstream base query with client query", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "http://upstream.example/api/items?version=1", joinUpstreamPathWithPolicy(baseWithQuery, "/items", true))
		require.Equal(t, "http://upstream.example/api/items?version=1&filter=active", joinUpstreamPathWithPolicy(baseWithQuery, "/items?filter=active", true))
		require.Equal(t, "http://upstream.example/api/items?version=1&version=2", joinUpstreamPathWithPolicy(baseWithQuery, "/items?version=2", true))
		require.Equal(t, "http://upstream.example/api/items?version=1#section", joinUpstreamPathWithPolicy(baseWithQuery, "/items#section", true))
		require.Equal(t, "http://upstream.example/api/items?version=1&filter=active#top", joinUpstreamPathWithPolicy(baseWithQuery, "/items?filter=active#top", true))
		require.Equal(t, "http://upstream.example/api/%25zz?version=1", joinUpstreamPathWithPolicy(baseWithQuery, "/%zz", true))
		require.Equal(t, "http://upstream.example/api/%25zz?version=1&filter=a", joinUpstreamPathWithPolicy(baseWithQuery, "/%zz?filter=a", true))
		require.Equal(t, "http://upstream.example/api/items?version=1&x=%00", joinUpstreamPathWithPolicy(baseWithQuery, "/items?x=\x00", true))
		require.Equal(t, "http://upstream.example/api/items?filter=active", joinUpstreamPathWithPolicy(baseWithoutQuery, "/items?filter=active", true))
	})

	t.Run("escapeRawQuery escapes unsafe bytes and stray percents while keeping valid escapes", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "q=hello%20world&discount=10%25&keep=%20", escapeRawQuery("q=hello world&discount=10%&keep=%20"))
		require.Equal(t, "trailing=%25", escapeRawQuery("trailing=%"))
		require.Equal(t, "bad=%25zz&ok=%2F", escapeRawQuery("bad=%zz&ok=%2F"))
	})
}

// conventions:ignore parallel: mutates package-global security policy via withSecurityPolicyForTest
func Test_Forward_UpstreamQueryMerge(t *testing.T) {
	upstreamURL := echoTarget(t)

	tests := []struct {
		handler         func() fiber.Handler
		req             *http.Request
		name            string
		wantBody        string
		allowQueryMerge bool
	}{
		{
			name:     "DomainForward default drops base query without client query",
			handler:  func() fiber.Handler { return DomainForward("api.example.com", upstreamURL+"/api?version=1") },
			req:      apptest.Req(fiber.MethodGet, "/items", apptest.WithHost("api.example.com")),
			wantBody: "/api/items",
		},
		{
			name:     "DomainForward default replaces base query with client query",
			handler:  func() fiber.Handler { return DomainForward("api.example.com", upstreamURL+"/api?version=1") },
			req:      apptest.Req(fiber.MethodGet, "/items?version=2", apptest.WithHost("api.example.com")),
			wantBody: "/api/items?version=2",
		},
		{
			name:            "DomainForward AllowQueryMerge preserves base query without client query",
			handler:         func() fiber.Handler { return DomainForward("api.example.com", upstreamURL+"/api?version=1") },
			allowQueryMerge: true,
			req:             apptest.Req(fiber.MethodGet, "/items", apptest.WithHost("api.example.com")),
			wantBody:        "/api/items?version=1",
		},
		{
			name:            "DomainForward AllowQueryMerge merges base and client queries",
			handler:         func() fiber.Handler { return DomainForward("api.example.com", upstreamURL+"/api?version=1") },
			allowQueryMerge: true,
			req:             apptest.Req(fiber.MethodGet, "/items?filter=active", apptest.WithHost("api.example.com")),
			wantBody:        "/api/items?version=1&filter=active",
		},
		{
			name:            "DomainForward AllowQueryMerge keeps duplicate key with base value first",
			handler:         func() fiber.Handler { return DomainForward("api.example.com", upstreamURL+"/api?version=1") },
			allowQueryMerge: true,
			req:             apptest.Req(fiber.MethodGet, "/items?version=2", apptest.WithHost("api.example.com")),
			wantBody:        "/api/items?version=1&version=2",
		},
		{
			name: "DomainForward AllowQueryMerge escapes raw spaces and stray percents in base query",
			handler: func() fiber.Handler {
				return DomainForward("api.example.com", upstreamURL+"/search?q=hello world&discount=10%&ok=%20")
			},
			allowQueryMerge: true,
			req:             apptest.Req(fiber.MethodGet, "/items?page=2", apptest.WithHost("api.example.com")),
			wantBody:        "/search/items?q=hello%20world&discount=10%25&ok=%20&page=2",
		},
		{
			name:     "BalancerForward default replaces base query with client query",
			handler:  func() fiber.Handler { return BalancerForward([]string{upstreamURL + "/v1?format=json"}) },
			req:      apptest.Req(fiber.MethodGet, "/orders?status=open"),
			wantBody: "/v1/orders?status=open",
		},
		{
			name:            "BalancerForward AllowQueryMerge merges base and client queries",
			handler:         func() fiber.Handler { return BalancerForward([]string{upstreamURL + "/v1?format=json"}) },
			allowQueryMerge: true,
			req:             apptest.Req(fiber.MethodGet, "/orders?status=open"),
			wantBody:        "/v1/orders?format=json&status=open",
		},
		{
			name:            "BalancerForward AllowQueryMerge escapes raw spaces and stray percents in base query",
			handler:         func() fiber.Handler { return BalancerForward([]string{upstreamURL + "/v1?q=a b&d=10%"}) },
			allowQueryMerge: true,
			req:             apptest.Req(fiber.MethodGet, "/orders?page=2"),
			wantBody:        "/v1/orders?q=a%20b&d=10%25&page=2",
		},
		{
			name:            "BalancerForward AllowQueryMerge keeps duplicate key with base value first",
			handler:         func() fiber.Handler { return BalancerForward([]string{upstreamURL + "/v1?format=json"}) },
			allowQueryMerge: true,
			req:             apptest.Req(fiber.MethodGet, "/orders?format=xml"),
			wantBody:        "/v1/orders?format=json&format=xml",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			policy := DefaultSecurityPolicy()
			policy.AllowPrivateIPs = true
			policy.AllowQueryMerge = tc.allowQueryMerge
			withSecurityPolicyForTest(t, policy)

			app := fiber.New()
			app.Use(tc.handler())

			apptest.ExpectBody(t, app, tc.req, fiber.StatusOK, tc.wantBody)
		})
	}
}
