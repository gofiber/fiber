// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 📝 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"bytes"
	"encoding/hex"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/utils/v2"
	"github.com/gofiber/utils/v2/simd"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/schemehost"
	"github.com/gofiber/fiber/v3/internal/urlnorm"
)

// Pool for redirection
var (
	redirectPool = sync.Pool{
		New: func() any {
			return &Redirect{
				status:   StatusSeeOther,
				messages: make(redirectionMsgs, 0),
			}
		},
	}
	oldInputPool = sync.Pool{
		New: func() any {
			return make(map[string][]string)
		},
	}
)

const maxPoolableMapSize = 64

// maxPoolableMessages matches the msgp arrays limit below: a redirect holding more sets no cookie.
const maxPoolableMessages = 256

// maxFlashCookie is what the name and the value of a cookie may take: a browser ignores one that takes more.
const maxFlashCookie = 4096

// FlashCookieName Cookie name to send flash messages when to use redirection.
const (
	FlashCookieName = "fiber_flash"
)

var flashCookieNeedle = []byte(FlashCookieName + "=")

// hasFlashCookie is on the request hot path and runs on every request/response cycle.
// Keep this cheap for users who don't use flash messages:
// 1) a fast raw-header prefilter to avoid unnecessary cookie parsing,
// 2) an exact cookie lookup to avoid prefix false positives (e.g. fiber_flashX).
func hasFlashCookie(header *fasthttp.RequestHeader) bool {
	// A request built programmatically has no raw headers, so the prefilter cannot answer for it.
	if rawHeaders := header.RawHeaders(); len(rawHeaders) > 0 && !containsFlashCookie(rawHeaders) {
		return false
	}

	return header.Cookie(FlashCookieName) != nil
}

const (
	flashCookieAnchor    = len("fiber")  // the '_' of flashCookieNeedle
	flashCookieAnchorGap = len("_flash") // from there to its '='
	maxFlashCookieMisses = 16
	minFlashCookieScan   = 256 // bytes.Contains is as fast on shorter header blocks
)

// containsFlashCookie is bytes.Contains(raw, flashCookieNeedle). That one stops at every 'f' of a
// header block, while a '_' with a '=' six bytes on is rare and takes one vector scan to find.
func containsFlashCookie(raw []byte) bool {
	start := 0
	if len(raw) >= minFlashCookieScan && simd.Accelerated() {
		for range maxFlashCookieMisses {
			i := simd.MemchrPair(raw[start:], '_', '=', flashCookieAnchorGap)
			if i < 0 {
				return false
			}
			i += start
			if i >= flashCookieAnchor && bytes.HasPrefix(raw[i-flashCookieAnchor:], flashCookieNeedle) {
				return true
			}
			start = i + 1
		}
		// A client can fill its headers with near misses, so the rest is not left to this loop.
		start = max(start-flashCookieAnchor, 0)
	}
	return bytes.Contains(raw[start:], flashCookieNeedle)
}

// redirectionMsgs is a struct that used to store flash messages and old input data in cookie using MSGP.
// msgp -file="redirect.go" -o="redirect_msgp.go" -unexported
// Cookie payloads are limited to ~4KB, so keep flash message counts bounded but usable.
//
//msgp:limit arrays:256 maps:32 marshal:true
//msgp:ignore Redirect RedirectConfig OldInputData FlashMessage
type redirectionMsg struct {
	key        string
	value      string
	level      uint8
	isOldInput bool
}

type redirectionMsgs []redirectionMsg

// OldInputData is a struct that holds the old input data.
type OldInputData struct {
	Key   string
	Value string
}

// FlashMessage is a struct that holds the flash message data.
type FlashMessage struct {
	Key   string
	Value string
	Level uint8
}

// Redirect is a struct that holds the redirect data.
type Redirect struct {
	c        *DefaultCtx     // Embed ctx
	seen     []byte          // Copy of the request's flash cookie as last decoded
	messages redirectionMsgs // Flash messages and old input data
	status   int             // Status code of redirection. Default: 303 StatusSeeOther
	parsed   bool            // Whether the request's flash cookie was decoded, seen can be empty then
}

