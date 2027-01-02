package fiber

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/bufpool"
	"github.com/gofiber/fiber/v3/internal/byterange"
	internalcookie "github.com/gofiber/fiber/v3/internal/cookie"
	"github.com/gofiber/fiber/v3/internal/cookielayer"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/filecompress"
	"github.com/gofiber/fiber/v3/internal/filestream"
	"github.com/gofiber/fiber/v3/internal/finish"
	"github.com/gofiber/fiber/v3/internal/freshness"
	"github.com/gofiber/fiber/v3/internal/fspath"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/httpbridge"
	"github.com/gofiber/fiber/v3/internal/ipv6host"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/fiber/v3/internal/precondition"
	"github.com/gofiber/fiber/v3/internal/quotedstring"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/utils/v2"
	"github.com/gofiber/utils/v2/simd"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/fasthttp"
)

// SendFile defines configuration options when to transfer file with SendFile.
type SendFile struct {
	// FS is the file system to serve the static files from.
	// You can use interfaces compatible with fs.FS like embed.FS, os.DirFS etc.
	//
	// Optional. Default: nil
	FS fs.FS

	// When set to true, the server tries minimizing CPU usage by caching compressed files in memory.
	// This works differently than the github.com/gofiber/fiber/v3/middleware/compress middleware.
	// The client must send an Accept-Encoding request header to receive a compressed file.
	// Available compression methods are gzip, br, and zstd.
	//
	// Optional. Default: false
	Compress bool `json:"compress"`

	// When set to true, enables byte range requests. A request for several
	// ranges, or whose If-Range does not match, gets the whole file.
	//
	// Optional. Default: false
	ByteRange bool `json:"byte_range"`

	// When set to true, enables direct download.
	//
	// Optional. Default: false
	Download bool `json:"download"`

	// Expiration duration for inactive file handlers.
	// Use a negative time.Duration to disable it.
	//
	// Optional. Default: 10 * time.Second
	CacheDuration time.Duration `json:"cache_duration"`

	// The max-age, in seconds, of the Cache-Control HTTP-header that is set
	// on the file response unless the response already has one.
	//
	// Optional. Default: 0
	MaxAge int `json:"max_age"`
}

// sendFileStore is used to keep the SendFile configuration and the handler.
type sendFileStore struct {
	handler           fasthttp.RequestHandler
	cacheControlValue string
	config            SendFile
}

// configEqual compares the current SendFile config with the new one
// and returns true if they are equal.
//
// Here we don't use reflect.DeepEqual because it is quite slow compared to manual comparison.
func (sf *sendFileStore) configEqual(cfg SendFile) bool {
	if !sameFS(sf.config.FS, cfg.FS) {
		return false
	}

	if sf.config.Compress != cfg.Compress {
		return false
	}

	if sf.config.ByteRange != cfg.ByteRange {
		return false
	}

	if sf.config.Download != cfg.Download {
		return false
	}

	if sf.config.CacheDuration != cfg.CacheDuration {
		return false
	}

	if sf.config.MaxAge != cfg.MaxAge {
		return false
	}

	return true
}

// sendFile returns the handler store for cfg, which it keeps for the next call if it can: a config new on every call,
// such as an fs.Sub result, must not grow the cache past maxSendFileHandlers.
func (app *App) sendFile(cfg SendFile) *sendFileStore {
	// Function values have no safe identity in Go: reflect.Value.Pointer only
	// identifies their shared code, not captured closure data. Do not retain
	// handlers for a file system sameFS cannot match to itself, such as a func
	// or a struct around one, since it would grow the cache on every request.
	if cfg.FS != nil && !sameFS(cfg.FS, cfg.FS) {
		return app.newSendFile(cfg, false)
	}

	app.sendfilesMutex.RLock()
	sf, room := app.cachedSendFile(cfg)
	app.sendfilesMutex.RUnlock()
	if sf != nil {
		return sf
	}
	if !room {
		return app.newSendFile(cfg, false)
	}

	// Concurrent misses may have cached cfg since the search, or filled the cache. The handler is made under the lock, so
	// that they share it and the files it has compressed.
	app.sendfilesMutex.Lock()
	defer app.sendfilesMutex.Unlock()
	if sf, room = app.cachedSendFile(cfg); sf == nil {
		sf = app.newSendFile(cfg, room)
		if room {
			app.sendfiles = append(app.sendfiles, sf)
		}
	}
	return sf
}

// cachedSendFile returns the cached handler store for cfg, if any, and whether there is room for another one. The caller
// holds sendfilesMutex.
func (app *App) cachedSendFile(cfg SendFile) (*sendFileStore, bool) {
	for _, sf := range app.sendfiles {
		if sf.configEqual(cfg) {
			return sf, true
		}
	}
	return nil, len(app.sendfiles) < maxSendFileHandlers
}

// newSendFile makes the handler store for cfg. kept says whether it serves more than this one call.
func (app *App) newSendFile(cfg SendFile, kept bool) *sendFileStore {
	fasthttpFS := &fasthttp.FS{
		Root:                   "",
		FS:                     cfg.FS,
		AllowEmptyRoot:         true,
		GenerateIndexPages:     false,
		AcceptByteRange:        cfg.ByteRange,
		Compress:               cfg.Compress,
		CompressedFileSuffixes: app.config.CompressedFileSuffixes,
		CacheDuration:          cfg.CacheDuration,
		SkipCache:              cfg.CacheDuration < 0 || !kept,
		IndexNames:             []string{sendFileIndexName},
		KeepHeadersOnError:     true,
		PathNotFound: func(ctx *fasthttp.RequestCtx) {
			ctx.Response.SetStatusCode(StatusNotFound)
		},
	}
	if filepath.Separator == '\\' {
		fasthttpFS.PathRewrite = sendFileDrivePath
	}

	handler := filecompress.Handler(fasthttpFS, kept)
	if cfg.ByteRange {
		handler = byterange.Wrap(handler, !app.config.DisableHeaderNormalizing)
		if cfg.Compress {
			handler = byterange.IgnoreDate(handler, !app.config.DisableHeaderNormalizing)
		}
	}
	sf := &sendFileStore{
		config:  cfg,
		handler: precondition.Wrap(handler, !app.config.DisableHeaderNormalizing),
	}
	if cfg.MaxAge > 0 {
		// No "public": it would let a shared cache keep a file sent with a cookie.
		sf.cacheControlValue = "max-age=" + utils.FormatInt(int64(cfg.MaxAge))
	}
	return sf
}

// sameFS reports whether two file systems are the same one. Values of an
// uncomparable dynamic type (fstest.MapFS) are compared by what they reference.
func sameFS(a, b fs.FS) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}

	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	// Ask the values, not the type: == panics on a struct whose interface field holds a map.
	if va.Comparable() && vb.Comparable() {
		return a == b
	}

	switch va.Kind() {
	case reflect.Slice:
		// Pointer() is &elem[0] and ignores the length, so two prefixes of one
		// backing array would otherwise look like the same file system.
		return va.Pointer() == vb.Pointer() && va.Len() == vb.Len()
	case reflect.Map, reflect.Chan, reflect.Pointer, reflect.UnsafePointer:
		return va.Pointer() == vb.Pointer()
	default:
		// A func's pointer is its code entry, shared by every closure over the
		// same body, so two file systems capturing different roots would look
		// like one. Treat them as distinct rather than serve the wrong root. A
		// struct holding an uncomparable value lands here as well.
		return false
	}
}

// Cookie defines the values used when configuring cookies emitted by
// DefaultRes.Cookie.
type Cookie struct {
	Expires     time.Time `json:"expires"`      // The expiration date of the cookie
	Name        string    `json:"name"`         // The name of the cookie
	Value       string    `json:"value"`        // The value of the cookie
	Path        string    `json:"path"`         // Specifies a URL path which is allowed to receive the cookie
	Domain      string    `json:"domain"`       // Specifies the domain which is allowed to receive the cookie
	SameSite    string    `json:"same_site"`    // Controls whether or not a cookie is sent with cross-site requests
	MaxAge      int       `json:"max_age"`      // The maximum age (in seconds) of the cookie
	Secure      bool      `json:"secure"`       // Indicates that the cookie should only be transmitted over a secure HTTPS connection
	HTTPOnly    bool      `json:"http_only"`    // Indicates that the cookie is accessible only through the HTTP protocol
	Partitioned bool      `json:"partitioned"`  // Indicates if the cookie is stored in a partitioned cookie jar
	SessionOnly bool      `json:"session_only"` // Indicates if the cookie is a session-only cookie
}

// ResFmt associates a Content Type to a fiber.Handler for c.Format.
// MediaType can also be a file extension such as "json".
type ResFmt struct {
	Handler   func(Ctx) error
	MediaType string
}

// DefaultRes is the default implementation of Res used by DefaultCtx.
//
//go:generate ifacemaker --file res.go --struct DefaultRes --iface Res --pkg fiber --output res_interface_gen.go --not-exported true --iface-comment "Res is an interface for response-related Ctx methods."
type DefaultRes struct {
	c *DefaultCtx
}

// App returns the *App reference to the instance of the Fiber application
func (r *DefaultRes) App() *App {
	return r.c.app
}

// Append the specified value to the HTTP response header field.
// If the header is not already set, it creates the header with the specified value.
// Empty values are skipped: a sender must not generate empty list elements
// (RFC 9110 Section 5.6.1.2).
// Members are compared byte-exactly, because some lists (Link, Cache-Control)
// are not all field names. For Vary field names, use Vary, which folds case.
// Set-Cookie is not a list: each value is written as a line of its own
// (RFC 9110 Section 5.3), unless the response has that line already.
func (r *DefaultRes) Append(field string, values ...string) {
	if len(values) == 0 {
		return
	}
	if utils.EqualFold(field, HeaderSetCookie) {
		appendSetCookie(&r.c.fasthttp.Response.Header, values)
		return
	}
	// Consider all existing field lines combined (RFC 9110 Section 5.2) so
	// the dedup check sees members added on later lines via Header.Add.
	existing, multiLine := peekJoinedResponseHeader(&r.c.fasthttp.Response.Header, field)
	updated := appendUnique(field, utils.UnsafeString(existing), values)
	if utils.IndexControlExceptTab(updated) >= 0 {
		updated = appendUnique(field, utils.UnsafeString(existing), listMembers(values))
	}
	if updated == "" {
		return
	}
	if multiLine || r.storedUnderOtherSpelling(field, existing) {
		r.Del(field)
	}
	r.Set(field, updated)
}

// appendUnique calls the appender of field by name: called through a variable, it would move values to the heap.
func appendUnique(field, list string, values []string) string {
	if freshness.IsDirectives(field) {
		return headerlist.AppendDirectives(list, values)
	}
	return headerlist.AppendUnique(list, values)
}

