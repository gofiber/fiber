package static

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/byterange"
	"github.com/gofiber/fiber/v3/internal/errorreplay"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/filecompress"
	"github.com/gofiber/fiber/v3/internal/filestream"
	"github.com/gofiber/fiber/v3/internal/freshness"
	"github.com/gofiber/fiber/v3/internal/fspath"
	"github.com/gofiber/fiber/v3/internal/precondition"
	"github.com/gofiber/fiber/v3/internal/routematch"
	"github.com/gofiber/fiber/v3/internal/urlnorm"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
)

var ErrInvalidPath = errors.New("invalid path")

// invalidPathSentinel is the path PathRewrite falls back to when the handler
// gave it none. The handler never opens a refused path, so it only matters if
// the file server runs outside it.
const invalidPathSentinel = "/__fiber_invalid__"

// rewrite carries the path the file server opens for one request. The handler
// builds it before it calls fasthttp, so PathRewrite only has to read it.
type rewrite struct {
	path   []byte
	sent   []byte                  // the request URI's path as sent, while a listing is built from the routed one
	typ    []byte                  // the response's Content-Type before the file server, empty if none was set
	header fasthttp.ResponseHeader // the response header before the file server, which keeps only a 304's own fields
}

// rewriteKey is the fasthttp user-value key under which PathRewrite finds the rewrite.
type rewriteKey struct{}

var rewritePool = sync.Pool{
	New: func() any { return &rewrite{path: make([]byte, 0, 128)} },
}

// fileServer is the fasthttp file server of one route of one app, with what
// it needs to turn a routed path into the path it opens.
type fileServer struct {
	fsys          fs.FS
	handler       fasthttp.RequestHandler
	lister        fasthttp.RequestHandler // sends only listings, never a file; nil unless Browse and Download are on
	key           fileServerKey
	config        *fiber.Config // the app's, to match the pattern before the wildcard
	root          string
	wildcard      string // a trailing wildcard after another parameter, whose value is the rest of the path
	prefix        string // the route prefix stripped from the path, prefixLen bytes long
	fsRootPrefix  []byte // the fs.FS subdirectory served, put before every path
	prefixLen     int    // length of the route prefix stripped from the path, without its trailing slash; -1 when a parameter hides it
	decodeEscapes bool   // off under UnescapePath, which already decoded everything
	rootIsFile    bool
	strictRouting bool // the router keeps name and name/ apart, so a directory has the slash and a file has none
	caseSensitive bool
	browse        bool
	invalid       bool // the fs.FS root cannot be opened, so no path names a file
	unrouted      bool // no route runs, so the whole path stands for the route prefix
}

// fileServerKey identifies a file server: the decoding mode and the compressed
// file suffixes are the app's, and the prefix to strip is the route's.
type fileServerKey struct {
	app   *fiber.App
	route string
}

// movedPrefix is the prefixEnd of a path a handler before static moved off its route.
const movedPrefix = -2

// prefixEnd returns where the rest of the routed path p begins, -1 when no part
// of it is known to be a name below the root, or movedPrefix.
func (s *fileServer) prefixEnd(c fiber.Ctx, p string) int {
	if s.unrouted {
		end := len(p)
		if !s.strictRouting && end > 1 {
			end = len(utils.TrimRight(p, '/'))
		}
		if end > 0 && p[end-1] == '/' {
			end--
		}
		return end
	}
	if s.wildcard == "" {
		// a handler before this one on the route, a rewrite say, may have moved p off the prefix
		if s.prefixLen > 0 && s.prefixLen <= len(p) && !s.isPrefix(p[:s.prefixLen]) {
			return movedPrefix
		}
		return s.prefixLen
	}
	// the router matched the wildcard at the end of p without the trailing slashes it ignores
	matched := p
	if !s.strictRouting && len(matched) > 1 {
		matched = utils.TrimRight(matched, '/')
	}
	value := c.Params(s.wildcard)
	end := len(matched) - len(value)
	if end > 0 && p[end-1] == '/' {
		end--
	}
	// the value is the routed path's, stale once a handler before this one set
	// another path, which the URI then holds instead of the one sent
	req := c.Request()
	sent, current := req.Header.RequestURI(), req.URI().PathOriginal()
	moved := !bytes.HasPrefix(sent, current) || (len(sent) > len(current) && sent[len(current)] != '?')
	if !strings.HasSuffix(matched, value) {
		// the value is stale, or OverrideParam set it and its length does not say where the name begins
		if !moved {
			return -1
		}
		if at := s.overriddenEnd(req, value); at < 0 {
			// a file root needs no name, only a path that is still on the route
			if _, matches := routematch.LastParam(c); s.rootIsFile && matches {
				return -1
			}
			return at
		}
	}
	if moved {
		rest, matches := routematch.LastParam(c)
		at := len(matched) - len(rest)
		if at > 0 && p[at-1] == '/' {
			at--
		}
		if !matches || at != end {
			return movedPrefix
		}
	}
	return end
}

