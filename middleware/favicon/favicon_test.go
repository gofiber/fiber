package favicon

import (
	"bufio"
	"bytes"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
)

func Test_Middleware_Favicon(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(_ fiber.Ctx) error { return nil })

	// A path other than the favicon's passes through the middleware.
	apptest.Expect(t, app, "/", fiber.StatusOK)
	apptest.Expect(t, app, "/favicon.ico", fiber.StatusNoContent)
	apptest.Expect(t, app, apptest.Req(fiber.MethodOptions, "/favicon.ico"), fiber.StatusOK)
	resp := apptest.Expect(t, app, apptest.Req(fiber.MethodPut, "/favicon.ico"), fiber.StatusMethodNotAllowed)
	require.Equal(t, "GET, HEAD, OPTIONS", resp.Header.Get(fiber.HeaderAllow))
}

func Test_Middleware_Favicon_Panics(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "favicon.ico"), bytes.Repeat([]byte("a"), 11), 0o600))

	tests := []struct {
		name   string
		config Config
	}{
		{name: "file not found", config: Config{File: "non-exist.ico"}},
		{name: "file larger than MaxBytes", config: Config{File: filepath.Join(dir, "favicon.ico"), MaxBytes: 10}},
		{name: "file in the FileSystem larger than MaxBytes", config: Config{File: "favicon.ico", FileSystem: os.DirFS(dir), MaxBytes: 10}},
		{name: "data larger than MaxBytes", config: Config{Data: bytes.Repeat([]byte("a"), 11), MaxBytes: 10}},
		// mime.ParseMediaType accepts a lone token, which is no media type; New checks it without an icon too.
		{name: "content type without a subtype", config: Config{ContentType: "svg"}},
		{
			name:   "content type with an invalid parameter",
			config: Config{Data: []byte("icon"), ContentType: "image/svg+xml; charset"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Panics(t, func() { fiber.New().Use(New(tc.config)) }, "should catch panic")
		})
	}
}

