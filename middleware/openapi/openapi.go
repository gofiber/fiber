package openapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	htemplate "html/template"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/appconfig"
	"github.com/gofiber/fiber/v3/internal/etag"
	"github.com/gofiber/fiber/v3/internal/headerlookup"
	"github.com/gofiber/fiber/v3/internal/muxpattern"
	"github.com/gofiber/fiber/v3/internal/urlnorm"
	"github.com/gofiber/utils/v2"
)

type segmentEqual = func(a, b string) bool

type appEquality struct {
	app   weak.Pointer[fiber.App]
	equal segmentEqual
}

const maxCachedEntries = 32

type appCache struct {
	uiPages  map[string]cachedBody
	specErr  error
	specEnds time.Time // when specBody expires even if the app has not changed; zero for never
	specBody cachedBody
	specRev  documentRevision
	// specMu and uiMu serialize the builds of one app, so a slow spec build holds up neither another app's
	// requests nor the same app's UI page.
	specMu sync.Mutex
	uiMu   sync.Mutex
}

// documentRevision identifies what a cached document was built from: the routes of the app and what was learned for
// them.
type documentRevision struct {
	routes  uint64
	learned uint64
}

type cachedBody struct {
	etag string
	data []byte
}

func newCachedBody(data []byte) cachedBody {
	sum := sha256.Sum256(data)
	return cachedBody{data: data, etag: `"` + hex.EncodeToString(sum[:16]) + `"`}
}

// send writes the body with its entity tag. An If-Match that does not name the tag is answered with 412, and then a
// matching If-None-Match with 304 (RFC 9110 Section 13.2.2).
func (b cachedBody) send(c fiber.Ctx, contentType string) error {
	c.Set(fiber.HeaderETag, b.etag)
	c.Set(fiber.HeaderCacheControl, "no-cache")
	if match := headerlookup.Combined(c, fiber.HeaderIfMatch); match != "" && !etag.Wildcard(match) && !etag.AnyStrongMatch(match, b.etag) {
		return c.Status(fiber.StatusPreconditionFailed).Send(nil)
	}
	c.Set(fiber.HeaderContentType, contentType)
	// The status first: Fresh answers only for a 2xx, and an earlier middleware may have set another.
	c.Status(fiber.StatusOK)
	if c.Fresh() {
		return c.SendStatus(fiber.StatusNotModified)
	}
	return c.Send(b.data)
}