// overriddenEnd returns the prefixEnd of a request whose wildcard value, which does not end the routed
// path, was overridden, or 0 if value ends the path as sent: then it is stale, as the path moved since.
func (s *fileServer) overriddenEnd(req *fasthttp.Request, value string) int {
	uri := fasthttp.AcquireURI()
	defer fasthttp.ReleaseURI(uri)
	err := uri.Parse(req.Header.Host(), req.Header.RequestURI())
	// an absolute-form target holds the path behind its host, so this one did not move
	if bytes.Equal(uri.PathOriginal(), req.URI().PathOriginal()) {
		return -1
	}
	// fasthttp decodes and cleans a path more than the router does, so compare both as it reads them
	sent := string(uri.Path())
	if !s.strictRouting {
		sent = utils.TrimRight(sent, '/')
	}
	if !s.decodeEscapes {
		value = strings.ReplaceAll(value, "%", "%25")
	}
	uri.SetPath("/" + value)
	if name := utils.UnsafeString(uri.Path())[1:]; name != "" {
		value = name
	} else if strings.Trim(value, "/") == "" {
		value = "/" // the slashes that end the path are one slash in sent
	}
	if err != nil || !strings.HasSuffix(sent, value) {
		return movedPrefix
	}
	return 0
}

// isPrefix reports whether head is the route prefix, as the router compares it.
func (s *fileServer) isPrefix(head string) bool {
	return head == s.prefix || (!s.caseSensitive && utils.EqualFold(head, s.prefix))
}

// requestPath appends to dst the path the file server opens for the routed
// path p, whose rest below the route begins at end. It reports false when p
// names nothing inside the root, and then there is nothing to open: a file of
// any name could stand in for that answer.
func (s *fileServer) requestPath(dst []byte, p string, end int) ([]byte, bool) {
	if s.invalid || end > len(p) || end == movedPrefix {
		return dst, false
	}
	// a wildcard right after the prefix, as in /static* or /static+, also
	// matches /staticx; the rest of the path must start at a segment boundary
	if end >= 0 && len(p) > end && p[end] != '/' {
		return dst, false
	}
	if s.wildcard != "" && end > 0 && !s.plainPrefix(p[:end]) {
		return dst, false
	}
	mountPoint := false
	switch {
	case s.rootIsFile:
		// If the root is a file, we need to reset the path to "/" always. What the
		// request path says below the prefix is dropped, so no spelling of it can
		// select another file, and an empty segment inside it, as in
		// /web/https://example.com, is part of an opaque name. A root mount refuses
		// a path that starts with "//" whatever it serves, as a directory root does
		// in fspath.Valid; on a prefix, even one that starts with "//" itself, that
		// segment is the route's own.
		if end == 0 && len(p) > 1 && p[0] == '/' && p[1] == '/' {
			return dst, false
		}
		p = "/"
		if s.fsys != nil {
			p = s.root
		}
	case end < 0:
		return dst, false
	default:
		p = p[end:]
		mountPoint = s.strictRouting && end > 0 && p == ""
	}

	dst = append(dst, s.fsRootPrefix...)
	start := len(dst)
	if !mountPoint && (p == "" || p[0] != '/') {
		dst = append(dst, '/')
	}
	dst = append(dst, p...)

	// PathRewrite skips fasthttp's Path() normalization; fspath lists what
	// each check covers instead.
	if !fspath.Valid(dst[start:], s.fsys, s.decodeEscapes) ||
		(!s.rootIsFile && (fspath.Aliased(dst[start:]) || fspath.CompressedCopy(dst[start:]))) {
		return dst[:0], false
	}
	// fasthttp answers name/ only with a directory, while the router matches file/ as file without StrictRouting;
	// fasthttp still serves the index of a directory whose request URI ends in the slash.
	if !s.strictRouting && len(dst) > start+1 && dst[len(dst)-1] == '/' {
		dst = dst[:len(dst)-1]
	}
	return dst, true
}