func Test_Middleware_Favicon_Serves(t *testing.T) {
	t.Parallel()
	const dir, file, year = "../../.github/testdata", "../../.github/testdata/favicon.ico", "public, max-age=31536000"
	const xIcon = "image/x-icon"
	const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><circle cx="8" cy="8" r="7"/></svg>`
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	tmp := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "favicon.svg"), []byte(svg), 0o600))
	icons := fstest.MapFS{
		"favicon.svg":  {Data: []byte(svg)},
		"favicon.html": {Data: []byte(svg)},
		"favicon.svgz": {Data: []byte("\x1f\x8b\x08\x00\x00\x00\x00\x00")}, // gzip
	}

	tests := []struct {
		name         string
		target       string
		contentType  string
		cacheControl string // not checked when empty
		config       Config
	}{
		{"file", "/favicon.ico", xIcon, year, Config{File: file}},
		{"custom URL", "/favicon.svg", xIcon, "", Config{File: file, URL: "/favicon.svg"}},
		{"data", "/favicon.ico", xIcon, year, Config{Data: data}},
		{"file system", "/favicon.ico", xIcon, year, Config{File: "favicon.ico", FileSystem: os.DirFS(dir)}},
		{
			"custom cache control", "/favicon.ico", xIcon, "public, max-age=100",
			Config{CacheControl: "public, max-age=100", File: file},
		},
		// File's extension decides first, when it names an image type; .svgz would need Content-Encoding.
		{"svg file on disk", "/favicon.ico", "image/svg+xml", "", Config{File: filepath.Join(tmp, "favicon.svg")}},
		{"svg file in FileSystem", "/favicon.ico", "image/svg+xml", "", Config{File: "favicon.svg", FileSystem: icons}},
		{"svgz file", "/favicon.ico", xIcon, "", Config{File: "favicon.svgz", FileSystem: icons}},
		{
			"file with an extension of another type", "/favicon.svg", "image/svg+xml", "",
			Config{File: "favicon.html", FileSystem: icons, URL: "/favicon.svg"},
		},
		// Then the bytes of a raster image, then the URL's extension, when it names an image type.
		{"png data", "/favicon.ico", "image/png", "", Config{Data: png}},
		{"ico data at an svg URL", "/favicon.svg", xIcon, "", Config{Data: data, URL: "/favicon.svg"}},
		{"svg data at an svg URL", "/favicon.svg", "image/svg+xml", "", Config{Data: []byte(svg), URL: "/favicon.svg"}},
		{
			"svg data at a URL of unknown type", "/favicon.foo", xIcon, "",
			Config{Data: []byte(svg), URL: "/favicon.foo"},
		},
		// Data is served in place of File, so File's extension does not count.
		{"data and file", "/favicon.ico", xIcon, "", Config{Data: data, File: "favicon.svg"}},
		// ContentType overrides all of it, parameters included.
		{
			"content type", "/favicon.ico", "image/svg+xml; charset=utf-8", "",
			Config{Data: []byte(svg), ContentType: "image/svg+xml; charset=utf-8"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Use(New(tc.config))
			app.Get("/", func(_ fiber.Ctx) error { return nil })

			resp := apptest.Expect(t, app, tc.target, fiber.StatusOK)
			require.Equal(t, tc.contentType, resp.Header.Get(fiber.HeaderContentType))
			if tc.cacheControl != "" {
				require.Equal(t, tc.cacheControl, resp.Header.Get(fiber.HeaderCacheControl), "CacheControl Control")
			}
		})
	}
}

func Benchmark_Middleware_Favicon(b *testing.B) {
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(_ fiber.Ctx) error { return nil })
	handler := app.Handler()

	c := &fasthttp.RequestCtx{}
	c.Request.SetRequestURI("/")

	b.ReportAllocs()
	for b.Loop() {
		handler(c)
	}
}

func Test_Favicon_Next(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{Next: func(_ fiber.Ctx) bool { return true }}))

	apptest.Expect(t, app, "/", fiber.StatusNotFound)
}

func Test_Favicon_MaxBytes_MaxInt64(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New(Config{File: "../../.github/testdata/favicon.ico", MaxBytes: math.MaxInt64}))

	resp := apptest.Expect(t, app, "/favicon.ico", fiber.StatusOK)
	body := apptest.BodyBytes(t, resp)
	require.NotEmpty(t, body)
}

func Test_Favicon_RefusedRequestCarriesNoCacheControl(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{BodyLimit: 16})
	app.Use(New(Config{Data: []byte("icon")}))

	conn := apptest.Dial(t, apptest.Serve(t, app, fiber.ListenConfig{DisableStartupMessage: true}))
	_, err := conn.Write([]byte("GET /favicon.ico HTTP/1.1\r\nHost: example.com\r\nContent-Length: 99999\r\n\r\n"))
	require.NoError(t, err)

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.Equal(t, "Request Entity Too Large", apptest.Body(t, resp))
	require.Equal(t, fiber.StatusRequestEntityTooLarge, resp.StatusCode)
	require.Empty(t, resp.Header.Get(fiber.HeaderCacheControl))
}

func Test_Favicon_KeepsAnEarlierCacheControl(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, "private")
		return c.Next()
	}, New(Config{Data: []byte("icon")}))
	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/favicon.ico", http.NoBody))
	require.NoError(t, err)
	require.Equal(t, []string{"private"}, resp.Header.Values(fiber.HeaderCacheControl))
}

// Test_Favicon_AppendInFront pins that a middleware that appends to the body does not write into the icon's memory,
// which all requests share.
func Test_Favicon_AppendInFront(t *testing.T) {
	t.Parallel()
	var bodies [][]byte
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		bodies = append(bodies, append(c.Response().Body(), c.Query("user")...))
		return err
	}, New(Config{Data: append(make([]byte, 0, 64), "icon"...)})) // os.ReadFile leaves room behind the content as well
	apptest.Expect(t, app, "/favicon.ico?user=a", fiber.StatusOK)
	apptest.Expect(t, app, "/favicon.ico?user=b", fiber.StatusOK)
	require.Equal(t, "icona iconb", string(bytes.Join(bodies, []byte(" "))))
}