// appendSetCookie adds a Set-Cookie line to header for each value that is not empty and that no line holds yet.
func appendSetCookie(header *fasthttp.ResponseHeader, values []string) {
	for _, line := range listMembers(values) {
		sent := line == ""
		for _, value := range header.Cookies() {
			sent = sent || string(value) == line
		}
		if !sent {
			header.Add(HeaderSetCookie, line)
		}
	}
}

// listMembers returns values as Set would write them, so that Append finds the ones already listed. A value left with
// nothing but spaces becomes empty, which Append skips.
func listMembers(values []string) []string {
	members := make([]string, len(values))
	for i, value := range values {
		members[i] = utils.TrimSpace(fieldValue(value))
	}
	return members
}

// storedUnderOtherSpelling reports whether the field line Append or Vary read
// for key (existing) is stored under a spelling other than the one Set writes,
// as a lower-case name of a proxied response can be. Without
// DisableHeaderNormalizing, Set only replaces the lines stored under key's own
// spelling, so such a line has to be removed with Del, which removes every
// spelling.
func (r *DefaultRes) storedUnderOtherSpelling(key string, existing []byte) bool {
	return len(existing) > 0 && len(r.c.fasthttp.Response.Header.Peek(key)) == 0
}

// varyAccept is the field list Format and AutoFormat add to Vary. It is
// hoisted because a fresh "..." argument list is a slice the compiler has to
// heap-allocate — Vary's result reaches the header store, so escape analysis
// marks the elements as leaking even though fasthttp copies the bytes — while
// passing an existing slice hands over its backing array. Both callers are
// methods on *DefaultRes, so the Vary they reach is the one below and not
// something a custom Res could substitute; it only reads the field list, which
// makes sharing one array across every request safe.
var varyAccept = []string{HeaderAccept}

func sanitizeFilename(filename string) string {
	// unicode.IsControl matches C0, DEL and the C1 range. The first two are
	// single bytes utils.IndexControl finds word-at-a-time, and C1 can only
	// appear in non-ASCII input, so an all-ASCII name that clears both scans
	// is clean without decoding a rune. That pair measures 24-58% faster than
	// the rune loop across 13- to 90-byte names.
	if utils.IndexControl(filename) == -1 && utils.IsASCII(filename) {
		return utils.TrimSpace(filename)
	}

	for _, r := range filename {
		if unicode.IsControl(r) {
			b := make([]byte, 0, len(filename))
			for _, rr := range filename {
				if !unicode.IsControl(rr) {
					b = utf8.AppendRune(b, rr)
				}
			}
			return utils.TrimSpace(string(b))
		}
	}

	return utils.TrimSpace(filename)
}

func fallbackFilenameIfInvalid(filename string) string {
	// filepath.Base returns a lone separator for a path of separators only, such as "/".
	if filename == "" || filename == "." || filename == string(filepath.Separator) {
		return "download"
	}

	return filename
}

// isExtValueAttrChar reports whether c is an attr-char per RFC 8187 §3.2:
// ALPHA / DIGIT / "!" / "#" / "$" / "&" / "+" / "-" / "." / "^" / "_" /
// "`" / "|" / "~". Every other byte of an ext-value must be pct-encoded.
func isExtValueAttrChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	switch c {
	case '!', '#', '$', '&', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}

// encodeExtValue percent-encodes s as the value-chars of an RFC 8187
// ext-value. URL path/query escaping is not sufficient here: it leaves
// bytes such as ':', '=', and '@' bare, which the ext-value grammar forbids.
func encodeExtValue(s string) string {
	const hex = "0123456789ABCDEF"
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isExtValueAttrChar(c) {
			b = append(b, c)
		} else {
			b = append(b, '%', hex[c>>4], hex[c&0x0F])
		}
	}
	return string(b)
}

// contentDispositionAttachment builds an RFC 6266 Content-Disposition value
// for a sanitized filename: the filename parameter is a quoted-string with
// RFC 9110 §5.6.4 escaping, and non-ASCII names additionally carry an
// RFC 8187 filename* ext-value for interoperability, unless they are no UTF-8,
// the charset that value has to be in.
func contentDispositionAttachment(fname string) string {
	disp := `attachment; filename="` + quotedstring.Escape(fname) + `"`
	if !utils.IsASCII(fname) && utf8.ValidString(fname) {
		disp += `; filename*=UTF-8''` + encodeExtValue(fname)
	}
	return disp
}

// Add appends the value as a new field line, where Append folds values into one
// comma-separated line. The headers fasthttp keeps in a slot of their own are
// the exception: Content-Type, Content-Encoding, Content-Length, Connection,
// Server and Date are replaced, and Transfer-Encoding is ignored because fasthttp
// writes it itself. Fiber's server sends the Date set here only with
// Config.DisableDefaultDate, and the current one in its place otherwise. Set-Cookie is
// slotted too but does append, though Cookie builds that field value for you. Trailer
// accumulates, extending the announced set.
// A key that is not a token is logged and not added, and a control character in val becomes a space; see Set.
func (r *DefaultRes) Add(key, val string) {
	if !fieldname.IsToken(utils.UnsafeBytes(key)) {
		invalidFieldName(key)
		return
	}
	r.c.fasthttp.Response.Header.Add(key, fieldValue(val))
}

// Attachment sets the HTTP response Content-Disposition header field to attachment.
func (r *DefaultRes) Attachment(filename ...string) {
	if len(filename) > 0 {
		fname := filepath.Base(filename[0])
		fname = sanitizeFilename(fname)
		fname = fallbackFilenameIfInvalid(fname)
		// A name without an extension names no type; Type("") would clear the one already set.
		if ext := filepath.Ext(fname); ext != "" {
			r.Type(ext)
		}
		r.setCanonical(HeaderContentDisposition, contentDispositionAttachment(fname))
		return
	}
	r.setCanonical(HeaderContentDisposition, "attachment")
}

func isAttachment(disposition []byte) bool {
	dispositionType, _, _ := bytes.Cut(disposition, []byte(";"))
	return bytes.EqualFold(bytes.TrimSpace(dispositionType), []byte("attachment"))
}

// ClearCookie expires a specific cookie by key on the client side.
// If no key is provided it expires all cookies that came with the request.
//
// A client keeps a cookie under its name, domain and path, and replaces it only with one of the same three
// (RFC 6265 Section 5.3). The expiring cookie carries Path=/, the path Cookie sets when it is given none; without
// a Path attribute it would stand for the directory of the request path (Section 5.1.4) and leave that cookie in
// place. To expire a cookie set with another Path, or with a Domain, call Cookie with both and a past Expires.
//
// A browser keeps a Partitioned cookie in a jar of its own, and the request does not tell which cookies are in it.
// Each name is therefore expired by two Set-Cookie lines, the second one with Partitioned. Where Cookie has to expire
// such a cookie, set Partitioned and SameSite=None as well.
func (r *DefaultRes) ClearCookie(key ...string) {
	request := &r.c.fasthttp.Request
	response := &r.c.fasthttp.Response
	cookie := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(cookie)
	cookie.SetExpire(fasthttp.CookieExpireDelete)
	cookie.SetPath("/")
	if len(key) > 0 {
		for i := range key {
			response.Header.DelCookie(key[i])
			cookie.SetKey(key[i])
			addExpiringCookies(&response.Header, cookie)
		}
		return
	}
	// A delete per request cookie scans every response cookie, the expired ones
	// added here included, so the names are collected first.
	n := 0
	for range request.Header.Cookies() {
		n++
	}
	names := make(map[string]struct{}, n)
	for k := range request.Header.Cookies() {
		names[utils.UnsafeString(k)] = struct{}{}
		response.Header.DelCookieBytes(k)
	}
	for k := range request.Header.Cookies() {
		if _, ok := names[utils.UnsafeString(k)]; !ok {
			continue // a repeated name, already expired
		}
		delete(names, utils.UnsafeString(k))
		cookie.SetKeyBytes(k)
		addExpiringCookies(&response.Header, cookie)
	}
}

// addExpiringCookies adds the two lines that expire the name of cookie, one for each jar a browser may keep it in.
// The partitioned one carries SameSite=None, without which a browser refuses it in a cross-site iframe.
func addExpiringCookies(header *fasthttp.ResponseHeader, cookie *fasthttp.Cookie) {
	cookie.SetPartitioned(false)
	cookie.SetSameSite(fasthttp.CookieSameSiteDisabled)
	cookie.SetSecure(cookieNameAsksSecure(utils.UnsafeString(cookie.Key())))
	header.AddBytesV(HeaderSetCookie, cookie.Cookie())

	cookie.SetSameSite(fasthttp.CookieSameSiteNoneMode)
	cookie.SetPartitioned(true) // sets Secure as well
	header.AddBytesV(HeaderSetCookie, cookie.Cookie())
}

// cookieNameAsksSecure reports whether name carries the __Secure- or __Host- prefix. A client takes a cookie of such
// a name, the one that expires it included, only with the Secure attribute; __Host- also asks for Path=/ and no
// Domain (RFC 6265bis Section 4.1.3). The prefixes match case-insensitively.
func cookieNameAsksSecure(name string) bool {
	return utils.HasPrefixFold(name, "__Secure-") || utils.HasPrefixFold(name, "__Host-")
}

// RequestCtx returns *fasthttp.RequestCtx that carries a deadline
// a cancellation signal, and other values across API boundaries.
func (r *DefaultRes) RequestCtx() *fasthttp.RequestCtx {
	return r.c.fasthttp
}