// RedirectConfig A config to use with Redirect().Route()
// You can specify queries or route parameters.
// NOTE: We don't use net/url to parse parameters because of it has poor performance. You have to pass map.
type RedirectConfig struct {
	Params  Map               // Route parameters
	Queries map[string]string // Query map
}

// AcquireRedirect return default Redirect reference from the redirect pool
func AcquireRedirect() *Redirect {
	redirect, ok := redirectPool.Get().(*Redirect)
	if !ok {
		panic(errRedirectTypeAssertion)
	}

	return redirect
}

// ReleaseRedirect returns c acquired via Redirect to redirect pool.
//
// It is forbidden accessing req and/or its members after returning
// it to redirect pool.
func ReleaseRedirect(r *Redirect) {
	// A large WithInput form grows the array past what the cookie can carry; once
	// pooled, every later release would clear all of it.
	if len(r.messages) > maxPoolableMessages {
		return
	}
	r.release()
	redirectPool.Put(r)
}

func (r *Redirect) release() {
	r.status = StatusSeeOther
	// Zero before truncating: WithInput copies the whole request body into these
	// entries, and a bare [:0] leaves those strings reachable from the backing
	// array for as long as the pooled *Redirect lives.
	clear(r.messages[:cap(r.messages)])
	r.messages = r.messages[:0]
	clear(r.seen[:cap(r.seen)]) // holds old input too, and a shorter cookie leaves the end of a longer one behind
	r.seen = r.seen[:0]
	r.parsed = false
	r.c = nil
}

func acquireOldInput() map[string][]string {
	oldInput, ok := oldInputPool.Get().(map[string][]string)
	if !ok {
		return make(map[string][]string)
	}

	return oldInput
}

func releaseOldInput(oldInput map[string][]string) {
	if len(oldInput) > maxPoolableMapSize {
		return
	}

	clear(oldInput)
	oldInputPool.Put(oldInput)
}

// Status sets the status code of redirection.
// If status is not specified, status defaults to 303 See Other.
func (r *Redirect) Status(code int) *Redirect {
	r.status = code

	return r
}

// With You can send flash messages by using With().
// They will be sent as a cookie.
// You can get them by using: Redirect().Messages(), Redirect().Message()
// The cookie payload is MessagePack encoded, so keys and values need no escaping.
// Calling With again with the same key replaces the earlier message.
// No cookie is set when Config.DisableFlashMessages is on.
func (r *Redirect) With(key, value string, level ...uint8) *Redirect {
	// Get level
	var msgLevel uint8
	if len(level) > 0 {
		msgLevel = level[0]
	}

	// Override old message if exists
	for i, msg := range r.messages {
		if msg.key == key && !msg.isOldInput {
			r.messages[i].value = value
			r.messages[i].level = msgLevel

			return r
		}
	}

	r.messages = append(r.messages, redirectionMsg{
		key:   key,
		value: value,
		level: msgLevel,
	})

	return r
}

// WithInput You can send input data by using WithInput().
// They will be sent as a cookie.
// This method can send form, multipart form, query data to redirected route.
// You can get them by using: Redirect().OldInputs(), Redirect().OldInput()
// It does nothing when Config.DisableFlashMessages is on.
func (r *Redirect) WithInput() *Redirect {
	if r.c.app.config.DisableFlashMessages {
		return r
	}

	ctype := bindMediaType(&r.c.RequestCtx().Request.Header)

	oldInput := acquireOldInput()
	defer releaseOldInput(oldInput)

	bind := r.c.Bind()
	switch ctype {
	case MIMEApplicationForm, MIMEMultipartForm:
		bind.report(BindSourceBody, MIMEApplicationForm, oldInput)
		_ = bind.form(oldInput, false) //nolint:errcheck // not needed
	default:
		bind.report(BindSourceQuery, "", oldInput)
		_ = bind.query(oldInput, false) //nolint:errcheck // not needed
	}

	// Add old input data
	for k, values := range oldInput {
		for _, v := range values {
			r.messages = append(r.messages, redirectionMsg{
				key:        k,
				value:      v,
				isOldInput: true,
			})
		}
	}

	return r
}