// New creates a new middleware handler that serves the generated OpenAPI specification.
func New(config ...Config) fiber.Handler {
	cfg := configDefault(config...)

	var (
		cacheMu sync.Mutex
		caches  = make(map[weak.Pointer[fiber.App]]*appCache)
	)

	// cacheFor drops the caches of collected apps and, past the bound, an arbitrary entry.
	cacheFor := func(app *fiber.App) *appCache {
		cacheMu.Lock()
		defer cacheMu.Unlock()

		key := weak.Make(app)
		cache, ok := caches[key]
		if !ok {
			cache = &appCache{uiPages: make(map[string]cachedBody)}
			if len(caches) >= maxCachedEntries {
				for stale := range caches {
					if stale.Value() == nil {
						delete(caches, stale)
					}
				}
			}
			if len(caches) >= maxCachedEntries {
				for evicted := range caches {
					delete(caches, evicted)
					break
				}
			}
			caches[key] = cache
		}
		return cache
	}

	specBytes := func(app *fiber.App) (cachedBody, error) {
		cache := cacheFor(app)
		cache.specMu.Lock()
		defer cache.specMu.Unlock()

		// Read before the build: a route or a bind that arrives during it builds the document again next time.
		rev := documentRevision{routes: app.RoutesRevision(), learned: learnedRevision(app)}
		outdated := !cache.specEnds.IsZero() && !time.Now().Before(cache.specEnds)
		if (cache.specBody.data == nil && cache.specErr == nil) || cache.specRev != rev || outdated {
			// Failures are cached too, so a broken spec is not rebuilt on every request.
			data, ends, err := buildDocument(app, &cfg, learnedSnapshot(app))
			cache.specBody, cache.specErr, cache.specRev, cache.specEnds = cachedBody{}, err, rev, ends
			if err == nil {
				cache.specBody = newCachedBody(data)
			}
		}
		return cache.specBody, cache.specErr
	}

	uiBytes := func(app *fiber.App, targetPath, redirectPath string) (cachedBody, error) {
		key := targetPath + "\x00" + redirectPath
		cache := cacheFor(app)
		cache.uiMu.Lock()
		defer cache.uiMu.Unlock()

		if body, ok := cache.uiPages[key]; ok {
			return body, nil
		}
		data, err := buildSwaggerUIPage(targetPath, redirectPath, cfg.forApp(app), app.Config().JSONEncoder)
		if err != nil {
			return cachedBody{}, fmt.Errorf("openapi: build swagger ui page: %w", err)
		}
		body := newCachedBody(data)
		if len(cache.uiPages) >= maxCachedEntries {
			// Keys derive from the request path (attacker-controlled); drop all rather than let junk pin the cache.
			clear(cache.uiPages)
		}
		cache.uiPages[key] = body
		return body, nil
	}

	specPath := utils.TrimRight(normalizedPath(cfg.Path), '/')
	uiPath := utils.TrimRight(normalizedPath(cfg.UIPath), '/')
	uiOn := !cfg.DisableUI
	oauthOn := uiOn && cfg.OAuth2RedirectPath != ""
	oauthPath := utils.TrimRight(normalizedPath(cfg.OAuth2RedirectPath), '/')
	oauthBody := newCachedBody([]byte(oauth2RedirectPage))

	var lastEquality atomic.Pointer[appEquality]
	equalityFor := func(app *fiber.App) func(a, b string) bool {
		if e := lastEquality.Load(); e != nil && e.app.Value() == app {
			return e.equal
		}
		appCfg := app.Config()
		equal := segmentEqualFor(&appCfg)
		lastEquality.Store(&appEquality{app: weak.Make(app), equal: equal})
		return equal
	}

	return func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		if c.Method() != fiber.MethodGet && c.Method() != fiber.MethodHead {
			return c.Next()
		}

		rawPath := c.Path()
		request := utils.TrimRight(rawPath, '/')
		// Under StrictRouting "/openapi.json/" is a different route; leave it to the app.
		if request != "" && len(request) != len(rawPath) && c.App().Config().StrictRouting {
			return c.Next()
		}
		route := c.Route()
		isMiddleware := route != nil && route.IsMiddleware()

		// Fast path: most prefix-mounted requests match neither target.
		mayServe := mayEndWith(request, specPath) || (uiOn && mayEndWith(request, uiPath)) || (oauthOn && mayEndWith(request, oauthPath))
		if isMiddleware && !mayServe {
			return c.Next()
		}

		equal := equalityFor(c.App())
		serves := hasSuffix(request, specPath, equal) || (uiOn && hasSuffix(request, uiPath, equal)) || (oauthOn && hasSuffix(request, oauthPath, equal))
		if isMiddleware && !serves {
			return c.Next()
		}

		targets := resolveTargets(c, specPath, uiPath, equal)
		targets.uiOK = targets.uiOK && uiOn

		switch {
		// Before the spec: on its own exact route, the redirect page would otherwise read as the document.
		case oauthOn && hasSuffix(request, oauthPath, equal) && resolveTargets(c, specPath, oauthPath, equal).isUI(request, equal):
			return oauthBody.send(c, fiber.MIMETextHTMLCharsetUTF8)
		case targets.specOK && equal(request, targets.spec):
			body, err := specBytes(c.App())
			if err != nil {
				return err
			}
			return body.send(c, fiber.MIMEApplicationJSONCharsetUTF8)
		case targets.uiOK && equal(request, targets.ui):
			// A rooted path: "//host/..." would be a network-path reference, and a root spec trims to "".
			specURL := urlnorm.RootedPath(uiURLPath(c, targets.spec))
			redirectURL := ""
			if oauthOn {
				// The redirect page sits beside the UI under the same mount prefix. The prefix comes from the
				// target just resolved: resolving again against the OAuth path would lose an optional or greedy
				// mount's prefix, since the request ends in the UI path, not the OAuth path.
				redirectURL = urlnorm.RootedPath(uiURLPath(c, targets.ui[:len(targets.ui)-len(uiPath)]+oauthPath))
			}
			body, err := uiBytes(c.App(), specURL, redirectURL)
			if err != nil {
				return err
			}
			return body.send(c, fiber.MIMETextHTMLCharsetUTF8)
		default:
			return c.Next()
		}
	}
}