// Cookie sets a cookie by passing a cookie struct.
//
// The argument is treated as read-only: the normalization this method applies
// (default Path, SessionOnly, and the Secure implied by SameSite=None or
// Partitioned) happens on a local copy, so a caller may reuse the same *Cookie
// template across requests.
func (r *DefaultRes) Cookie(cookie *Cookie) {
	c := *cookie

	if c.Path == "" {
		c.Path = "/"
	}

	if c.SessionOnly {
		c.MaxAge = 0
		c.Expires = time.Time{}
	}

	sameSite, _ := internalcookie.ParseSameSite(c.SameSite)
	if sameSite.RequiresSecure {
		// SameSite=None requires Secure=true per RFC and browser requirements
		c.Secure = true
	}

	// Partitioned requires Secure=true per CHIPS spec
	if c.Partitioned {
		c.Secure = true
	}

	// Surrounding double quotes frame the value (RFC 6265 §4.1.1); they are not part of it.
	value, quoted := unquoteCookieValue(c.Value)

	// Validate before fasthttp's setters can silently replace CR/LF or semicolons;
	// rejection, rather than mutation, is this API's existing contract.
	// The value is checked apart: it can be long, and http.Cookie takes it a byte at a time.
	if utils.IndexNotIn(value, cookieValueBytes) >= 0 {
		return
	}
	hc := &http.Cookie{ //nolint:gosec // G124: http.Cookie missing or has insecure Secure, HttpOnly, or SameSite attribute
		Name:        c.Name,
		Path:        c.Path,
		Domain:      c.Domain,
		Expires:     c.Expires,
		MaxAge:      c.MaxAge,
		Secure:      c.Secure,
		HttpOnly:    c.HTTPOnly,
		SameSite:    sameSite.HTTPMode,
		Partitioned: c.Partitioned,
	}

	if err := hc.Valid(); err != nil {
		// invalid cookies are ignored, same approach as net/http
		return
	}

	// create fasthttp cookie
	fcookie := fasthttp.AcquireCookie()
	fcookie.SetKey(hc.Name)
	// net/http quotes a value with a space or comma, and so does this, although
	// RFC 6265 §4.1.1 allows neither even in quotes. fasthttp drops the quotes on read.
	wireValue := value
	if quoted || utils.IndexAny2(wireValue, ' ', ',') >= 0 {
		wireValue = `"` + wireValue + `"`
	}
	fcookie.SetValue(wireValue)
	// Before SetPath, as it sets the path to "/" itself. A browser refuses a __Host- cookie with any other path.
	fcookie.SetPartitioned(hc.Partitioned)
	if !hc.Partitioned || !utils.HasPrefixFold(hc.Name, "__Host-") {
		fcookie.SetPath(hc.Path)
	}
	fcookie.SetDomain(hc.Domain)

	if !c.SessionOnly {
		fcookie.SetMaxAge(hc.MaxAge)
		fcookie.SetExpire(hc.Expires)
	}

	fcookie.SetSecure(hc.Secure)
	fcookie.SetHTTPOnly(hc.HttpOnly)

	fcookie.SetSameSite(sameSite.FastHTTPMode)

	// Set resp header
	header := &r.c.fasthttp.Response.Header
	internalcookie.DropPartitionedExpiry(header, hc.Name)
	header.SetCookie(fcookie)
	fasthttp.ReleaseCookie(fcookie)
}

// cookieValueBytes holds the bytes http.Cookie.Valid allows in a value.
var cookieValueBytes = simd.NewByteSet(func(c byte) bool {
	return 0x20 <= c && c < 0x7f && c != '"' && c != ';' && c != '\\'
})

// unquoteCookieValue strips one pair of surrounding double quotes. A lone quote
// is left for validation to reject.
func unquoteCookieValue(value string) (string, bool) {
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		return value[1 : len(value)-1], true
	}
	return value, false
}

// GetCookie reads back a cookie this response is set to send, false when the
// name is unset or its value does not parse. Names are case-sensitive and a
// repeat resolves to the first. Writing the copy back through Cookie stamps
// Path=/ on a cookie that carried none, widening its scope — set Path first.
func (r *DefaultRes) GetCookie(name string) (*Cookie, bool) {
	header := &r.c.fasthttp.Response.Header

	fcookie := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(fcookie)

	for key, value := range header.Cookies() {
		if string(key) != name {
			continue
		}
		// Parsed from the yielded value rather than looked up again by name: the
		// lookup discards the parse error, turning a Set-Cookie whose attributes
		// fail to parse into one that silently lost its Path and flags.
		if fcookie.ParseBytes(value) != nil {
			return nil, false
		}
		return responseCookie(fcookie, value), true
	}

	return nil, false
}

// GetCookies returns a copy of every cookie this response is set to send, in
// order, or nil when there are none. Repeated names are kept apart, and an
// unparsable one is skipped. For what the client sent, use Req.Cookies.
//
// Named for GetCookie beside it rather than Cookies, which would collide with
// Req.Cookies under a different signature and stop Ctx satisfying Res.
func (r *DefaultRes) GetCookies() []*Cookie {
	header := &r.c.fasthttp.Response.Header

	fcookie := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(fcookie)

	var cookies []*Cookie
	// Each entry is parsed where it is found: resolving the name against the
	// header again answers with the first cookie of that name once per entry,
	// hiding every later one behind a duplicate of the first.
	for _, value := range header.Cookies() {
		if fcookie.ParseBytes(value) != nil {
			continue
		}
		cookies = append(cookies, responseCookie(fcookie, value))
	}

	return cookies
}

// cookieAttrPresent reports whether a Set-Cookie value carries the named
// attribute. RFC 6265 Section 4.1.1 excludes ";" from cookie-value, so splitting
// on it is safe; the first element is the name=value pair and is skipped.
func cookieAttrPresent(value []byte, attr string) bool {
	_, rest, found := utils.CutByte(value, ';')
	if !found {
		return false
	}

	for len(rest) > 0 {
		part := rest
		if i := bytes.IndexByte(rest, ';'); i >= 0 {
			part, rest = rest[:i], rest[i+1:]
		} else {
			rest = nil
		}
		name, _, _ := utils.CutByte(part, '=')
		if utils.EqualFold(utils.UnsafeString(utils.TrimSpace(name)), attr) {
			return true
		}
	}

	return false
}

// responseCookie converts a parsed Set-Cookie back into the Cookie Res.Cookie
// accepts. fasthttp writes a deletion as "max-age=0" and parses it back as 0,
// so raw is consulted to tell that from an absent attribute.
func responseCookie(fcookie *fasthttp.Cookie, raw []byte) *Cookie {
	cookie := &Cookie{
		Name:        string(fcookie.Key()),
		Value:       string(fcookie.Value()),
		Path:        string(fcookie.Path()),
		Domain:      string(fcookie.Domain()),
		Expires:     fcookie.Expire(),
		MaxAge:      fcookie.MaxAge(),
		Secure:      fcookie.Secure(),
		HTTPOnly:    fcookie.HTTPOnly(),
		SameSite:    internalcookie.FormatSameSite(fcookie.SameSite()),
		Partitioned: fcookie.Partitioned(),
	}
	if cookie.MaxAge == 0 && cookieAttrPresent(raw, "max-age") {
		cookie.MaxAge = -1
	}
	cookie.SessionOnly = cookie.MaxAge == 0 && cookie.Expires.IsZero()

	return cookie
}

// Download transfers the file from path as an attachment.
// Typically, browsers will prompt the user for download.
// By default, the Content-Disposition header filename= parameter is the filepath (this typically appears in the browser dialog).
// Override this default with the filename parameter.
func (r *DefaultRes) Download(file string, filename ...string) error {
	var fname string
	if len(filename) > 0 {
		fname = filepath.Base(filename[0])
	} else {
		fname = filepath.Base(file)
	}
	fname = sanitizeFilename(fname)
	fname = fallbackFilenameIfInvalid(fname)
	r.setCanonical(HeaderContentDisposition, contentDispositionAttachment(fname))
	status := r.c.fasthttp.Response.StatusCode()
	err := r.SendFile(file)
	// Only a served file is an attachment. A status set before the call goes out with the file,
	// one the file server chose instead (304, 412) carries none and comes back without an error.
	if final := r.c.fasthttp.Response.StatusCode(); err != nil ||
		(final != status && (final < StatusOK || final >= StatusMultipleChoices)) {
		r.Del(HeaderContentDisposition)
	}
	return err
}

// Response return the *fasthttp.Response object
// This allows you to use all fasthttp response methods
// https://godoc.org/github.com/valyala/fasthttp#Response
func (r *DefaultRes) Response() *fasthttp.Response {
	return &r.c.fasthttp.Response
}

// formatDefaultMediaType is the sentinel MediaType marking a Format handler as
// the fallback. It is not a media type and is never emitted as a Content-Type.
const formatDefaultMediaType = "default"

// formatContentType returns the Content-Type of a Format offer. Accepts also
// takes a file extension as an offer, which is not a media type, so it is
// resolved the same way here and gets the charset that Type adds. No charset is
// added to a media type or to an offer with parameters.
func formatContentType(offer string) string {
	name, params := splitOffer(offer)
	if strings.IndexByte(name, '/') != -1 {
		return offer
	}
	mimeType := utils.GetMIME(name)
	if params == "" {
		params = defaultCharset(mimeType)
	}
	return mimeType + params
}

// Format performs content-negotiation on the Accept HTTP header.
// It uses Accepts to select a proper format and calls the matching
// user-provided handler function.
// If no accepted format is found, and a format with MediaType "default" is given,
// that default handler is called. If no format is found and no default is given,
// StatusNotAcceptable is sent.
func (r *DefaultRes) Format(handlers ...ResFmt) error {
	if len(handlers) == 0 {
		return ErrNoHandlers
	}

	for i, h := range handlers {
		if h.Handler == nil {
			return fmt.Errorf("format handler is nil for media type %q at index %d", h.MediaType, i)
		}
	}

	// Handlers must see the custom context when the app uses one, as Next does.
	handlerCtx := r.c.ctxForHandlers()

	r.Vary(varyAccept...)

	// Absent means the combined Accept view (RFC 9110 Section 5.2) is empty:
	// no field line, or only empty ones. The joined read matches the field name
	// case-insensitively, the same way Accepts negotiates, so the two entry
	// points agree on whether the client stated a preference.
	acceptRaw := peekJoinedRequestHeader(&r.c.fasthttp.Request.Header, HeaderAccept)
	if len(acceptRaw) == 0 {
		// Without an Accept header the client accepts any media type
		// (RFC 9110 Section 12.5.1), so pick the first non-default handler and
		// use its media type. The literal "default" is not a media type and
		// must not be emitted as a Content-Type value.
		for _, h := range handlers {
			if h.MediaType != formatDefaultMediaType {
				r.c.fasthttp.Response.Header.SetContentType(formatContentType(h.MediaType))
				return h.Handler(handlerCtx)
			}
		}
		return handlers[0].Handler(handlerCtx)
	}

	// Using an int literal as the slice capacity allows for the slice to be
	// allocated on the stack. The number was chosen arbitrarily as an
	// approximation of the maximum number of content types a user might handle.
	// If the user goes over, it just causes allocations, so it's not a problem.
	types := make([]string, 0, 8)
	var defaultHandler Handler
	for _, h := range handlers {
		if h.MediaType == formatDefaultMediaType {
			defaultHandler = h.Handler
			continue
		}
		types = append(types, h.MediaType)
	}
	accept := r.c.DefaultReq.Accepts(types...) //nolint:staticcheck // It is fine to ignore the static check

	if accept == "" {
		if defaultHandler == nil {
			return r.SendStatus(StatusNotAcceptable)
		}
		return defaultHandler(handlerCtx)
	}

	for _, h := range handlers {
		if h.MediaType == accept {
			r.c.fasthttp.Response.Header.SetContentType(formatContentType(h.MediaType))
			return h.Handler(handlerCtx)
		}
	}

	return fmt.Errorf("%w: format: an Accept was found but no handler was called", errUnreachable)
}