// Messages Get flash messages.
func (r *Redirect) Messages() []FlashMessage {
	r.reparseFlashMessages()
	if len(r.c.flashMessages) == 0 {
		return nil
	}

	flashMessages := make([]FlashMessage, 0, len(r.c.flashMessages))
	writeIdx := 0

	for _, msg := range r.c.flashMessages {
		if msg.isOldInput {
			r.c.flashMessages[writeIdx] = msg
			writeIdx++
			continue
		}

		flashMessages = append(flashMessages, FlashMessage{
			Key:   msg.key,
			Value: msg.value,
			Level: msg.level,
		})
	}

	for i := writeIdx; i < len(r.c.flashMessages); i++ {
		r.c.flashMessages[i] = redirectionMsg{}
	}

	r.c.flashMessages = r.c.flashMessages[:writeIdx]

	return flashMessages
}

// Message Get flash message by key.
func (r *Redirect) Message(key string) FlashMessage {
	r.reparseFlashMessages()
	if len(r.c.flashMessages) == 0 {
		return FlashMessage{}
	}

	var flashMessage FlashMessage
	found := false
	writeIdx := 0

	for _, msg := range r.c.flashMessages {
		if msg.isOldInput || found || msg.key != key {
			r.c.flashMessages[writeIdx] = msg
			writeIdx++
			continue
		}

		flashMessage = FlashMessage{
			Key:   msg.key,
			Value: msg.value,
			Level: msg.level,
		}
		found = true
	}

	for i := writeIdx; i < len(r.c.flashMessages); i++ {
		r.c.flashMessages[i] = redirectionMsg{}
	}

	r.c.flashMessages = r.c.flashMessages[:writeIdx]

	return flashMessage
}

// OldInputs Get old input data.
func (r *Redirect) OldInputs() []OldInputData {
	r.reparseFlashMessages()

	// Count old inputs first to avoid allocation if none exist
	count := 0
	for _, msg := range r.c.flashMessages {
		if msg.isOldInput {
			count++
		}
	}

	if count == 0 {
		return nil
	}

	inputs := make([]OldInputData, 0, count)
	for _, msg := range r.c.flashMessages {
		if msg.isOldInput {
			inputs = append(inputs, OldInputData{
				Key:   msg.key,
				Value: msg.value,
			})
		}
	}

	return inputs
}

// OldInput Get old input data by key.
func (r *Redirect) OldInput(key string) OldInputData {
	r.reparseFlashMessages()
	msgs := r.c.flashMessages

	for _, msg := range slices.Backward(msgs) {
		if msg.key == key && msg.isOldInput {
			return OldInputData{
				Key:   msg.key,
				Value: msg.value,
			}
		}
	}

	return OldInputData{}
}

// To redirect to the URL derived from the specified path, with specified status.
// The Location is sent as Res.Location sends it: what cannot stand in a URI
// reference is percent-encoded, and the escapes location already has are kept.
func (r *Redirect) To(location string) error {
	r.c.Location(location)
	r.c.Status(r.status)

	r.processFlashMessages()

	return nil
}

// Route redirects to the Route registered in the app with appropriate parameters.
// If you want to send queries or params to route, you should use config parameter.
func (r *Redirect) Route(name string, config ...RedirectConfig) error {
	// Check config
	cfg := RedirectConfig{}
	if len(config) > 0 {
		cfg = config[0]
	}

	// Get location from route name. buildRouteURL already holds the composed
	// path to this origin, so only the query is left to place.
	location, err := r.c.getLocationFromRoute(r.c.App().namedRoute(name), cfg.Params)
	if err != nil {
		return err
	}

	// Check queries
	if len(cfg.Queries) > 0 {
		queryText := make([]byte, 0, 128) // stays on the stack unless the query is longer
		first := true
		for k, v := range cfg.Queries {
			if !first {
				queryText = append(queryText, '&')
			}
			first = false
			queryText = append(queryText, k...)
			queryText = append(queryText, '=')
			// Escape the value so characters like &, =, # or + don't break the
			// query string. Keys are left as-is to preserve the nested-key
			// convention (e.g. `data[0][name]`) used elsewhere.
			queryText = utils.AppendQueryEscape(queryText, v)
		}

		// Concatenated here rather than in a helper: the result goes straight to
		// To, so escape analysis can build it on the stack. Returning it from a
		// function cost an allocation per redirect.
		query := utils.UnsafeString(queryText)
		separator, fragment := queryMergePoint(location)
		if fragment < 0 {
			return r.To(location + separator + query)
		}
		return r.To(location[:fragment] + separator + query + location[fragment:])
	}

	return r.To(location)
}