// uiURLPath returns path, one derived from the request's, as the UI page writes it into a URL. UnescapePath has decoded
// it, so its data is percent-encoded again: a "?", "#" or "%" would otherwise change what the URL names (RFC 3986
// Sections 2.2 and 2.4).
func uiURLPath(c fiber.Ctx, path string) string {
	if !c.App().Config().UnescapePath {
		return path
	}
	return (&url.URL{Path: path}).EscapedPath()
}

func stringsEqual(a, b string) bool { return a == b }

func segmentEqualFor(cfg *fiber.Config) segmentEqual {
	if cfg.CaseSensitive {
		return stringsEqual
	}
	return utils.EqualFold[string]
}

// mayEndWith is a cheap necessary condition for hasSuffix under any case rule.
func mayEndWith(s, suffix string) bool {
	if len(s) < len(suffix) {
		return false
	}
	if suffix == "" {
		return true
	}
	last, want := s[len(s)-1], suffix[len(suffix)-1]
	return last == want || last|0x20 == want|0x20
}

func hasSuffix(s, suffix string, equal segmentEqual) bool {
	return len(s) >= len(suffix) && equal(s[len(s)-len(suffix):], suffix)
}

type specTargets struct {
	spec   string
	ui     string
	specOK bool
	uiOK   bool
}

// isUI reports whether request is the page the targets name as the UI.
func (t specTargets) isUI(request string, equal segmentEqual) bool {
	return t.uiOK && equal(request, t.ui)
}

func resolveTargets(c fiber.Ctx, specPath, uiPath string, equal segmentEqual) specTargets {
	route := c.Route()
	if route == nil {
		return specTargets{spec: specPath, ui: uiPath, specOK: true, uiOK: true}
	}

	if !route.IsMiddleware() {
		path := utils.TrimRight(c.Path(), '/')
		switch {
		case specPath != "" && hasSuffix(path, specPath, equal):
			base := path[:len(path)-len(specPath)]
			return specTargets{spec: path, ui: base + uiPath, specOK: true, uiOK: uiPath != ""}
		case uiPath != "" && hasSuffix(path, uiPath, equal):
			base := path[:len(path)-len(uiPath)]
			return specTargets{spec: base + specPath, ui: path, specOK: true, uiOK: true}
		case len(route.Params) == 0:
			return specTargets{spec: path, specOK: true}
		default:
			return specTargets{}
		}
	}

	prefix := routePrefix(route.Path, c.Path())
	// Optional or greedy segments consume a varying number of segments, so routePrefix cannot tell where the mount ends.
	if resolved, ok := resolveDynamicMountPrefix(route.Path, utils.TrimRight(c.Path(), '/'), specPath, uiPath, equal); ok {
		prefix = resolved
	}
	if config := appconfig.Of(c.App()); config.ServeMux {
		if end, ok := muxpattern.ParsePrefix(route.Path).Match(c.Path(), config.UnescapePath, nil); ok {
			prefix = c.Path()[:end]
		}
	}
	switch {
	case specPath != "" && hasSuffix(prefix, specPath, equal):
		base := prefix[:len(prefix)-len(specPath)]
		return specTargets{spec: prefix, ui: base + uiPath, specOK: true, uiOK: uiPath != ""}
	case uiPath != "" && hasSuffix(prefix, uiPath, equal):
		return specTargets{spec: prefix + specPath, ui: prefix, specOK: true, uiOK: true}
	default:
		return specTargets{spec: prefix + specPath, ui: prefix + uiPath, specOK: true, uiOK: true}
	}
}

func normalizedPath(cfgPath string) string {
	if !strings.HasPrefix(cfgPath, "/") {
		return "/" + cfgPath
	}
	return cfgPath
}

func prefixSegmentBounds(pattern string) (minSegments, maxSegments int, dynamic bool) { //nolint:nonamedreturns // three ints and a bool read better named
	pattern = utils.TrimRight(pattern, '/')
	if pattern == "" {
		return 0, 0, false
	}

	greedy := false
	for seg := range strings.SplitSeq(strings.TrimPrefix(pattern, "/"), "/") {
		kind, tokens := classifySegment(seg)
		switch kind {
		case segmentGreedy:
			if strings.Contains(tokens, "+") {
				minSegments++
			}
			greedy = true
			dynamic = true
		case segmentOptional:
			maxSegments++
			dynamic = true
		case segmentParam:
			dynamic = true
			minSegments++
			maxSegments++
		default:
			minSegments++
			maxSegments++
		}
	}

	if greedy {
		return minSegments, -1, true
	}
	return minSegments, maxSegments, dynamic
}