// AutoFormat performs content-negotiation on the Accept HTTP header.
// It uses Accepts to select a proper format.
// The supported content types are text/html, text/plain, application/json, application/xml, application/vnd.msgpack, and application/cbor.
// When text/html is selected, the body is treated as plain text and HTML-escaped before being wrapped in a `<p>` element.
// As text, a struct, map, slice, array or pointer is its JSON encoding, unless it is an error or a fmt.Stringer.
// For more flexible content negotiation, use Format.
// If the header is not specified or there is no proper format, text/plain is used.
func (r *DefaultRes) AutoFormat(body any) error {
	// The response is selected based on the Accept header, so let caches know
	// (RFC 9110 Section 12.5.5).
	r.Vary(varyAccept...)

	// Get accepted content type; text/plain when nothing matches.
	accept := MIMETextPlainCharsetUTF8
	if len(peekJoinedRequestHeader(&r.c.fasthttp.Request.Header, HeaderAccept)) > 0 {
		if negotiated := r.c.DefaultReq.Accepts(MIMETextHTMLCharsetUTF8, MIMEApplicationJSONCharsetUTF8, MIMETextPlainCharsetUTF8, MIMEApplicationXMLCharsetUTF8, MIMEApplicationMsgPack, MIMEApplicationCBOR); negotiated != "" { //nolint:staticcheck // It is fine to ignore the static check
			accept = negotiated
		}
	}

	// Set accepted content type
	r.c.fasthttp.Response.Header.SetContentType(accept)

	// Format based on the accept content type
	switch accept {
	case MIMEApplicationJSONCharsetUTF8:
		return r.JSON(body)
	case MIMEApplicationXMLCharsetUTF8:
		return r.XML(body)
	case MIMEApplicationMsgPack:
		return r.MsgPack(body)
	case MIMEApplicationCBOR:
		return r.CBOR(body)
	}

	text, err := bodyText(r.c.app, body)
	if err != nil {
		return err
	}
	if accept == MIMETextHTMLCharsetUTF8 {
		text = "<p>" + template.HTMLEscapeString(text) + "</p>"
	}
	return r.SendString(text)
}

// bodyText returns body as text. A value made of others is encoded as JSON, since %v also prints the fields that
// a struct keeps out of the other formats.
func bodyText(app *App, body any) (string, error) {
	switch val := body.(type) {
	case string:
		return val, nil
	case []byte:
		return app.toString(val), nil
	case error, fmt.Stringer, fmt.Formatter:
		return fmt.Sprintf("%v", val), nil
	}
	switch reflect.ValueOf(body).Kind() {
	case reflect.Struct, reflect.Map, reflect.Slice, reflect.Array, reflect.Pointer:
		raw, err := app.config.JSONEncoder(body)
		return app.toString(raw), err
	default:
		return fmt.Sprintf("%v", body), nil
	}
}

// ContentLength returns what the Content-Length response header declares: a
// length a handler or upstream set, -1 for an unknown-length stream, 0 when
// none is declared. fasthttp fills it in on serialization; see also Res.Body.
func (r *DefaultRes) ContentLength() int {
	return r.c.fasthttp.Response.Header.ContentLength()
}

// ContentType returns the Content-Type response header, the read side of Type.
// With none set it reports what would be sent: fasthttp's default, or "" under
// Config.DisableDefaultContentType. Only valid within the handler.
func (r *DefaultRes) ContentType() string {
	return r.c.app.toString(r.c.fasthttp.Response.Header.ContentType())
}

// Del removes every field line stored under key, whatever case it is spelled in,
// and is a no-op for a header that was never set. Del(HeaderSetCookie) withdraws
// the pending cookies, where ClearCookie expires one in the client's jar.
func (r *DefaultRes) Del(key string) {
	header := &r.c.fasthttp.Response.Header
	// The byte-exact fast path needs both sides canonical: the stored names (a
	// proxied response can hold lower-case ones) and the caller's key, which
	// fasthttp normalizes only while the store does; fieldname.Del checks that.
	canonical := !r.c.app.config.DisableHeaderNormalizing && fieldname.Canonical(header)
	fieldname.Del(header, key, canonical)
}

// Get (a.k.a. GetRespHeader) returns the HTTP response header specified by field.
// Field names are case-insensitive
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting instead.
func (r *DefaultRes) Get(key string, defaultValue ...string) string {
	return defaultString(r.c.app.toString(fieldname.Peek(&r.c.fasthttp.Response.Header, key)), defaultValue)
}

// GetHeaders (a.k.a GetRespHeaders) returns the HTTP response headers.
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting instead.
func (r *DefaultRes) GetHeaders() map[string][]string {
	app := r.c.app
	respHeader := &r.c.fasthttp.Response.Header
	n := respHeader.Len()
	// Pre-allocate map with known header count to avoid reallocations
	headers, slots := make(map[string][]string, n), app.headerSlots(n)
	for k, v := range respHeader.All() {
		appendSharedHeader(headers, slots, app.headerString(k), app.headerString(v))
	}
	return headers
}

// JSON converts any interface or string to JSON.
// Array and slice values encode as JSON arrays,
// except that []byte encodes as a base64-encoded string,
// and a nil slice encodes as the null JSON value.
// If the ctype parameter is given, this method will set the
// Content-Type header equal to ctype. If ctype is not given,
// The Content-Type header will be set to application/json; charset=utf-8.
func (r *DefaultRes) JSON(data any, ctype ...string) error {
	raw, err := r.c.app.config.JSONEncoder(data)
	if err != nil {
		return err
	}

	response := &r.c.fasthttp.Response
	response.SetBodyRaw(raw)
	if len(ctype) > 0 {
		response.Header.SetContentType(ctype[0])
	} else {
		response.Header.SetContentType(MIMEApplicationJSONCharsetUTF8)
	}
	if watching.Load() {
		watchEncode(r.c, data)
	}
	return nil
}

// MsgPack converts any interface or string to MessagePack encoded bytes.
// If the ctype parameter is given, this method will set the
// Content-Type header equal to ctype. If ctype is not given,
// The Content-Type header will be set to application/vnd.msgpack.
func (r *DefaultRes) MsgPack(data any, ctype ...string) error {
	raw, err := r.c.app.config.MsgPackEncoder(data)
	if err != nil {
		return err
	}

	response := &r.c.fasthttp.Response
	response.SetBodyRaw(raw)
	if len(ctype) > 0 {
		response.Header.SetContentType(ctype[0])
	} else {
		response.Header.SetContentType(MIMEApplicationMsgPack)
	}
	if watching.Load() {
		watchEncode(r.c, data)
	}
	return nil
}

// CBOR converts any interface or string to CBOR encoded bytes.
// If the ctype parameter is given, this method will set the
// Content-Type header equal to ctype. If ctype is not given,
// The Content-Type header will be set to application/cbor.
func (r *DefaultRes) CBOR(data any, ctype ...string) error {
	raw, err := r.c.app.config.CBOREncoder(data)
	if err != nil {
		return err
	}

	response := &r.c.fasthttp.Response
	response.SetBodyRaw(raw)
	if len(ctype) > 0 {
		response.Header.SetContentType(ctype[0])
	} else {
		response.Header.SetContentType(MIMEApplicationCBOR)
	}
	if watching.Load() {
		watchEncode(r.c, data)
	}
	return nil
}

// JSONP sends a JSON response with JSONP support.
// This method is identical to JSON, except that it opts-in to JSONP callback support.
// By default, the callback name is simply callback.
//
// The callback name is reduced to a JavaScript member expression: everything
// outside [A-Za-z0-9_$.[]] is dropped. Callers routinely take the name straight
// from the query string, which is what JSONP is for, and the name lands
// verbatim in a same-origin text/javascript body — so an unfiltered one would
// let a request supply arbitrary script for the app's own origin.
func (r *DefaultRes) JSONP(data any, callback ...string) error {
	raw, err := r.c.app.config.JSONEncoder(data)
	if err != nil {
		return err
	}

	cb := defaultJSONPCallback
	if len(callback) > 0 {
		if sanitized := sanitizeJSONPCallback(callback[0]); sanitized != "" {
			cb = sanitized
		}
	}

	// Build JSONP response: callback(data);
	// Not in place: raw may be the current body, if a custom encoder returned what it was given
	buf := bufpool.Pages.Get()
	buf.WriteString(cb)
	buf.WriteByte('(')
	buf.Write(raw)
	buf.WriteString(");")

	r.setCanonical(HeaderXContentTypeOptions, "nosniff")
	r.c.fasthttp.Response.Header.SetContentType(MIMETextJavaScriptCharsetUTF8)
	// Use SetBody (not SetBodyRaw) to copy the bytes before returning buffer to pool
	r.c.fasthttp.Response.SetBody(buf.Bytes())
	bufpool.Pages.Put(buf)
	return nil
}

const defaultJSONPCallback = "callback"

// isJSONPCallbackByte reports whether b may appear in a JSONP callback name. The
// set spells a JavaScript member expression and admits nothing that could open a
// string, comment or statement.
func isJSONPCallbackByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '$' || b == '.' || b == '[' || b == ']'
}

// sanitizeJSONPCallback drops every byte isJSONPCallbackByte rejects, as Express
// and Django do, then requires a member expression, returning "" otherwise.
// Filtering is enough for safety, not correctness: "1.2.3" and "a[" only throw.
func sanitizeJSONPCallback(cb string) string {
	i := 0
	for ; i < len(cb); i++ {
		if !isJSONPCallbackByte(cb[i]) {
			break
		}
	}

	if i != len(cb) {
		out := make([]byte, i, len(cb))
		copy(out, cb[:i])
		for ; i < len(cb); i++ {
			if isJSONPCallbackByte(cb[i]) {
				out = append(out, cb[i])
			}
		}
		cb = utils.UnsafeString(out)
	}

	if !isJSONPMemberExpression(cb) {
		return ""
	}
	return cb
}

