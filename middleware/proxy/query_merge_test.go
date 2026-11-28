package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/stretchr/testify/require"
)

func Test_JoinUpstreamPath_QueryMerge(t *testing.T) {
	t.Parallel()
	baseWithQuery, err := url.Parse("http://upstream.example/api?version=1")
	require.NoError(t, err)

	baseWithoutQuery, err := url.Parse("http://upstream.example/api")
	require.NoError(t, err)

	t.Run("default merges upstream base query with client query", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "http://upstream.example/api/items?version=1", joinUpstreamPath(baseWithQuery, "/items"))
		require.Equal(t, "http://upstream.example/api/items?version=1&filter=active", joinUpstreamPath(baseWithQuery, "/items?filter=active"))
		require.Equal(t, "http://upstream.example/api/items?version=1&version=2", joinUpstreamPath(baseWithQuery, "/items?version=2"))
		require.Equal(t, "http://upstream.example/api/items?version=1#section", joinUpstreamPath(baseWithQuery, "/items#section"))
		require.Equal(t, "http://upstream.example/api/items?version=1&filter=active#top", joinUpstreamPath(baseWithQuery, "/items?filter=active#top"))
		require.Equal(t, "http://upstream.example/api/%25zz?version=1", joinUpstreamPath(baseWithQuery, "/%zz"))
		require.Equal(t, "http://upstream.example/api/items?filter=active", joinUpstreamPath(baseWithoutQuery, "/items?filter=active"))
	})

	t.Run("disableQueryMerge keeps legacy client-replaces-base behavior", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "http://upstream.example/api", joinUpstreamPathWithPolicy(baseWithQuery, "", true))
		require.Equal(t, "http://upstream.example/api/items", joinUpstreamPathWithPolicy(baseWithQuery, "/items", true))
		require.Equal(t, "http://upstream.example/api/items?filter=active", joinUpstreamPathWithPolicy(baseWithQuery, "/items?filter=active", true))
		require.Equal(t, "http://upstream.example/api/items?version=2", joinUpstreamPathWithPolicy(baseWithQuery, "/items?version=2", true))
		require.Equal(t, "http://upstream.example/api/%25zz", joinUpstreamPathWithPolicy(baseWithQuery, "/%zz", true))
		require.Equal(t, "http://upstream.example/api/items?filter=active", joinUpstreamPathWithPolicy(baseWithoutQuery, "/items?filter=active", true))

		withMarker, err := url.Parse("http://upstream.example/api?")
		require.NoError(t, err)
		require.Equal(t, "http://upstream.example/api", joinUpstreamPathWithPolicy(withMarker, "", true))
		require.Equal(t, "http://upstream.example/api/items?", joinUpstreamPathWithPolicy(withMarker, "/items", true))
		require.Equal(t, "http://upstream.example/api/items?", joinUpstreamPathWithPolicy(withMarker, "/items?", true))
		require.Equal(t, "http://upstream.example/api/%25zz?", joinUpstreamPathWithPolicy(withMarker, "/%zz", true))
	})
}

// conventions:ignore parallel: mutates package-global security policy via withSecurityPolicyForTest
func Test_Forward_UpstreamQueryMerge(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.URL.RequestURI())
	}))
	t.Cleanup(upstream.Close)

	tests := []struct {
		name              string
		handler           func() fiber.Handler
		disableQueryMerge bool
		req               *http.Request
		wantBody          string
	}{
		{
			name:     "DomainForward preserves base query without client query",
			handler:  func() fiber.Handler { return DomainForward("api.example.com", upstream.URL+"/api?version=1") },
			req:      apptest.Req(fiber.MethodGet, "/items", apptest.WithHost("api.example.com")),
			wantBody: "/api/items?version=1",
		},
		{
			name:     "DomainForward merges base and client queries",
			handler:  func() fiber.Handler { return DomainForward("api.example.com", upstream.URL+"/api?version=1") },
			req:      apptest.Req(fiber.MethodGet, "/items?filter=active", apptest.WithHost("api.example.com")),
			wantBody: "/api/items?version=1&filter=active",
		},
		{
			name:     "DomainForward keeps duplicate key with base value first",
			handler:  func() fiber.Handler { return DomainForward("api.example.com", upstream.URL+"/api?version=1") },
			req:      apptest.Req(fiber.MethodGet, "/items?version=2", apptest.WithHost("api.example.com")),
			wantBody: "/api/items?version=1&version=2",
		},
		{
			name:     "DomainForward escapes raw spaces in base query",
			handler:  func() fiber.Handler { return DomainForward("api.example.com", upstream.URL+"/search?q=hello world") },
			req:      apptest.Req(fiber.MethodGet, "/items?page=2", apptest.WithHost("api.example.com")),
			wantBody: "/search/items?q=hello%20world&page=2",
		},
		{
			name:              "DomainForward DisableQueryMerge drops base query without client query",
			handler:           func() fiber.Handler { return DomainForward("api.example.com", upstream.URL+"/api?version=1") },
			disableQueryMerge: true,
			req:               apptest.Req(fiber.MethodGet, "/items", apptest.WithHost("api.example.com")),
			wantBody:          "/api/items",
		},
		{
			name:              "DomainForward DisableQueryMerge replaces base query with client query",
			handler:           func() fiber.Handler { return DomainForward("api.example.com", upstream.URL+"/api?version=1") },
			disableQueryMerge: true,
			req:               apptest.Req(fiber.MethodGet, "/items?version=2", apptest.WithHost("api.example.com")),
			wantBody:          "/api/items?version=2",
		},
		{
			name:     "BalancerForward merges base and client queries",
			handler:  func() fiber.Handler { return BalancerForward([]string{upstream.URL + "/v1?format=json"}) },
			req:      apptest.Req(fiber.MethodGet, "/orders?status=open"),
			wantBody: "/v1/orders?format=json&status=open",
		},
		{
			name:     "BalancerForward keeps duplicate key with base value first",
			handler:  func() fiber.Handler { return BalancerForward([]string{upstream.URL + "/v1?format=json"}) },
			req:      apptest.Req(fiber.MethodGet, "/orders?format=xml"),
			wantBody: "/v1/orders?format=json&format=xml",
		},
		{
			name:              "BalancerForward DisableQueryMerge replaces base query with client query",
			handler:           func() fiber.Handler { return BalancerForward([]string{upstream.URL + "/v1?format=json"}) },
			disableQueryMerge: true,
			req:               apptest.Req(fiber.MethodGet, "/orders?status=open"),
			wantBody:          "/v1/orders?status=open",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			policy := DefaultSecurityPolicy()
			policy.AllowPrivateIPs = true
			policy.DisableQueryMerge = tc.disableQueryMerge
			withSecurityPolicyForTest(t, policy)

			app := fiber.New()
			app.Use(tc.handler())

			apptest.ExpectBody(t, app, tc.req, fiber.StatusOK, tc.wantBody)
		})
	}
}