func pathPrefixSegments(requestPath string, n int) (string, bool) {
	if n <= 0 {
		return "", true
	}

	idx := 0
	for range n {
		if idx+1 > len(requestPath) {
			return "", false
		}
		next := strings.IndexByte(requestPath[idx+1:], '/')
		if next < 0 {
			return "", false
		}
		idx += 1 + next
	}
	return requestPath[:idx], true
}

func routePrefix(pattern, requestPath string) string {
	pattern = utils.TrimRight(pattern, '/')
	if pattern == "" {
		return ""
	}

	parameterized := false
	segments := 0
	counting := true
	for seg := range strings.SplitSeq(strings.TrimPrefix(pattern, "/"), "/") {
		kind, _ := classifySegment(seg)
		if kind != segmentLiteral {
			parameterized = true
		}
		if counting && (seg == "" || kind == segmentGreedy || kind == segmentOptional) {
			counting = false
		}
		if counting {
			segments++
		}
	}
	if !parameterized {
		return utils.TrimRight(fiber.RemoveEscapeChar(pattern), '/')
	}
	if segments == 0 {
		return ""
	}
	if prefix, ok := pathPrefixSegments(requestPath, segments); ok {
		return prefix
	}
	return requestPath
}

// buildDocument generates the document of app under cfg, with what was learned for its routes, and encodes it with
// the app's JSON encoder, the way the middleware serves it: Transform runs on a decoded copy before the final encoding.
// ends is when the next route becomes deprecated, which changes the document; zero for never.
func buildDocument(app *fiber.App, cfg *Config, learned map[learnedKey]learnedDocs) (data []byte, ends time.Time, err error) { //nolint:nonamedreturns // three results read better named
	appCfg := app.Config()
	cfg = cfg.forApp(app)
	routes := app.GetRoutes(false)
	if appCfg.Router == fiber.RouterServeMux {
		learned = respell(routes, learned)
		cfg.Defaults = slices.Clone(cfg.Defaults)
		for i := range cfg.Defaults {
			cfg.Defaults[i].PathPrefix = fiberPath("/" + strings.TrimPrefix(cfg.Defaults[i].PathPrefix, "/"))
		}
	}
	env := specEnv{
		now: time.Now(), validator: appCfg.StructValidator, equal: segmentEqualFor(&appCfg), strict: appCfg.StrictRouting, learned: learned,
	}
	spec := generateSpec(routes, cfg, env)
	if data, err = appCfg.JSONEncoder(spec); err != nil {
		return nil, spec.changesAt, fmt.Errorf("openapi: marshal spec: %w", err)
	}
	if cfg.Transform != nil {
		data, err = transformed(data, cfg.Transform, appCfg.JSONEncoder)
	}
	return data, spec.changesAt, err
}

// fiberPath spells a net/http pattern as one of Fiber's own router, which this package reads. No parameter of a
// document spans segments, so "{path...}" becomes one like the others.
func fiberPath(path string) string {
	pattern := muxpattern.Parse(path)
	spelled := pattern.Fiber()
	if prefix, isRest := strings.CutSuffix(spelled, "/*"); isRest {
		names := pattern.Names()
		return prefix + "/:" + names[len(names)-1]
	}
	return spelled
}

// respell gives the routes of an app that routes with http.ServeMux, and what was learned for them, the paths of
// fiberPath.
func respell(routes []fiber.Route, learned map[learnedKey]learnedDocs) map[learnedKey]learnedDocs {
	for i := range routes {
		routes[i].Path = fiberPath(routes[i].Path)
	}
	respelled := make(map[learnedKey]learnedDocs, len(learned))
	for key, docs := range learned {
		key.path = fiberPath(key.path)
		respelled[key] = docs
	}
	return respelled
}