// isJSONPMemberExpression reports whether cb is a dotted chain of identifiers
// with optional bracket indexing — the shape a JSONP body may legally call.
func isJSONPMemberExpression(cb string) bool {
	if cb == "" {
		return false
	}
	// "let" is a keyword only where a "[" follows it, and only at the head: an
	// expression statement may not begin "let [", so the body "let[a](…);" is
	// read as a destructuring declaration and is a syntax error. "let(…)",
	// "let.a(…)" and an inner "cb[let[a]]" are all calls and stay allowed.
	if strings.HasPrefix(cb, "let[") {
		return false
	}

	depth := 0
	atStart := true     // expecting the first byte of an identifier
	inIndex := false    // that first byte follows '[', so a number may stand there
	afterClose := false // a ']' just closed an index
	numeric := false    // the open index began with a digit, so it is a number
	isRef := true       // the open token is read as a name, not written as a property
	start := 0          // first byte of the open token
	for i := 0; i < len(cb); i++ {
		switch c := cb[i]; c {
		case '.':
			if atStart || numeric || (isRef && isJSReservedWord(cb[start:i])) {
				return false
			}
			atStart, inIndex, afterClose, isRef = true, false, false, false
		case '[':
			if atStart || numeric || (isRef && isJSReservedWord(cb[start:i])) {
				return false
			}
			depth++
			atStart, inIndex, afterClose, isRef = true, true, false, true
			start = i + 1
		case ']':
			if atStart || depth == 0 {
				return false
			}
			if isRef && !numeric && isJSReservedWord(cb[start:i]) {
				return false
			}
			depth--
			afterClose, numeric, isRef = true, false, false
		default:
			// Only '.', '[' or another ']' may follow a closing bracket, so "cb[0]x"
			// is no member expression. Without this the machine would accept it and
			// emit a body that does not parse.
			if afterClose {
				return false
			}
			if atStart {
				// An identifier may not start with a digit. A bracket index may, and
				// then it is that number alone: "cb[0]" parses, "cb[0x]" does not.
				// Only a token opened by '[' counts — "cb[a.0]" is a property named
				// after a dot, where a digit is as illegal as it is at the top level.
				if c >= '0' && c <= '9' {
					if !inIndex {
						return false
					}
					numeric = true
				}
				atStart, inIndex = false, false
			} else if numeric && (c < '0' || c > '9') {
				return false
			}
		}
	}
	if isRef && !numeric && isJSReservedWord(cb[start:]) {
		return false
	}
	return depth == 0 && !atStart
}

// isJSReservedWord reports whether tok is a word JavaScript will not read as a
// name. Only the positions that are read matter — the head of the expression and
// the head inside each index — since "a.for" and "a[b.class]" name properties,
// which any word may do. Emitting "for({…})" instead just ships a syntax error to
// the browser, so those spellings fall back to the default callback.
func isJSReservedWord(tok string) bool {
	// Only the words a classic script rejects wherever they stand. A JSONP body
	// is loaded by a script tag, so it is parsed under the script goal in sloppy
	// mode, and several words that look reserved are ordinary identifiers there.
	//
	// Absent on purpose: "this", "true", "false" and "null" are keywords, but
	// each is a complete expression, so "this.cb" and "cb[true]" parse. "await"
	// is reserved only in a module or an async function, and "yield" only in
	// strict mode or a generator, so both name a callback here. "let" is
	// contextual in a third way and handled where it is read.
	switch tok {
	case "break", "case", "catch", "class", "const", "continue",
		"debugger", "default", "delete", "do", "else", "enum", "export",
		"extends", "finally", "for", "function", "if", "import", "in",
		"instanceof", "new", "return", "super", "switch",
		"throw", "try", "typeof", "var", "void", "while", "with":
		return true
	default:
		return false
	}
}

// XML converts any interface or string to XML.
// This method also sets the content header to application/xml; charset=utf-8.
func (r *DefaultRes) XML(data any) error {
	raw, err := r.c.app.config.XMLEncoder(data)
	if err != nil {
		return err
	}

	response := &r.c.fasthttp.Response
	response.SetBodyRaw(raw)
	response.Header.SetContentType(MIMEApplicationXMLCharsetUTF8)
	if watching.Load() {
		watchEncode(r.c, data)
	}
	return nil
}

// Links joins the links followed by the property to populate the response's Link HTTP header field.
// Like Express, it adds to a Link header that is already set, such as the preload links
// SendEarlyHints writes, instead of replacing it.
//
// A link target is a URI reference between "<" and ">" (RFC 8288 Section 3), so what one cannot
// hold is percent-encoded as Location encodes it: a ">" would otherwise end the target early and
// leave the rest of the link to be read as its parameters.
func (r *DefaultRes) Links(link ...string) {
	if len(link) == 0 {
		return
	}
	bb := make([]byte, 0, 512) // stays on the stack unless the value is longer; first, prev, next and last fit
	existing, _ := peekJoinedResponseHeader(&r.c.fasthttp.Response.Header, HeaderLink)
	if len(existing) > 0 {
		bb = append(bb, existing...)
		bb = append(bb, ',')
		// The lines are copied into bb; remove them in every spelling so the
		// folded value is not sent beside them.
		r.Del(HeaderLink)
	}
	for i := range link {
		if i%2 == 0 {
			bb = append(bb, '<')
			bb = appendLocation(bb, link[i])
			bb = append(bb, '>')
		} else {
			bb = append(bb, `; rel="`...)
			// The rel value sits inside a quoted-string, so quotes and
			// backslashes must be escaped (RFC 9110 Section 5.6.4).
			bb = append(bb, quotedstring.Escape(link[i])...)
			bb = append(bb, `",`...)
		}
	}
	// The header copies the value.
	r.setCanonical(HeaderLink, utils.TrimRight(utils.UnsafeString(bb), ','))
}

// Location sets the response Location HTTP header to the specified path parameter.
//
// The field value is a URI reference (RFC 9110 Section 10.2.2), so every byte
// that cannot stand in one (RFC 3986 Section 2) is percent-encoded: controls,
// spaces, non-ASCII bytes, "<>\^`{|}, a "%" that starts no escape and a bracket
// outside an IP literal. The escapes path already has are kept, so an encoded
// URL is sent as it was given.
func (r *DefaultRes) Location(path string) {
	if locationSuspectIndex(path, 0) < 0 {
		r.setCanonical(HeaderLocation, path)
		return
	}
	// The header copies the value.
	r.setCanonical(HeaderLocation, utils.UnsafeString(appendLocation(make([]byte, 0, 256), path)))
}

// appendLocation appends location to dst and percent-encodes the bytes that
// cannot stand in a URI reference (RFC 3986 Section 2): the C0 controls, the
// space, DEL, the bytes outside ASCII, "<>\^`{|}, a "%" that starts no escape,
// and "[" and "]" but for the pair around an IP literal (Section 3.2.2).
func appendLocation(dst []byte, location string) []byte {
	const upperHex = "0123456789ABCDEF"
	start := 0
	open, closing := -1, -1
	bracketsRead := false
	for i := locationSuspectIndex(location, 0); i >= 0; {
		c := location[i]
		next := i + 1
		keep := false
		switch c {
		case '%':
			if i+2 < len(location) && unhex(location[i+1]) >= 0 && unhex(location[i+2]) >= 0 {
				keep, next = true, i+3
			}
		case '[', ']':
			if !bracketsRead {
				open, closing = ipLiteralBrackets(location)
				bracketsRead = true
			}
			keep = i == open || i == closing
		default:
			// Every other byte the scan stops at stands nowhere in a URI.
		}
		if !keep {
			dst = append(dst, location[start:i]...)
			dst = append(dst, '%', upperHex[c>>4], upperHex[c&0x0F])
			start = next
		}
		i = locationSuspectIndex(location, next)
	}
	return append(dst, location[start:]...)
}

// ipLiteralBrackets returns the indexes of the brackets around the IP literal
// that is the host of location, as in "http://[::1]:8080/x" and "//[::1]/x", or
// -1, -1 when its host is none.
func ipLiteralBrackets(location string) (open, closing int) { //nolint:nonamedreturns // the pair is two indexes; names say which is which
	start := 0
	if i := strings.IndexAny(location, ":/?#"); i > 0 && location[i] == ':' {
		start = i + 1 // behind the scheme
	}
	if !strings.HasPrefix(location[start:], "//") {
		return -1, -1
	}
	start += 2
	end := len(location)
	if i := strings.IndexAny(location[start:], "/?#"); i >= 0 {
		end = start + i
	}
	// Behind the userinfo, if any.
	open = start + strings.LastIndexByte(location[start:end], '@') + 1
	closing = open + strings.IndexByte(location[open:end], ']')
	if closing < open || location[open] != '[' || (closing+1 < end && location[closing+1] != ':') ||
		!isIPLiteral(location[open+1:closing]) {
		return -1, -1
	}
	return open, closing
}

// isIPLiteral reports whether s is what the brackets of an IP literal hold: an
// IPv6 address, with a zone behind "%25" if it has one (RFC 6874 Section 2), or
// the address of a future version, "v", hex digits, "." and the rest (RFC 3986
// Section 3.2.2).
func isIPLiteral(s string) bool {
	const unreserved = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~"
	if s != "" && s[0]|0x20 == 'v' {
		i := 1
		for i < len(s) && unhex(s[i]) >= 0 {
			i++
		}
		return i > 1 && i+1 < len(s) && s[i] == '.' && strings.Trim(s[i+1:], unreserved+"!$&'()*+,;=:") == ""
	}
	address, zone, hasZone := strings.Cut(s, "%25")
	_, ok := ipv6host.Parse(address)
	// A "%" of the zone starts an escape once appendLocation is done with it.
	return ok && (!hasZone || (zone != "" && strings.Trim(zone, unreserved+"%") == ""))
}

// locationSuspectIndex returns the index of the first byte of s, from i on, that
// appendLocation has to look at, or -1: one no URI holds, a "%" or a bracket.
func locationSuspectIndex(s string, i int) int {
	if i < len(s) && locationSuspects.Contains(s[i]) { // these often come in a row
		return i
	}
	if n := utils.IndexIn(s[i:], locationSuspects); n >= 0 {
		return i + n
	}
	return -1
}

// locationSuspects is scanned for in every redirect and every link target, and nearly all hold none.
var locationSuspects = simd.NewByteSet(func(c byte) bool {
	return c <= ' ' || c >= 0x7f || strings.IndexByte("\"%<>[\\]^`{|}", c) >= 0
})

// OriginalURL contains the original request URL.
// Returned value is only valid within the handler. Do not store any references.
// Make copies or use the Immutable setting to use the value outside the Handler.
func (r *DefaultRes) OriginalURL() string {
	return r.c.OriginalURL()
}

// Redirect returns the Redirect reference.
// Use Redirect().Status() to set custom redirection status code.
// If status is not specified, status defaults to 303 See Other.
// You can use Redirect().To(), Redirect().Route() and Redirect().Back() for redirection.
func (r *DefaultRes) Redirect() *Redirect {
	return r.c.Redirect()
}

// ViewBind Add vars to default view var map binding to template engine.
// Variables are read by the Render method and may be overwritten.
func (r *DefaultRes) ViewBind(vars Map) error {
	return r.c.ViewBind(vars)
}

// getLocationFromRoute gets the URL location from a route using parameters.
// Nil receivers and missing routes return ErrNotFound to match Route.URL semantics.
func (r *DefaultRes) getLocationFromRoute(route *Route, params Map) (string, error) {
	if r == nil || route == nil || route.Path == "" {
		return "", ErrNotFound
	}

	return buildRouteURL(route, params)
}

// GetRouteURL generates URLs to named routes, with parameters. URLs are relative, for example: "/user/1831"
func (r *DefaultRes) GetRouteURL(routeName string, params Map) (string, error) {
	return r.getLocationFromRoute(r.c.app.namedRoute(routeName), params)
}