// serve runs the file server handler.
func (s *fileServer) serve(fctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler) {
	filestream.Serve(fctx, handler, s.fsys == nil)
}

// listsDirectory reports whether the lister answers name, the path to open: a directory that holds none of the
// index files. In doubt the file server answers, and what it sends is an attachment.
func (s *fileServer) listsDirectory(name []byte, indexNames []string) bool {
	if s.lister == nil || (s.strictRouting && !bytes.HasSuffix(name, []byte{'/'})) {
		return false
	}
	fsys := s.fsys
	if fsys == nil {
		fsys = os.DirFS(s.root)
	}
	dir := strings.Trim(string(name), "/")
	if info, err := fs.Stat(fsys, cmp.Or(dir, ".")); err != nil || !info.IsDir() {
		return false
	}
	if dir != "" {
		dir += "/"
	}
	return !slices.ContainsFunc(indexNames, func(index string) bool {
		_, err := fs.Lstat(fsys, dir+index)
		return !errors.Is(err, fs.ErrNotExist)
	})
}

// plainPrefix reports whether prefix, the routed path before the name on a parameter
// route, has no empty segment and, for a listing, nothing fasthttp would decode or a
// browser would drop: it writes the links from the prefix decoded twice.
func (s *fileServer) plainPrefix(prefix string) bool {
	if prefix[len(prefix)-1] == '/' || strings.Contains(prefix, "//") {
		return false
	}
	return !s.browse || (!strings.ContainsAny(prefix, `%\?#`) && utils.IndexControl(prefix) < 0)
}

// errEmptyRoot is the panic for a root on disk left empty: it would name the
// filesystem root, and guessing the working directory instead would serve
// whatever the process runs from.
const errEmptyRoot = "static: root must name a directory or file on disk; use \".\" for the working directory"