// transformed runs Config.Transform on a decoded copy of a document and encodes the result.
func transformed(data []byte, transform func(document map[string]any) error, encode utils.JSONMarshal) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var document map[string]any
	if err := decoder.Decode(&document); err != nil {
		return nil, fmt.Errorf("openapi: decode spec for Transform: %w", err)
	}
	if err := transform(document); err != nil {
		return nil, fmt.Errorf("openapi: Transform: %w", err)
	}
	data, err := encode(document)
	if err != nil {
		return nil, fmt.Errorf("openapi: marshal transformed spec: %w", err)
	}
	return data, nil
}

// Generate returns the OpenAPI document of app, encoded with the app's JSON encoder, without serving it: for
// writing the document to a file, diffing it in CI or feeding a client generator. It prepares the app the way
// serving does, so mounted apps are included, and builds the document byte for byte as New serves it for
// the same config, apart from what [Learn] learned, which it leaves out: what it returns does not
// depend on the requests the app served. Only the config's document fields matter; the UI settings are ignored.
func Generate(app *fiber.App, config ...Config) ([]byte, error) {
	if app == nil {
		return nil, errors.New("openapi: Generate needs an app")
	}
	cfg := configDefault(config...)
	app.Handler() // expands the mounted apps and derives the automatic HEAD routes, as serving would
	data, _, err := buildDocument(app, &cfg, nil)
	return data, err
}

// swaggerInitScript is constant for every page, so a strict CSP can allow it by hash.
const swaggerInitScript = `
      window.addEventListener("load", function () {
        const root = document.getElementById("swagger-ui");
        const options = JSON.parse(root.dataset.swaggerOptions);

        const presets = [SwaggerUIBundle.presets.apis];
        const config = {
          url: root.dataset.url,
          dom_id: "#swagger-ui",
        };
        if (typeof SwaggerUIStandalonePreset !== "undefined") {
          presets.push(SwaggerUIStandalonePreset);
          config.layout = "StandaloneLayout";
        }
        config.presets = presets;
        if (root.dataset.oauth2Redirect) {
          config.oauth2RedirectUrl = new URL(root.dataset.oauth2Redirect, window.location.href).href;
        }

        window.ui = SwaggerUIBundle({
          ...config,
          ...options,
        });
      });
    `

// UIScriptCSPSource is the Content-Security-Policy source expression for the page's one inline script.
const UIScriptCSPSource = "'sha256-5AbdohkyfvJ5VDe2Y7koFQC4oRvlD653dOE1nfPjmYU='"

type swaggerUITemplateData struct {
	InitScript htemplate.JS

	SwaggerOptionsJSON string
	OAuth2RedirectURL  string
	Title              string
	OpenAPIURL         string
	SwaggerStylesURL   string
	SwaggerBundleURL   string
	SwaggerPresetURL   string

	SwaggerStylesIntegrity string
	SwaggerBundleIntegrity string
	SwaggerPresetIntegrity string
}

var swaggerUITemplate = htemplate.Must(htemplate.New("swagger-ui").Parse(`<!doctype html>
<html lang="en">
  <head>
    <meta charset="utf-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1" />
    <title>{{ .Title }} - Swagger UI</title>
    <link
      rel="stylesheet"
      href="{{ .SwaggerStylesURL }}"{{ with .SwaggerStylesIntegrity }}
      integrity="{{ . }}"
      crossorigin="anonymous"{{ end }}
    />
  </head>
  <body>
    <div id="swagger-ui" data-url="{{ .OpenAPIURL }}" data-swagger-options='{{ .SwaggerOptionsJSON }}'{{ if .OAuth2RedirectURL }} data-oauth2-redirect="{{ .OAuth2RedirectURL }}"{{ end }}></div>

    <script src="{{ .SwaggerBundleURL }}"{{ with .SwaggerBundleIntegrity }} integrity="{{ . }}" crossorigin="anonymous"{{ end }}></script>
    {{ if .SwaggerPresetURL }}<script src="{{ .SwaggerPresetURL }}"{{ with .SwaggerPresetIntegrity }} integrity="{{ . }}" crossorigin="anonymous"{{ end }}></script>{{ end }}
    <script>{{ .InitScript }}</script>
  </body>
</html>
`))