// Render a template with data and sends a text/html response.
// We support the following engines: https://github.com/gofiber/template
// Render does not modify bind, so a Map may be reused across requests.
func (r *DefaultRes) Render(name string, bind any, layouts ...string) error {
	// Get new buffer from pool
	buf := bufpool.Pages.Get()
	defer bufpool.Pages.Put(buf)

	// Initialize empty bind map if bind is nil
	if bind == nil {
		bind = make(Map)
	} else if bindMap, ok := bind.(Map); ok && (len(r.c.viewBindMap) > 0 || r.c.app.config.PassLocalsToViews) {
		// renderExtensions adds per-request values; keep them out of the caller's map
		merged := make(Map, len(bindMap)+len(r.c.viewBindMap))
		maps.Copy(merged, bindMap)
		bind = merged
	}

	// Pass-locals-to-views, bind, appListKeys
	r.c.renderExtensions(bind)

	rootApp := r.c.app
	var rendered bool

	// A sub-app mounted on a domain only applies to a matching host, so the
	// path scan below cannot find it. Rank it against the plain mounts by how
	// deep its mount path is, so neither borrows the other's engine; a tie
	// goes to the domain mount, which matched the host as well.
	domain := rootApp.domainMountOwner(r.c)
	domainViews, domainLayout := domainMountRender(domain)

	for prefix, app := range rootApp.mountsFor(r.c.runningRoute()) {
		if domain.outranks(mountDepth(prefix)) {
			// The layout applies whether or not the owner brought an engine:
			// a mount configuring only a layout renders through the engine
			// above it, exactly as an ordinary one does.
			if len(layouts) == 0 && domainLayout != "" {
				layouts = []string{domainLayout}
			}

			if domainViews != nil {
				break
			}

			// With no engine of its own the search goes on above the owner, as
			// it does for an ordinary mount — but not through a mount the
			// owner supersedes, which did not serve the request and whose
			// engine is not the owner's to borrow. The top-level app is around
			// every owner.
			if prefix != "" && domain.supersedes(mountDepth(prefix), app) {
				continue
			}
		}
		if prefix == "" || rootApp.mountCoversPath(prefix, r.c.getDetectionPath()) {
			if len(layouts) == 0 && app.config.ViewsLayout != "" {
				layouts = []string{
					app.config.ViewsLayout,
				}
			}

			// Render template from Views
			if !isNilViews(app.config.Views) {
				if err := func() error {
					viewsLock := getViewsLock(app.config.Views)
					viewsLock.RLock()
					defer viewsLock.RUnlock()

					if err := app.config.Views.Render(buf, name, bind, layouts...); err != nil {
						return fmt.Errorf("failed to render: %w", err)
					}

					return nil
				}(); err != nil {
					return err
				}

				rendered = true
				break
			}
		}
	}

	// The layout is already settled: the scan above visits the root mount at
	// worst, which every owner outranks, and applies the owner's layout there.
	if !rendered && domainViews != nil {
		if err := func() error {
			viewsLock := getViewsLock(domainViews.config.Views)
			viewsLock.RLock()
			defer viewsLock.RUnlock()

			if err := domainViews.config.Views.Render(buf, name, bind, layouts...); err != nil {
				return fmt.Errorf("failed to render: %w", err)
			}

			return nil
		}(); err != nil {
			return err
		}

		rendered = true
	}

	if !rendered {
		// Render raw template using 'name' as filepath if no engine is set
		var tmpl *template.Template
		if _, err := readContent(buf, name); err != nil {
			return err
		}
		// Parse a copy: the parse tree keeps substrings of the source, and buf is reused for the output
		tmpl, err := template.New("").Parse(buf.String())
		if err != nil {
			return fmt.Errorf("failed to parse: %w", err)
		}
		buf.Reset()
		// Render template
		if err := tmpl.Execute(buf, bind); err != nil {
			return fmt.Errorf("failed to execute: %w", err)
		}
	}

	response := &r.c.fasthttp.Response

	// Set Content-Type to text/html
	response.Header.SetContentType(MIMETextHTMLCharsetUTF8)
	// Set rendered template to body
	response.SetBody(buf.Bytes())

	return nil
}

func (r *DefaultRes) renderExtensions(bind any) {
	r.c.renderExtensions(bind)
}

// Body returns the response body buffered so far, or nil for a streamed one,
// which draining would de-stream; Written tells those apart. The buffer is live,
// so writing to it writes to the response, and the next write voids it.
func (r *DefaultRes) Body() []byte {
	resp := &r.c.fasthttp.Response
	if resp.IsBodyStream() {
		return nil
	}
	return resp.Body()
}

// ResetBody discards the response body, keeping the status and headers.
// Use it before replacing a partially written body — an error page over a
// half-rendered view, a cached body over a fresh one.
func (r *DefaultRes) ResetBody() {
	r.c.fasthttp.Response.ResetBody()
}

// Written reports whether anything has been written to the response body, so a
// handler that produced one can be told from a handler that did not. A stream
// counts without being drained; a status or header alone does not.
func (r *DefaultRes) Written() bool {
	resp := &r.c.fasthttp.Response
	return resp.IsBodyStream() || len(resp.Body()) > 0
}

// Send sets the HTTP response body without copying it.
// From this point onward the body argument must not be changed.
func (r *DefaultRes) Send(body []byte) error {
	// Write response body
	r.c.fasthttp.Response.SetBodyRaw(body)
	return nil
}

// SendEarlyHints allows the server to hint to the browser what resources a page would need
// so the browser can preload them while waiting for the server's full response. Only Link
// headers already written to the response will be transmitted as Early Hints.
//
// This is a HTTP/2+ feature but all browsers will either understand it or safely ignore it.
//
// NOTE: Older HTTP/1.1 non-browser clients may face compatibility issues.
//
// Once the timeout middleware has answered for the handler, no hints are sent, and a call with a hint to send returns
// fasthttp.ErrTimeout. A blank string does not count as a hint.
//
// See: https://developer.chrome.com/docs/web-platform/early-hints and
// https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Link#syntax
func (r *DefaultRes) SendEarlyHints(hints []string) error {
	if len(hints) == 0 {
		return nil
	}
	header := &r.c.fasthttp.Response.Header
	for _, h := range hints {
		header.Add("Link", h)
	}
	if stream, ok := r.c.fasthttp.Conn().(*httpbridge.StreamConn); ok {
		if r.c.fasthttp.LastTimeoutErrorResponse() != nil {
			return fasthttp.ErrTimeout
		}
		return stream.EarlyHints(fieldname.Lines(header, HeaderLink, fieldname.Canonical(header)))
	}
	// A server MUST NOT send a 1xx response to an HTTP/1.0 (or earlier)
	// client (RFC 9110 Section 15.2), and fasthttp can only write interim
	// responses on real HTTP/1.1 connections, so send the 103 exclusively
	// for HTTP/1.1 requests, and HTTP/2 above. The Link headers still go out on the
	// final response; only the interim 103 is skipped.
	if !r.c.fasthttp.Request.Header.IsHTTP11() {
		return nil
	}
	return r.c.fasthttp.EarlyHints()
}

// sendFileIndexName is the file SendFile serves for a directory.
const sendFileIndexName = "index.html"

// maxSendFileHandlers bounds the handlers an app keeps, one per distinct SendFile
// config; each holds a file cache and a goroutine for as long as it is kept.
const maxSendFileHandlers = 64

// sendFileDrivePath drops the slash fasthttp puts before a Windows drive ("/C:/x"), whose ':' it
// refuses to open otherwise; fasthttp's own ServeFile does the same.
func sendFileDrivePath(ctx *fasthttp.RequestCtx) []byte {
	path := ctx.Path()
	if len(path) >= 4 && path[0] == '/' && path[2] == ':' && path[3] == '/' {
		if letter := path[1] | 0x20; letter >= 'a' && letter <= 'z' {
			return path[1:]
		}
	}
	return path
}