// New creates a new middleware handler.
// The root argument specifies the root directory from which to serve static assets.
//
// Note: Root has to be string or fs.FS; otherwise, it will panic.
func New(root string, cfg ...Config) fiber.Handler {
	config := configDefault(cfg...)

	// An empty root on disk is the filesystem root, which fasthttp serves without
	// confinement, so an unset variable would expose every file the process can read.
	if config.FS == nil && root == "" {
		panic(errEmptyRoot)
	}

	var (
		rootCheck    sync.Once
		rootCheckErr error
		rootIsFile   bool
		// servers holds one file server per app and route, since the stripped prefix is the route's.
		servers   sync.Map
		serversMu sync.Mutex
		// first is the server built first, found without the map: most handlers serve one route of one app
		first atomic.Pointer[fileServer]
	)
	cacheControlValue := ""
	if config.MaxAge > 0 {
		// No "public": it would let a shared cache keep a file sent with a cookie.
		cacheControlValue = "max-age=" + strconv.Itoa(config.MaxAge)
	}

	// adjustments for io/fs compatibility: io/fs paths are always relative and
	// slash-separated, so a leading slash (e.g. "/" or "/dist") is never a valid
	// fs path and makes isFile fail, which sends every request to
	// the PathNotFound handler. Strip it and treat an empty result as the fs root ".".
	if config.FS != nil {
		root = strings.TrimLeft(root, "/")
		if root == "" {
			root = "."
		}
	}

	// newFileServer builds the fasthttp file server for one route of an app.
	newFileServer := func(route *fiber.Route, cfg *fiber.Config) *fileServer {
		// The router matches the pattern's text without escapes and, unless StrictRouting
		// is set, trailing slashes; a parameter before a trailing wildcard hides its end.
		pattern := route.Path
		if !cfg.StrictRouting && len(pattern) > 1 {
			pattern = utils.TrimRight(pattern, '/')
		}
		// A made-up route's path is the request's own: it is no pattern to parse.
		unrouted := isUnrouted(route)
		prefixLen, wildcard := -1, ""
		prefix, constant := pattern, true
		switch params := route.Params; {
		case unrouted:
			prefix = ""
		case len(params) == 0:
		case isWildcard(params[0]):
			// /john*, /john+ and /john/*.js -> /john; the text after the wildcard is part of the name
			prefix = pattern[:firstWildcard(pattern)]
		case endsInWildcard(pattern, params[len(params)-1]):
			wildcard, constant = params[len(params)-1], false
		default:
			constant = false
		}
		if constant {
			prefix = fiber.RemoveEscapeChar(prefix)
			prefixLen = len(prefix)
			if prefixLen > 0 && prefix[prefixLen-1] == '/' {
				// /john/ -> /john and / -> "", so "//john" keeps the empty segment
				// that fspath.Valid refuses
				prefixLen--
			}
		}

		// For io/fs.FS, Root must be empty so fasthttp's pathToFilePath
		// returns clean relative paths without prefixing the root.
		// requestPath already handles file-root and subdirectory cases.
		fsRoot := root
		if config.FS != nil {
			fsRoot = ""
		}

		var fsRootPrefix []byte
		if config.FS != nil && root != "" && root != "." && !rootIsFile {
			// fasthttp.FS.Root is forced to "" for io/fs.FS so pathToFilePath
			// returns clean relative paths. requestPath puts the caller's
			// configured subdirectory before the sanitized request path.
			fsRootPrefix = append([]byte{'/'}, root...)
		}

		// a listing links below the prefix, which the cache key leaves out; fasthttp
		// can only skip its whole cache, so files on such a route are not cached either
		skipCache := config.CacheDuration < 0 || (config.Browse && (wildcard != "" || unrouted))

		newHandler := func(indexNames []string) fasthttp.RequestHandler {
			files := &fasthttp.FS{
				Root: fsRoot,
				FS:   config.FS,
				// An io/fs root is served at "" (see fsRoot above); a root on disk is never empty.
				AllowEmptyRoot:           config.FS != nil,
				AllowSymlinksOutsideRoot: config.AllowSymlinksOutsideRoot,
				GenerateIndexPages:       config.Browse,
				AcceptByteRange:          config.ByteRange,
				Compress:                 config.Compress,
				CompressedFileSuffixes:   cfg.CompressedFileSuffixes,
				CacheDuration:            config.CacheDuration,
				SkipCache:                skipCache,
				IndexNames:               indexNames,
				KeepHeadersOnError:       true,
				PathNotFound: func(fctx *fasthttp.RequestCtx) {
					fctx.Response.SetStatusCode(fiber.StatusNotFound)
				},
			}

			// serve the path the handler built from the one the router matched,
			// not fasthttp's own decoding of the request
			files.PathRewrite = func(fctx *fasthttp.RequestCtx) []byte {
				if rw, ok := fctx.UserValue(rewriteKey{}).(*rewrite); ok {
					return rw.path
				}
				return []byte(invalidPathSentinel)
			}

			handler := filecompress.Handler(files, true)
			if config.ByteRange {
				handler = byterange.Wrap(handler, !cfg.DisableHeaderNormalizing)
				if config.Compress {
					handler = byterange.IgnoreDate(handler, !cfg.DisableHeaderNormalizing)
				}
			}
			return precondition.Wrap(handler, !cfg.DisableHeaderNormalizing)
		}

		server := &fileServer{
			handler:       newHandler(config.IndexNames),
			fsys:          config.FS,
			config:        cfg,
			root:          root,
			wildcard:      wildcard,
			fsRootPrefix:  fsRootPrefix,
			prefixLen:     prefixLen,
			decodeEscapes: !cfg.UnescapePath,
			rootIsFile:    rootIsFile,
			strictRouting: cfg.StrictRouting,
			caseSensitive: cfg.CaseSensitive,
			browse:        config.Browse,
			invalid:       rootCheckErr != nil && config.FS != nil,
			unrouted:      unrouted,
		}
		if config.Browse && config.Download && !rootIsFile {
			server.lister = newHandler(nil)
		}
		if prefixLen > 0 {
			server.prefix = prefix[:prefixLen]
		}
		return server
	}

	// serverFor returns the file server for the app and route serving c, built on first use.
	serverFor := func(c fiber.Ctx) *fileServer {
		route := c.Route()
		key := fileServerKey{app: c.App(), route: route.Path}
		if isUnrouted(route) {
			// every path off a route shares one server: the made-up route's path is the request's
			key.route = ""
		}
		if s := first.Load(); s != nil && s.key == key {
			return s
		}
		if s, ok := servers.Load(key); ok {
			if server, ok := s.(*fileServer); ok {
				return server
			}
		}

		serversMu.Lock()
		defer serversMu.Unlock()
		if s, ok := servers.Load(key); ok {
			if server, ok := s.(*fileServer); ok {
				return server
			}
		}
		rootCheck.Do(func() {
			rootIsFile, rootCheckErr = isFile(root, config.FS)
		})
		cfg := c.App().Config()
		server := newFileServer(route, &cfg)
		server.key = key
		servers.Store(key, server)
		first.CompareAndSwap(nil, server)
		return server
	}

	return func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if config.Next != nil && config.Next(c) {
			return next(c)
		}

		// We only serve static assets on GET or HEAD methods
		method := c.Method()
		if method != fiber.MethodGet && method != fiber.MethodHead {
			return next(c)
		}

		// A refused request skipped any route guarding the file, and its headers would go out with the refusal.
		if errorreplay.Active(c.RequestCtx()) {
			return next(c)
		}

		server := serverFor(c)

		// PathRewrite only receives the fasthttp context; hand it the path to open.
		rw, ok := rewritePool.Get().(*rewrite)
		if !ok {
			rw = &rewrite{}
		}
		var valid, listing bool
		path := c.Path()
		rw.path, valid = server.requestPath(rw.path[:0], path, server.prefixEnd(c, path))
		fctx := c.RequestCtx()

		if valid {
			fctx.SetUserValue(rewriteKey{}, rw)

			// fasthttp caches a listing under the routed path but writes its links from
			// the request URI, which reads "/pub/..%2F..%2Fx/.." as "/x/", not "/pub/"
			uri := fctx.URI()
			rerouted := config.Browse && path != utils.UnsafeString(uri.PathOriginal())
			// fasthttp redirects dir to dir/ unless the request URI ends in a slash, which it also reads an encoded one
			// as. The router does not under StrictRouting, so the index would skip the guard of the route for dir/.
			encodedSlash := server.strictRouting && !strings.HasSuffix(path, "/") && bytes.HasSuffix(uri.Path(), []byte{'/'})
			if rerouted || encodedSlash {
				rw.sent = append(rw.sent[:0], uri.PathOriginal()...)
				if encodedSlash {
					uri.SetPath(invalidPathSentinel)
				} else {
					target := wiretarget.Routed(c)
					uri.SetPath(target[:pathEnd(target)])
				}
			}

			// fasthttp keeps only the fields a 304 must repeat, which has to say what the 200 would: without a
			// guard's "private, no-store" there, MaxAge below would write "max-age" in its place. A 304 needs
			// an If-Modified-Since, which the file server judges, or an If-None-Match, which precondition.Wrap
			// judges against the ETag set ahead.
			conditional := precondition.Revalidates(&fctx.Request.Header, !server.config.DisableHeaderNormalizing)
			if conditional {
				fctx.Response.Header.CopyTo(&rw.header)
			}
			header := &fctx.Response.Header
			header.SetNoDefaultContentType(true)
			rw.typ = append(rw.typ[:0], header.ContentType()...)
			header.SetNoDefaultContentType(server.config.DisableDefaultContentType)
			// A file goes out as 200 whatever status was set ahead, the 404 of a miss that NotFoundHandler answers
			// for one, so the request is judged as one for a 200 (RFC 9110 §13.2.1).
			fctx.Response.SetStatusCode(fiber.StatusOK)
			// Only a listing goes out without the attachment header, so only the lister may send one: the file server
			// may still have a deleted file of that name in its cache, or open one that took the directory's place.
			handler := server.handler
			if listing = server.listsDirectory(rw.path, config.IndexNames); listing {
				handler = server.lister
				if !bytes.HasSuffix(rw.path, []byte{'/'}) {
					rw.path = append(rw.path, '/') // fasthttp opens nothing but a directory under such a path
				}
			}
			server.serve(fctx, handler)
			// the router matches dir as dir/ without StrictRouting, so a directory is served, not redirected
			if !server.strictRouting && fctx.Response.StatusCode() == fiber.StatusFound {
				fctx.Response.Header.Del(fiber.HeaderLocation)
				fctx.Response.SetStatusCode(fiber.StatusOK)
				rw.path = append(rw.path, '/')
				server.serve(fctx, handler)
			}
			if conditional && fctx.Response.StatusCode() == fiber.StatusNotModified &&
				filestream.NotModified(&fctx.Response, &rw.header) {
				c.Vary(fiber.HeaderAcceptEncoding)
			}

			if rerouted || encodedSlash {
				uri.SetPathBytes(rw.sent)
			}
			fctx.RemoveUserValue(rewriteKey{})
			if status := fctx.Response.StatusCode(); status == fiber.StatusNotFound || status == fiber.StatusForbidden {
				fctx.SetContentTypeBytes(rw.typ) // a miss has no type of its own
			}

			// fasthttp redirects a directory named without its slash to the path
			// it opened, which lacks the route prefix
			if fctx.Response.StatusCode() == fiber.StatusFound {
				target := wiretarget.Routed(c)
				end := pathEnd(target)
				// Off a route the client wrote all of the path, and a route's own prefix may start with "//" as
				// well. Sent as it is, such a path is a network-path reference, whose first segment a client takes
				// for the host to go to; behind "/." it is the same path on this host (RFC 3986 §4.2, §5.2.4).
				dot := ""
				if urlnorm.LeadingSlashes(target) > 1 {
					dot = "/."
				}
				c.Location(dot + target[:end] + "/" + target[end:])
			}
		} else {
			// A refused path is a miss as fasthttp reports one, without a lookup
			fctx.Response.SetStatusCode(fiber.StatusNotFound)
		}
		rewritePool.Put(rw)

		// Return request if found and not forbidden
		status := fctx.Response.StatusCode()

		if status != fiber.StatusNotFound && status != fiber.StatusForbidden {
			// A file that goes out compressed to the clients that take it is selected by Accept-Encoding whatever this
			// one got. The file server says so only on a compressed body: not on the file as stored, and not on a
			// part of it, which it cuts from the stored file alone, though a 206 has to carry the Vary that the 200
			// to the same request would (RFC 9110 §15.3.7). Without it a cache hands the answer to a client that
			// asked for another one (§12.5.5).
			if config.Compress && (status == fiber.StatusOK || status == fiber.StatusPartialContent || status == fiber.StatusNotModified) {
				c.Vary(fiber.HeaderAcceptEncoding)
				filecompress.WeakenETag(fctx)
			}

			// Only a served file is an attachment; the header must not leak onto a
			// directory listing, a miss, a redirect, or an error such as 416.
			if config.Download && !listing && status >= fiber.StatusOK && status < fiber.StatusMultipleChoices {
				name := filepath.Base(c.Path())
				if rootIsFile {
					name = filepath.Base(root)
				}
				// Attachment derives a Content-Type from the extension; keep the detected one.
				contentType := utils.CopyString(c.GetRespHeader(fiber.HeaderContentType))
				c.Attachment(name)
				if contentType != "" {
					c.Set(fiber.HeaderContentType, contentType)
				}
			}

			// An error response such as 416 must not be cached under the file's MaxAge,
			// and a Cache-Control set ahead, a guard's "private" say, is kept.
			if cacheControlValue != "" && status >= fiber.StatusOK && status < fiber.StatusBadRequest &&
				!fieldname.Has(&fctx.Response.Header, fiber.HeaderCacheControl) {
				fctx.Response.Header.Set(fiber.HeaderCacheControl, cacheControlValue)
			}

			// A refusal ModifyResponse fails on is still marked: an error handler may leave it as it is.
			var err error
			if config.ModifyResponse != nil {
				err = config.ModifyResponse(c)
				status = fctx.Response.StatusCode()
			}

			// A 412 or a 416 answers the If-Match, the If-Unmodified-Since or the Range of this request, which no
			// cache keys on. Under the freshness the file was given, by middleware ahead or by ModifyResponse, a
			// shared cache would keep the refusal for every client that asks for the file: the request handler
			// withholds it if the response still refuses the request once the handlers returned.
			if status == fiber.StatusPreconditionFailed || status == fiber.StatusRequestedRangeNotSatisfiable {
				freshness.Mark(fctx)
			}

			return err
		}

		// Return custom 404 handler if provided.
		if config.NotFoundHandler != nil {
			return config.NotFoundHandler(c)
		}

		// Reset response to default
		fctx.Response.SetStatusCode(fiber.StatusOK)
		fctx.Response.SetBodyString("")

		return next(c)
	}
}