// queryMergePoint says where a query belongs in location: the separator that
// introduces it, and where the fragment starts, or -1.
func queryMergePoint(location string) (separator string, fragment int) { //nolint:nonamedreturns // the two results are easy to swap without names
	fragment = strings.IndexByte(location, '#')

	query := location
	if fragment >= 0 {
		query = location[:fragment]
	}
	if strings.IndexByte(query, '?') >= 0 {
		return "&", fragment
	}
	return "?", fragment
}

// Back redirect to the URL to referer.
// It validates that the Referer is same-origin to prevent open redirect attacks.
// If the Referer is missing, invalid, or cross-origin, the fallback URL is used.
func (r *Redirect) Back(fallback ...string) error {
	location := r.refererHeader()
	if location != "" {
		// Reject invalid or cross-origin referrers, and redirect to the
		// normalized form so every client resolves it the same way the
		// same-origin check did.
		normalized, ok := r.sameOriginReferer(location)
		if !ok {
			normalized = ""
		}
		location = normalized
	}

	if location == "" {
		// Check fallback URL
		if len(fallback) == 0 {
			err := ErrRedirectBackNoFallback
			r.c.Status(err.Code)

			return err
		}
		location = fallback[0]
	}

	// A 300, 301 or 308 is cacheable by default, and the Referer picks its target.
	if r.status == StatusMultipleChoices || r.status == StatusMovedPermanently || r.status == StatusPermanentRedirect {
		r.c.Vary(HeaderReferer)
	}
	return r.To(location)
}

// refererHeader returns the Referer, matching the field name the way a recipient
// must (RFC 9110 §5.1). Ctx.Get is byte-exact, so under DisableHeaderNormalizing
// a lower-case "referer:" read as absent and Back always took the fallback.
func (r *Redirect) refererHeader() string {
	if v := r.c.Get(HeaderReferer); v != "" {
		return v
	}
	if !r.c.app.config.DisableHeaderNormalizing {
		return ""
	}

	return r.c.app.toString(fieldname.First(&r.c.fasthttp.Request.Header, HeaderReferer, false))
}

// sameOriginReferer reports whether the Referer resolves back to the origin now
// being served, returning the normalized form safe to echo. A browser's
// normalization decides that, not net/url: " //evil.com", "/\evil.com", "///x".
func (r *Redirect) sameOriginReferer(location string) (string, bool) {
	// The normalized value is what gets redirected to, so a client that does
	// not apply these rules itself cannot resolve a different origin than the
	// one validated here.
	location = urlnorm.Referer(location)
	if location == "" {
		return "", false
	}

	// An absolute path stays on the current origin, but "//host" is a
	// network-path reference that switches to another one.
	if location[0] == '/' && !strings.HasPrefix(location, "//") {
		return location, true
	}

	parsed, err := url.Parse(location)
	if err != nil {
		return "", false
	}
	if parsed.Host == "" {
		// A scheme with no authority ("javascript:", "mailto:") is no same-origin
		// reference; anything else is a relative path — except an empty authority
		// ("//?x", "//#f", "//@"), which names no origin and resolves nowhere.
		return location, parsed.Scheme == "" && !strings.HasPrefix(location, "//")
	}
	// A userinfo subcomponent, "@" included, is not to be generated in a field value, and its presence in a
	// reference from an untrusted source is to be treated as an error (RFC 9110 Section 4.2.4). The origin
	// check does not see it, and a user agent sends none in Referer (Section 10.1.3).
	if parsed.User != nil {
		return "", false
	}

	return location, schemehost.Match(parsed.Scheme, parsed.Host, r.c.Scheme(), r.c.Host())
}