// SendFile transfers the file from the specified path.
// By default, the file is not compressed. To enable compression, set SendFile.Compress to true.
// The Content-Type response HTTP header field is set based on the file's extension.
// If the file extension is missing or invalid, the Content-Type is detected from the file's format.
func (r *DefaultRes) SendFile(file string, config ...SendFile) error {
	// A control byte is no part of a name a client can ask for. One that
	// reached fasthttp's URI parser failed it silently, which left the root
	// path and served the root's index.html instead.
	if utils.IndexControl(utils.UnsafeBytes(file)) >= 0 {
		return ErrNotFound
	}

	var cfg SendFile
	if len(config) > 0 {
		cfg = config[0]
	}

	if cfg.CacheDuration == 0 {
		cfg.CacheDuration = 10 * time.Second
	}

	sf := r.c.app.sendFile(cfg)

	// Keep original path for mutable params
	r.c.pathOriginal = utils.CopyString(r.c.pathOriginal)

	request := &r.c.fasthttp.Request

	// Keep the request's Accept-Encoding: middleware running after this call still needs it.

	// copy of https://github.com/valyala/fasthttp/blob/7cc6f4c513f9e0d3686142e0a1a5aa2f76b3194a/fs.go#L103-L121 with small adjustments
	if file == "" || (!filepath.IsAbs(file) && cfg.FS == nil) {
		// extend relative path to absolute path
		hasTrailingSlash := file != "" && (file[len(file)-1] == '/' || file[len(file)-1] == '\\')

		var err error
		file = filepath.FromSlash(file)
		if file, err = filepath.Abs(file); err != nil {
			return fmt.Errorf("failed to determine abs file path: %w", err)
		}
		if hasTrailingSlash {
			file += "/"
		}
	}

	// convert the path to forward slashes regardless the OS in order to set the URI properly
	// the handler will convert back to OS path separator before opening the file
	file = filepath.ToSlash(file)

	// Restore the original requested URL and URI
	originalURL := utils.CopyString(r.c.OriginalURL())
	defer wiretarget.RestoreURI(r.c.fasthttp, originalURL, wiretarget.SaveURI(r.c.fasthttp))

	// The file server reads the request URI's path, which fasthttp percent-decodes
	// as it is set, so the name goes in escaped and comes out of that decode
	// exactly as given: "100%25.txt" is the file of that name and not "100%.txt",
	// "a?b" is not "a" with a query, and a "..%2Fsecret.txt" that a route
	// parameter carried into filepath.Join stays one segment instead of decoding,
	// after the join was cleaned, into a step out of the caller's directory. Set
	// as the request line instead, "public//x://secret.txt" lost "public//x:" to
	// a scheme and an authority. SetPathBytes copies the escaped name.
	request.URI().SetPathBytes(utils.AppendPathSegmentsEscape(make([]byte, 0, 256), file))

	// The path is the name that is opened, with its dot segments resolved. A copy left by a former version would give
	// away a file that a check on its name in the handler refuses.
	if fspath.CompressedCopy(request.URI().Path()) {
		return ErrNotFound
	}

	// Save status code
	response := &r.c.fasthttp.Response
	status := response.StatusCode()

	// fasthttp wipes the response for a 304, and with it what was set before the call, which has to say what the
	// 200 would: without a guard's "private, no-store" there, MaxAge below would write "max-age" in its place. The
	// header is kept for filestream.NotModified to put back. A 304 needs an If-Modified-Since, which the file server
	// judges, or an If-None-Match, which precondition.Wrap judges against the ETag set ahead. A page sent with an
	// error status is never answered with one, see precondition.Wrap.
	var ahead *fasthttp.Response
	if status < StatusMultipleChoices && precondition.Revalidates(&request.Header, !r.c.app.config.DisableHeaderNormalizing) {
		ahead = fasthttp.AcquireResponse()
		defer fasthttp.ReleaseResponse(ahead)
		response.Header.CopyTo(&ahead.Header)
	}

	// Serve file
	filestream.Serve(r.c.fasthttp, sf.handler, cfg.FS == nil)

	// Get the status code which is set by fasthttp
	fsStatus := response.StatusCode()

	if ahead != nil && fsStatus == StatusNotModified && filestream.NotModified(response, &ahead.Header) {
		r.Vary(HeaderAcceptEncoding)
	}

	// fasthttp answers a directory named without a trailing slash with a
	// redirect to the name with one, the only redirect its file handler
	// issues. Here that name is a filesystem path, not a route, so the
	// redirect could only disclose it: the directory is not found. The
	// Location carries the name escaped, so it is not compared with the
	// name. A name with the trailing slash serves the directory's index.html.
	// The error carries no name either, since the default error handler writes
	// its message to the client.
	if fsStatus == StatusFound {
		response.Header.Del(HeaderLocation)
		response.SetStatusCode(StatusNotFound)
		if status != StatusNotFound {
			return ErrNotFound
		}
		fsStatus = StatusNotFound
	}

	// The error carries no name: it is a filesystem path the error handler would send.
	if status != StatusNotFound && fsStatus == StatusNotFound {
		return ErrNotFound
	}

	// The file server has written no body, so the one there is from before the call.
	if fsStatus == StatusNotFound {
		response.ResetBody()
		response.Header.SetContentType("")
		filestream.DropBodyFields(&response.Header)
		fieldname.DelSet(&response.Header, droppedFields)
		freshness.Withhold(&response.Header)
	}

	// A file that goes out compressed to the clients that take it is selected by Accept-Encoding whatever this one
	// got. The file server says so only on a compressed body: not on the file as stored, and not on a part of it,
	// which it cuts from the stored file alone, though a 206 has to carry the Vary that the 200 to the same request
	// would (RFC 9110 §15.3.7). Without it a cache hands the answer to a client that asked for another one (§12.5.5).
	if cfg.Compress && (fsStatus == StatusOK || fsStatus == StatusPartialContent || fsStatus == StatusNotModified) {
		r.Vary(HeaderAcceptEncoding)
		filecompress.WeakenETag(r.c.fasthttp)
	}

	// A status set before SendFile replaces the file server's 200; a 206, 304 or 416 describes the body sent.
	if status != StatusOK && fsStatus == StatusOK {
		r.Status(status)
	}
	finalStatus := response.StatusCode()

	// Only a served file is an attachment; the header must not leak onto an error such as 416.
	if cfg.Download && finalStatus >= StatusOK && finalStatus < StatusMultipleChoices {
		disposition := "attachment"
		for k, v := range response.Header.All() {
			if utils.EqualFold(utils.UnsafeString(k), HeaderContentDisposition) && isAttachment(v) {
				disposition = string(v)
			}
		}
		fieldname.DelOthers(&response.Header, HeaderContentDisposition)
		r.setCanonical(HeaderContentDisposition, disposition)
	}

	// A 412 or a 416 the file server answered refuses the If-Match, the If-Unmodified-Since or the Range of this
	// request, which no cache keys on. Under the freshness set for the file, a shared cache would keep the refusal for
	// every client that asks for the file: the request handler withholds it if the response still refuses the request
	// once the handlers returned, also what the handler sets once the call returned, which it does without an error.
	// A 412 or 416 the handler set before the call, which the file server answered 200, is the handler's own answer and
	// keeps its fields.
	if fsStatus == StatusPreconditionFailed || fsStatus == StatusRequestedRangeNotSatisfiable {
		freshness.Mark(r.c.fasthttp)
	}

	// Apply cache control header
	if status != StatusNotFound && status != StatusForbidden {
		// An error response such as 416 must not be cached under the file's MaxAge,
		// and a Cache-Control set before the call, a guard's "private" say, is kept.
		if sf.cacheControlValue != "" && finalStatus < StatusBadRequest &&
			!fieldname.Has(&response.Header, HeaderCacheControl) {
			response.Header.Set(HeaderCacheControl, sf.cacheControlValue)
		}

		return nil
	}

	return nil
}

// NoContent replies 204 No Content. SendStatus already discards the body; this
// drops the Content-Type too, since RFC 9110 Section 6.4.1 gives a 204 no
// content to describe. SendStatus(204) keeps it, so the two differ.
func (r *DefaultRes) NoContent() error {
	r.Del(HeaderContentType)

	return r.SendStatus(StatusNoContent)
}

// SendStatus sets the HTTP status code and if the response body is empty,
// it sets the correct status message in the body.
func (r *DefaultRes) SendStatus(status int) error {
	// Settle the status first so the checks below use the one that is sent.
	status = validStatus(status)
	r.c.fasthttp.Response.SetStatusCode(status)

	if statusDisallowsBody(status) {
		resp := &r.c.fasthttp.Response
		resp.ResetBody()
		// ResetBody drops the body but keeps a Content-Length the handler
		// declared. RFC 9110 Section 8.6 forbids that field in a 1xx or 204
		// response only; Fiber drops it for a 205 and a 304 as well, because the
		// length of the body just discarded describes nothing that follows.
		resp.Header.Del(HeaderContentLength)
		return nil
	}

	// Only set status body when there is no response body; Written does not drain a stream
	if !r.Written() {
		return r.SendString(utils.StatusMessage(status))
	}

	return nil
}

// SendString sets the HTTP response body for string types.
// This means no type assertion, recommended for faster performance
func (r *DefaultRes) SendString(body string) error {
	r.c.fasthttp.Response.SetBodyString(body)

	return nil
}

// SendStream sets response body stream and optional body size.
func (r *DefaultRes) SendStream(stream io.Reader, size ...int) error {
	length := -1
	if len(size) > 0 && size[0] >= 0 {
		length = size[0]
	}
	r.c.fasthttp.Response.SetBodyStream(bodystream.Until(r.c.fasthttp, stream, length), length)

	return nil
}

// SendStreamWriter sets response body stream writer
func (r *DefaultRes) SendStreamWriter(streamWriter func(*bufio.Writer)) error {
	filestream.StartWriter(r.c.fasthttp)
	stream := fasthttp.NewStreamReader(streamWriter)
	r.c.fasthttp.Response.SetBodyStream(bodystream.Until(r.c.fasthttp, stream, -1), -1)

	return nil
}

// Set sets the response's HTTP header field to the specified key, value.
// A field name is a token (RFC 9110 Section 5.1), so a key that is not one, such
// as an empty key or one that holds a space, a colon or a non-ASCII byte, names
// no field: the line fasthttp would write under it is malformed. Such a key is
// logged and not set, as Add and Append leave it.
// A field value holds no control character but the tab (RFC 9110 Section 5.5), so
// Set, Add and Append write a space in place of any other.
// Under Config.DisableHeaderNormalizing, Set replaces the field in whatever case it is stored.
// For Set-Cookie, Set always adds a line.
func (r *DefaultRes) Set(key, val string) {
	// Content-Type, which every error response and most handlers set, goes
	// straight to its dedicated slot. SetCanonical ends up in the same setter,
	// but only after copying and scanning the value into a scratch buffer that
	// the setter then copies and scans again, and after dispatching on the
	// name. fasthttp refuses Content-Type as a trailer name, so the name can
	// never be routed to the trailer section instead, and the slot ends up
	// holding the same bytes either way; Test_Res_Set_MatchesHeaderSet checks it.
	if key == HeaderContentType {
		r.c.fasthttp.Response.Header.SetContentType(fieldValue(val))
		return
	}
	// A key already in canonical form skips the normalization fasthttp's Set
	// runs only to arrive at the same bytes, and the second copy of the value
	// it makes on the way; the line stored is the same in either store mode.
	// Test_Res_Set_MatchesHeaderSet keeps the two paths storing it alike.
	if fieldname.IsCanonical(key) {
		r.setCanonical(key, val)
		return
	}
	// A canonical key is a token, so only the other spellings are left to check.
	if !fieldname.IsToken(utils.UnsafeBytes(key)) {
		invalidFieldName(key)
		return
	}
	if r.c.app.config.DisableHeaderNormalizing {
		r.delOtherSpellings(key)
	}
	r.c.fasthttp.Response.Header.Set(key, fieldValue(val))
}

func (r *DefaultRes) setCanonical(key, val string) {
	if r.c.app.config.DisableHeaderNormalizing {
		r.delOtherSpellings(key)
	}
	r.c.fasthttp.Response.Header.SetCanonical(utils.UnsafeBytes(key), utils.UnsafeBytes(fieldValue(val)))
}

// delOtherSpellings removes the lines that Set, which finds only key's own spelling, would leave beside its own under
// DisableHeaderNormalizing. The callers check that option, so the default pays no call. Set-Cookie is left alone, as
// Set adds to it, and so is Content-Length, which has one slot for all spellings and keeps its value when the new one
// is invalid.
func (r *DefaultRes) delOtherSpellings(key string) {
	if !utils.EqualFold(key, HeaderSetCookie) && !utils.EqualFold(key, HeaderContentLength) {
		fieldname.DelOthers(&r.c.fasthttp.Response.Header, key)
	}
}

// fieldValue returns val with a space in place of each control character but the tab. fasthttp replaces only CR and LF.
func fieldValue(val string) string {
	i := utils.IndexControlExceptTab(val)
	if i < 0 {
		return val
	}
	b := []byte(val)
	for ; i < len(b); i++ {
		if c := b[i]; (c < ' ' && c != '\t') || c == 0x7f {
			b[i] = ' '
		}
	}
	return utils.UnsafeString(b)
}

// Status sets the HTTP status for the response.
// This method is chainable.
//
// A status outside 100 to 999 is logged and replaced by 500.
func (r *DefaultRes) Status(status int) Ctx {
	r.c.fasthttp.Response.SetStatusCode(validStatus(status))
	return r.c
}