// next passes c on to the next handler; off a route there is none, so it is a miss.
func next(c fiber.Ctx) error {
	if isUnrouted(c.Route()) {
		return fiber.ErrNotFound
	}
	return c.Next()
}

// isUnrouted reports whether route is the one c.Route() makes up where no route
// runs, as under adaptor.FiberHandler or in an ErrorHandler for a request no route
// matched; a registered one has at least the handler that asks.
func isUnrouted(route *fiber.Route) bool {
	return len(route.Handlers) == 0
}

// endsInWildcard reports whether pattern ends in param, a wildcard.
func endsInWildcard(pattern, param string) bool {
	n := len(pattern)
	return isWildcard(param) && pattern[n-1] == param[0] && pattern[n-2] != '\\'
}

// isWildcard reports whether param names a '*' or '+' parameter.
func isWildcard(param string) bool {
	return param != "" && (param[0] == '*' || param[0] == '+')
}

// firstWildcard returns the index of the first unescaped '*' or '+' in pattern.
func firstWildcard(pattern string) int {
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			i++
		case '*', '+':
			return i
		}
	}
	return len(pattern)
}

// pathEnd returns where the path of a request target ends.
func pathEnd(target string) int {
	if i := strings.IndexByte(target, '?'); i >= 0 {
		return i
	}
	return len(target)
}

// isFile checks if the root is a file. The answer is kept, so the root is not opened: that fails while the process has
// no file descriptor left.
func isFile(root string, filesystem fs.FS) (bool, error) {
	var stat fs.FileInfo
	var err error
	if filesystem != nil {
		stat, err = fs.Stat(filesystem, root)
	} else {
		stat, err = os.Stat(filepath.Clean(root))
	}
	if err != nil {
		return false, fmt.Errorf("static: %w", err)
	}

	return stat.Mode().IsRegular(), nil
}