// parseFlashMessages decodes the flash cookie of the request; one that does not decode leaves no messages
func (r *Redirect) parseFlashMessages() {
	// UnmarshalMsg re-slices this capacity rather than allocating, and the
	// generated decoder assigns only the fields the message carries — so an empty
	// map keeps whatever the slot held, and the destination must arrive zeroed.
	clear(r.c.flashMessages[:cap(r.c.flashMessages)])
	r.c.flashMessages = r.c.flashMessages[:0]

	// parse flash messages
	cookie := r.c.Cookies(FlashCookieName)
	if cookieValue, err := hex.DecodeString(cookie); err == nil {
		if _, err := r.c.flashMessages.UnmarshalMsg(cookieValue); err != nil {
			// UnmarshalMsg re-slices to the length the payload declared before
			// it decodes any element, so a failure partway leaves the slice
			// holding zero-valued entries. Drop them.
			r.c.flashMessages = r.c.flashMessages[:0]
		}
	}

	r.seen = append(r.seen[:0], cookie...)
	r.parsed = true
}

// reparseFlashMessages decodes the flash cookie again once middleware has rewritten or removed it, as encryptcookie
// does: Fiber reads the cookie before any middleware runs, but not with Config.DisableFlashMessages.
func (r *Redirect) reparseFlashMessages() {
	if r.parsed && string(r.seen) != r.c.Cookies(FlashCookieName) {
		r.parseFlashMessages()
	}
}

// parseAndClearFlashMessages is a method to get flash messages before they are getting removed
func (r *Redirect) parseAndClearFlashMessages() {
	r.parseFlashMessages()

	// Expire the cookie whatever the payload turned out to be, including a
	// hex-decode failure. It is for this request only, so leaving it means
	// re-running hex and msgp on every later request.
	r.expireFlashCookie()
}

// expireFlashCookie has the client drop its flash messages.
func (r *Redirect) expireFlashCookie() {
	r.c.Cookie(&Cookie{
		Name:     FlashCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HTTPOnly: true,
		Secure:   r.c.Secure(),
	})
}

func trimOldInput(msgs redirectionMsgs) redirectionMsgs {
	const (
		maxPayload     = 1500
		maxShortArray  = 15
		longArrayExtra = 2
	)

	var kept redirectionMsgs
	for _, msg := range msgs {
		if !msg.isOldInput {
			kept = append(kept, msg)
		}
	}
	buf, err := kept.MarshalMsg(nil)
	if err != nil {
		return nil
	}

	size := len(buf)
	firstInput := len(kept)
	leftOut := make(map[string]struct{})
	for _, msg := range slices.Backward(msgs) {
		if !msg.isOldInput {
			continue
		}
		if _, ok := leftOut[msg.key]; ok {
			continue
		}
		needed := len(msg.key) + len(msg.value)
		if size+needed <= maxPayload {
			buf, err = msg.MarshalMsg(buf[:0])
			needed = len(buf)
			if len(kept) == maxShortArray {
				needed += longArrayExtra
			}
		}
		if err != nil || size+needed > maxPayload {
			leftOut[msg.key] = struct{}{}
			continue
		}
		size += needed
		kept = append(kept, msg)
	}
	slices.Reverse(kept[firstInput:])
	return kept
}

func flashCookieFits(payload []byte) bool {
	return len(FlashCookieName)+hex.EncodedLen(len(payload)) <= maxFlashCookie
}

// processFlashMessages sets the flash messages and old input data as cookies. Old input data that
// does not fit in a cookie with the messages is left out, and no cookie is set if the messages alone do not fit.
//
// The payload is hex-encoded, not signed, and WithInput copies the whole form
// into it — so the cookie is HTTPOnly, and Secure whenever the request was TLS.
func (r *Redirect) processFlashMessages() {
	if len(r.messages) == 0 || r.c.app.config.DisableFlashMessages {
		return
	}

	val, err := r.messages.MarshalMsg(nil)
	if err != nil || !flashCookieFits(val) {
		if msgs := trimOldInput(r.messages); len(msgs) > 0 {
			val, err = msgs.MarshalMsg(nil)
		}
	}
	if err != nil || !flashCookieFits(val) {
		if len(r.c.fasthttp.Response.Header.PeekCookie(FlashCookieName)) > 0 {
			r.expireFlashCookie() // the messages of a redirect before this one
		}
		return
	}

	dst := make([]byte, hex.EncodedLen(len(val)))
	hex.Encode(dst, val)

	r.c.Cookie(&Cookie{
		Name:        FlashCookieName,
		Value:       r.c.app.toString(dst),
		SessionOnly: true,
		HTTPOnly:    true,
		Secure:      r.c.Secure(),
	})
}