func buildSwaggerUIPage(openAPIURL, oauth2RedirectURL string, cfg *Config, encode utils.JSONMarshal) ([]byte, error) {
	if encode == nil {
		encode = json.Marshal
	}
	// Swagger UI otherwise shows a validator badge, which sends the document's URL to validator.swagger.io and
	// has that service fetch it. It stays off unless the options ask for a validator.
	options := make(map[string]any, len(cfg.SwaggerOptions)+1)
	maps.Copy(options, cfg.SwaggerOptions)
	if _, set := options["validatorUrl"]; !set {
		options["validatorUrl"] = nil
	}
	swaggerOptionsJSON, err := encode(options)
	if err != nil {
		return nil, fmt.Errorf("marshal swagger options: %w", err)
	}
	if len(swaggerOptionsJSON) == 0 || string(swaggerOptionsJSON) == "null" {
		swaggerOptionsJSON = []byte("{}")
	}

	data := swaggerUITemplateData{
		InitScript:         htemplate.JS(swaggerInitScript), //nolint:gosec // G203: a constant script, not input
		Title:              cfg.Title,
		OpenAPIURL:         openAPIURL,
		OAuth2RedirectURL:  oauth2RedirectURL,
		SwaggerStylesURL:   cfg.SwaggerStylesURL,
		SwaggerBundleURL:   cfg.SwaggerBundleURL,
		SwaggerPresetURL:   cfg.SwaggerPresetURL,
		SwaggerOptionsJSON: string(swaggerOptionsJSON),

		SwaggerStylesIntegrity: defaultAssetIntegrity[cfg.SwaggerStylesURL],
		SwaggerBundleIntegrity: defaultAssetIntegrity[cfg.SwaggerBundleURL],
		SwaggerPresetIntegrity: defaultAssetIntegrity[cfg.SwaggerPresetURL],
	}

	var builder strings.Builder
	if err := swaggerUITemplate.Execute(&builder, data); err != nil {
		return nil, fmt.Errorf("execute swagger ui template: %w", err)
	}

	return []byte(builder.String()), nil
}

// OAuth2RedirectScriptCSPSource is the Content-Security-Policy source expression for the one inline script of
// the OAuth2 redirect page that Config.OAuth2RedirectPath serves.
const OAuth2RedirectScriptCSPSource = "'sha256-pcijTgnklzc4LMUBlEbux8PbNGGWP8W/5Eg2HTxVSek='"

// oauth2RedirectScript is oauth2-redirect.js of swagger-ui-dist 5.36.0, unchanged. Swagger UI opens the
// page that carries it in a popup to receive the authorization code or token from an OAuth2 provider.
const oauth2RedirectScript = `"use strict";function run(){var e,r,t,a=window.opener.swaggerUIRedirectOauth2,o=a.state,n=a.redirectUrl;if((t=(r=/code|token|error/.test(window.location.hash)?window.location.hash.substring(1).replace("?","&"):location.search.substring(1)).split("&")).forEach((function(e,r,t){t[r]='"'+e.replace("=",'":"')+'"'})),e=(r=r?JSON.parse("{"+t.join()+"}",(function(e,r){return""===e?r:decodeURIComponent(r)})):{}).state===o,"accessCode"!==a.auth.schema.get("flow")&&"authorizationCode"!==a.auth.schema.get("flow")&&"authorization_code"!==a.auth.schema.get("flow")||a.auth.code)a.callback({auth:a.auth,token:r,isValid:e,redirectUrl:n});else if(e||a.errCb({authId:a.auth.name,source:"auth",level:"warning",message:"Authorization may be unsafe, passed state was changed in server Passed state wasn't returned from auth server"}),r.code)delete a.state,a.auth.code=r.code,a.callback({auth:a.auth,redirectUrl:n});else{let e;r.error&&(e="["+r.error+"]: "+(r.error_description?r.error_description+". ":"no accessCode received from the server. ")+(r.error_uri?"More info: "+r.error_uri:"")),a.errCb({authId:a.auth.name,source:"auth",level:"error",message:e||"[Authorization failed]: no accessCode received from the server"})}window.close()}"loading"!==document.readyState?run():document.addEventListener("DOMContentLoaded",(function(){run()}));`

// oauth2RedirectPage is the redirect page of swagger-ui-dist with its script inlined, so a strict
// Content-Security-Policy can allow it by hash (see OAuth2RedirectScriptCSPSource).
const oauth2RedirectPage = `<!doctype html>
<html lang="en-US">
<body>
<script>` + oauth2RedirectScript + `</script>
</body>
</html>
`