// StatusCode returns the status code set on the response, the read side of
// Status, and reports 200 until something sets another. After Next it is the
// status the chain settled on.
func (r *DefaultRes) StatusCode() int {
	return r.c.fasthttp.Response.StatusCode()
}

func statusDisallowsBody(status int) bool {
	// As per RFC 9110, 1xx (Informational) responses cannot have a body.
	if status >= 100 && status < 200 {
		return true
	}

	switch status {
	case StatusNoContent, StatusResetContent, StatusNotModified:
		return true
	default:
		return false
	}
}

// Type sets the Content-Type HTTP header to the MIME type specified by the file extension ("json", ".json")
// or to the media type ("application/json") given. A text-based type gets "charset=utf-8" unless a charset is set.
func (r *DefaultRes) Type(extension string, charset ...string) Ctx {
	// GetMIME reads a media type as an unknown file extension, which is application/octet-stream.
	if strings.IndexByte(extension, '/') >= 0 {
		r.c.fasthttp.Response.Header.SetContentTypeBytes(mediaTypeWithCharset(extension, charset...))
		return r.c
	}

	mimeType := utils.GetMIME(extension)

	if len(charset) > 0 {
		r.c.fasthttp.Response.Header.SetContentType(mimeType + "; charset=" + charset[0])
	} else {
		r.c.fasthttp.Response.Header.SetContentType(mimeType + defaultCharset(mimeType))
	}
	return r.c
}

// mediaTypeWithCharset returns mediaType with its parameters and one charset at
// most: the one given, else its own, else the default of its type.
func mediaTypeWithCharset(mediaType string, charset ...string) []byte {
	name, params := splitOffer(mediaType)

	var chosen string
	if len(charset) > 0 {
		chosen = charset[0]
	}

	contentType := append(make([]byte, 0, len(mediaType)+len("; charset=utf-8")), name...)
	for key, value := range mediatype.Params(utils.UnsafeBytes(params)) {
		if !utils.EqualFold(utils.UnsafeString(key), "charset") {
			contentType = append(contentType, "; "...)
			contentType = append(contentType, key...)
			contentType = append(contentType, '=')
			contentType = append(contentType, value...)
		} else if chosen == "" {
			chosen = string(value)
		}
	}

	if chosen == "" {
		return append(contentType, defaultCharset(utilsstrings.ToLower(name))...)
	}
	contentType = append(contentType, "; charset="...)
	return append(contentType, chosen...)
}

// defaultCharset returns the UTF-8 charset parameter for a text-based MIME
// type, and nothing for any other.
func defaultCharset(mimeType string) string {
	if shouldIncludeCharset(mimeType) {
		return "; charset=utf-8"
	}
	return ""
}

// shouldIncludeCharset determines if a MIME type should include UTF-8 charset by default
func shouldIncludeCharset(mimeType string) bool {
	// Everything under text/ gets UTF-8 by default.
	if strings.HasPrefix(mimeType, "text/") {
		return true
	}

	// Explicit application types that should default to UTF-8.
	switch mimeType {
	case MIMEApplicationJSON,
		MIMEApplicationJavaScript,
		MIMEApplicationXML:
		return true
	}

	// Any application/*+json or application/*+xml.
	if strings.HasSuffix(mimeType, "+json") || strings.HasSuffix(mimeType, "+xml") {
		return true
	}

	return false
}

// Vary adds the given header field to the Vary response header.
// This will append the header, if not already listed; otherwise, leaves it listed in the current location.
// Field names are compared case-insensitively (RFC 9110 Section 5.1); the first spelling is kept.
// Per RFC 9110 Section 12.5.5 the wildcard "*" only has meaning as the sole member of the field:
// once "*" is added (or already present), the header is collapsed to a single "*".
func (r *DefaultRes) Vary(fields ...string) {
	if len(fields) == 0 {
		return
	}
	// Peek without copying: the value is only inspected before any write.
	// All field lines are combined (RFC 9110 Section 5.2) so a wildcard on a
	// later line added via Header.Add is still honored.
	existing, multiLine := peekJoinedResponseHeader(&r.c.fasthttp.Response.Header, HeaderVary)
	existingStr := utils.UnsafeString(existing)
	if slices.Contains(fields, "*") || headerlist.Contains(existingStr, "*") {
		if multiLine || r.storedUnderOtherSpelling(HeaderVary, existing) {
			r.Del(HeaderVary)
		}
		r.setCanonical(HeaderVary, "*")
		return
	}
	updated := headerlist.AppendUniqueFold(existingStr, fields)
	if updated == "" {
		return
	}
	if multiLine || r.storedUnderOtherSpelling(HeaderVary, existing) {
		r.Del(HeaderVary)
	}
	r.Set(HeaderVary, updated)
}

// Write appends p into response body.
func (r *DefaultRes) Write(p []byte) (int, error) {
	r.c.fasthttp.Response.AppendBody(p)
	return len(p), nil
}

// Writef appends f & a into response body writer.
func (r *DefaultRes) Writef(f string, a ...any) (int, error) {
	//nolint:wrapcheck // This must not be wrapped
	return fmt.Fprintf(r.c.fasthttp.Response.BodyWriter(), f, a...)
}

// WriteString appends s to response body.
func (r *DefaultRes) WriteString(s string) (int, error) {
	r.c.fasthttp.Response.AppendBodyString(s)
	return len(s), nil
}

// Drop closes the underlying connection without sending any response headers or body.
// This can be useful for silently terminating client connections, such as in DDoS mitigation
// or when blocking access to sensitive endpoints.
func (r *DefaultRes) Drop() error {
	// The untouched response left on the context is never sent: middleware must not take it for the answer.
	answer.MarkDropped(r.c.fasthttp)
	// Or the server goes on to the requests that the client has sent behind this one.
	r.c.fasthttp.Response.SetConnectionClose()
	//nolint:wrapcheck // error wrapping is avoided to keep the operation lightweight and focused on connection closure.
	return r.c.fasthttp.Conn().Close()
}

// End immediately flushes the current response and closes the underlying connection.
//
// It sends a body stream to its end. Do not call it in the function given to SendStreamWriter or Hijack, which must not use the
// Ctx.
//
// After Drop, and once the response is being sent or was sent, End returns net.ErrClosed and does nothing. The latter is so in
// the handler of the sse middleware, and in a handler that goes on after its request timed out.
func (r *DefaultRes) End() error {
	ctx := r.c.fasthttp
	if ctx == nil {
		return nil
	}

	conn := ctx.Conn()
	if conn == nil {
		return nil
	}

	if ctx.LastTimeoutErrorResponse() != nil {
		return answer.ErrEndedLate
	}
	// The response that is sent already ends without this End, and its body may come from the very handler that calls it,
	// as in a stream of the sse middleware. Nothing is sent after c.Drop.
	sent := answer.Of(false, ctx)
	if r.c.isReleased.Load() || sent.Dropped() || sent.Ended() != nil || !r.c.isEnding.CompareAndSwap(false, true) {
		return net.ErrClosed
	}
	defer r.c.isEnding.Store(false)

	// The response is sent before it is back at the middleware in front: encryptcookie encrypts its cookies for that now.
	takeOff := cookielayer.Keep(ctx)
	defer takeOff()
	if err := cookielayer.Send(ctx); err != nil {
		return err
	}
	end := wiretarget.BeginEnd(ctx)
	if end == nil {
		return answer.ErrEndedLate
	}
	return endOn(conn, r.c, end)
}

// endOn calls sendOn and tells end what became of the response, also after a panic.
func endOn(conn net.Conn, c *DefaultCtx, end *wiretarget.End) (err error) { //nolint:nonamedreturns // the deferred function sets it
	isSent := false
	defer func() {
		if !end.Finish(isSent) {
			err = errors.Join(net.ErrClosed, err)
		}
	}()
	isSent, err = sendOn(conn, c, end)
	return err
}

// sendOn writes the response of c to conn at once and closes it. It reports whether any of it may have gone out: if not, the
// ErrorHandler can still answer.
func sendOn(conn net.Conn, c *DefaultCtx, end *wiretarget.End) (bool, error) {
	ctx := c.fasthttp
	// fasthttp marks the answer to HEAD body-less only after the handler returns, and the
	// connection is closed below, so both are announced here.
	if c.sentHead || ctx.Request.Header.IsHead() {
		ctx.Response.SkipBody = true
	}
	// The request handler leaves a 205 or a 2xx to CONNECT without content, and a refusal without freshness, only after the handler
	// returns as well.
	if finish.Needed(ctx.Response.StatusCode(), c.sentConnect) {
		finish.Response(ctx, c.sentConnect)
	}
	if bridge, ok := conn.(interface {
		End(resp *fasthttp.Response, isInTime func() bool) (bool, error)
	}); ok { // net/http's server has the connection
		return bridge.End(&ctx.Response, func() bool { return end.Use(func() {}) })
	}
	ctx.Response.SetConnectionClose()

	// fasthttp arms the write deadline of a request only after its handler returns, so the one on
	// the connection still belongs to the previous response on a keep-alive connection and may have
	// expired: arm it for this write, with the timeout the server uses (app.Server() may have changed it).
	if wt := c.app.server.WriteTimeout; wt > 0 {
		if err := conn.SetWriteDeadline(time.Now().Add(wt)); err != nil {
			return false, err //nolint:wrapcheck // unnecessary to wrap it
		}
	}

	sent := &usedConn{Conn: conn, end: end}
	bw := bufio.NewWriter(sent)
	err := ctx.Response.Write(bw)
	if err == nil {
		err = bw.Flush()
	}
	dropStream(&ctx.Response)
	if sent.isUsed {
		// Closed after a failure as well, as without End: the client would take an error page for the rest of this response.
		err = errors.Join(err, conn.Close())
	}
	return sent.isUsed, err
}

// dropStream closes the body stream that fasthttp leaves on resp if its Read panics. The next one to read it would not expect that.
func dropStream(resp *fasthttp.Response) {
	defer func() { _ = recover() }() //nolint:errcheck // End returns the first panic as an error
	_ = resp.CloseBodyStream()       //nolint:errcheck // not needed
}

// usedConn knows whether anything was written to its connection.
type usedConn struct {
	net.Conn
	end    *wiretarget.End // is asked before that
	isUsed bool
}

func (c *usedConn) Write(p []byte) (n int, err error) { //nolint:nonamedreturns // write sets them
	write := func() { n, err = c.Conn.Write(p) }
	if c.isUsed {
		write()
	} else if c.isUsed = c.end.Use(write); !c.isUsed {
		return 0, net.ErrClosed
	}
	return n, err //nolint:wrapcheck // the caller gets what the connection says
}

// ReadFrom leaves a file to the connection, which can send it without a copy. The header was written before.
func (c *usedConn) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(c.Conn, r) //nolint:wrapcheck // the caller gets what the connection says
}
