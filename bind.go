package fiber

import (
	"cmp"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3/binder"
	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/nilerror"
	"github.com/gofiber/schema"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/fasthttp"
)

// CustomBinder An interface to register custom binders.
type CustomBinder interface {
	Name() string
	MIMETypes() []string
	Parse(c Ctx, out any) error
}

// StructValidator is an interface to register custom struct validator for binding.
type StructValidator interface {
	Validate(out any) error
}

var bindPool = sync.Pool{
	New: func() any {
		return &Bind{
			shouldSkipErrHandling: true,
		}
	},
}

// Bind provides helper methods for binding request data to Go values.
// By default (manual mode), parsing failures are returned as *BindError; use errors.As to extract source and field details.
// With WithAutoHandling(), parsing failures set HTTP 400 and return *Error instead.
type Bind struct {
	ctx                   Ctx
	shouldSkipErrHandling bool
	shouldSkipValidation  bool
	// shouldSkipReport is set while All binds with the other methods, which then leave the report to All, while Body
	// runs a custom binder, whose binds are part of the call Body reported, and while the OnBind handlers run, whose
	// own binds are not reported.
	shouldSkipReport bool
	// shouldMergeNested makes All merge nested structs field by field, see MergeNested.
	shouldMergeNested bool
}

// BindError source constants for BindError.Source.
const (
	BindSourceURI        = "uri"
	BindSourceQuery      = "query"
	BindSourceHeader     = "header"
	BindSourceCookie     = "cookie"
	BindSourceBody       = "body"
	BindSourceRespHeader = "respHeader"
)

// BindSourceAll is BindData.Source for a call of All, which binds every source. It is never a BindError.Source:
// a source that fails within All is named by its own constant.
const BindSourceAll = "all"

// BindData is what OnBind handlers receive for each call of a Bind method, before it decodes anything.
type BindData struct {
	// Out is the value passed to the method.
	Out any
	// Source is BindSourceURI, BindSourceQuery, BindSourceHeader, BindSourceCookie, BindSourceBody or BindSourceAll.
	Source string
	// MediaType is the media type that JSON, XML, Form, CBOR and MsgPack decode; "" for Body and the other methods.
	MediaType string
	// AutoHandling is set when the bind answers its own 400 (WithAutoHandling).
	AutoHandling bool
}

// BindError wraps a binding failure with the source and field that failed.
// Use errors.As(err, &be) to extract it when you need to branch on source
// (e.g. 404 for URI vs 400 for body).
type BindError struct {
	Err    error  // underlying error; use errors.As to inspect
	Source string // binding source: uri, query, body, header, cookie, or respHeader (see BindSource* constants)
	Field  string // struct field or tag key that failed (best-effort, may be empty)
}

func (e *BindError) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("bind %q from %s: %v", e.Field, e.Source, e.Err)
	}
	return fmt.Sprintf("bind from %s: %v", e.Source, e.Err)
}

func (e *BindError) Unwrap() error {
	return e.Err
}

func extractFieldFromError(err error) string {
	if convErr, ok := errors.AsType[schema.ConversionError](err); ok {
		return convErr.Key
	}
	if unknownKey, ok := errors.AsType[schema.UnknownKeyError](err); ok {
		return unknownKey.Key
	}
	if emptyField, ok := errors.AsType[schema.EmptyFieldError](err); ok {
		return emptyField.Key
	}
	if multiErr, ok := errors.AsType[schema.MultiError](err); ok {
		for k := range multiErr {
			return k
		}
	}
	if unmarshalErr, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		return unmarshalErr.Field
	}
	return ""
}

func newBindError(source string, raw error) *BindError {
	return &BindError{Source: source, Field: extractFieldFromError(raw), Err: raw}
}

// AcquireBind returns Bind reference from bind pool.
func AcquireBind() *Bind {
	b, ok := bindPool.Get().(*Bind)
	if !ok {
		panic(errBindPoolTypeAssertion)
	}

	return b
}

// ReleaseBind returns b acquired via Bind to bind pool.
func ReleaseBind(b *Bind) {
	b.release()
	bindPool.Put(b)
}

// releasePooledBinder resets a binder and returns it to its pool.
// It should be used with defer to ensure proper cleanup of pooled binders.
func releasePooledBinder[T interface{ Reset() }](pool *sync.Pool, bind T) {
	bind.Reset()
	binder.PutToThePool(pool, bind)
}

func (b *Bind) release() {
	b.ctx = nil
	b.shouldSkipErrHandling = true
	b.shouldSkipValidation = false
	b.shouldSkipReport = false
	b.shouldMergeNested = false
}

// report passes the call of a bind method to the OnBind handlers of the app, before the method decodes anything.
// With none registered it costs one atomic load.
func (b *Bind) report(source, mediaType string, out any) {
	if b.shouldSkipReport {
		return
	}
	if handlers := b.ctx.App().hooks.onBind.Load(); handlers != nil {
		b.runOnBind(*handlers, source, mediaType, out)
	}
}

// runOnBind runs the OnBind handlers for one bind. The binds a handler makes on the context it receives are not
// reported, so a handler that binds does not run itself again. The reports resume when the handlers return, or when
// one panics, whose panic goes on to the bind's caller.
func (b *Bind) runOnBind(handlers []OnBindHandler, source, mediaType string, out any) {
	data := BindData{Out: out, Source: source, MediaType: mediaType, AutoHandling: !b.shouldSkipErrHandling}
	defer b.resumeReports(b.shouldSkipReport)
	b.shouldSkipReport = true
	for _, handler := range handlers {
		handler(b.ctx, data)
	}
}

// resumeReports puts back the setting runOnBind, All or parseCustom found. They defer this method instead of a
// closure because that is cheaper on their path.
func (b *Bind) resumeReports(skip bool) {
	b.shouldSkipReport = skip
}

// resumeValidation puts back the setting All found, which it defers like resumeReports.
func (b *Bind) resumeValidation(skip bool) {
	b.shouldSkipValidation = skip
}

// WithoutAutoHandling If you want to handle binder errors manually, you can use `WithoutAutoHandling`.
// It's default behavior of binder.
func (b *Bind) WithoutAutoHandling() *Bind {
	b.shouldSkipErrHandling = true

	return b
}

// WithAutoHandling If you want to handle binder errors automatically, you can use `WithAutoHandling`.
// If there's an error, it will return the error and set HTTP status to `400 Bad Request`.
// You must still return on error explicitly
func (b *Bind) WithAutoHandling() *Bind {
	b.shouldSkipErrHandling = false

	return b
}

// SkipValidation enables or disables struct validation. The setting stays on the
// Bind that c.Bind() returns, so it applies to every later bind of the request
// until SkipValidation is called again, and ends with the request.
func (b *Bind) SkipValidation(skip bool) *Bind {
	b.shouldSkipValidation = skip

	return b
}

// ValidationSkipped reports whether SkipValidation turned struct validation off for the binds of the request, so
// code that changes the setting for its own binds can put back what it found.
func (b *Bind) ValidationSkipped() bool {
	return b.shouldSkipValidation
}

// MergeNested makes All merge nested structs field by field, as it merges the fields of the struct it binds:
// a field of a nested struct that an earlier source left at its zero value is filled by a later one. It is off by
// default, which keeps a nested struct that an earlier source set, even partly, as a whole. The setting stays on
// the Bind that c.Bind() returns, so it applies to every later All of the request until MergeNested is called
// again, and ends with the request.
func (b *Bind) MergeNested(merge bool) *Bind {
	b.shouldMergeNested = merge

	return b
}

// MergesNested reports whether MergeNested made All merge nested structs field by field, so code that changes the
// setting for its own binds can put back what it found.
func (b *Bind) MergesNested() bool {
	return b.shouldMergeNested
}

// DecoderMediaType returns the media type of the request body as Body reads it to pick a decoder: lower-cased,
// without parameters, and with a structured syntax suffix read from its last "+", so "application/vnd.api+json"
// and "application/did+ld+json" are "application/json". Ctx.MediaType returns the type as sent instead.
func (b *Bind) DecoderMediaType() string {
	return bindMediaType(&b.ctx.RequestCtx().Request.Header)
}

// BodyBytes returns the request body as the body binders read it: its content codings undone, and a streamed
// body held to BodyLimit. It fails as they do, whatever the response already holds: a Content-Encoding the body
// cannot be decoded from, one that is not implemented and a body past BodyLimit with ErrUnsupportedMediaType,
// ErrNotImplemented and ErrRequestEntityTooLarge (the first two naming the accepted codings in
// Accept-Encoding), and any other read failure as a bind error. Unlike Ctx.Body, it never returns the text of
// an error in the body's place.
func (b *Bind) BodyBytes() ([]byte, error) {
	body, err := b.requestBody()
	if err != nil {
		return nil, b.returnBodyErr(err)
	}
	return body, nil
}

// Check WithAutoHandling/WithoutAutoHandling errors and return it by usage.
func (b *Bind) returnErr(err error) error {
	if nilerror.IsNil(err) {
		return nil
	}

	var fiberErr *Error
	matched := errors.As(err, &fiberErr)
	if matched && fiberErr == nil {
		return nil
	}

	if b.shouldSkipErrHandling {
		return err
	}

	b.ctx.Status(StatusBadRequest)
	return NewError(StatusBadRequest, "Bad request: "+err.Error())
}

// returnBindErr runs returnErr and, if the result is not a *Error, wraps it in *BindError.
// Use for binding parse failures; use returnErr directly for Custom and validation errors.
func (b *Bind) returnBindErr(err error, source string) error {
	if retErr := b.returnErr(err); retErr != nil {
		var fiberErr *Error
		if errors.As(retErr, &fiberErr) && fiberErr != nil {
			return fiberErr
		}
		return newBindError(source, retErr)
	}
	return nil
}

// requestBody returns the request body a body binder decodes, and the error that kept it from being read or
// decoded. Ctx.Body answers such an error itself and returns its text in the body's place, which a decoder would
// take for the payload. A custom context is asked through its own Body, which it may have replaced.
func (b *Bind) requestBody() ([]byte, error) {
	if c, ok := b.ctx.(*DefaultCtx); ok {
		return c.bodyOrError()
	}
	return b.ctx.Body(), nil
}

// returnBodyErr returns the failure of a bind whose request body could not be read or decoded. A Content-Encoding
// Ctx.Body does not undo, one it does not implement and a body past BodyLimit fail the bind with the status it
// answers them with, 415, 501 and 413, and the first two name the codings that are accepted (RFC 9110 Section
// 12.5.3); automatic handling sets that status where it sets 400 for a parse failure. Any other failure, such as a
// body that is not in the coding it names, is a parse failure like the decoder's own.
func (b *Bind) returnBodyErr(err error) error {
	var refusal *Error
	switch {
	case errors.Is(err, ErrUnsupportedMediaType):
		refusal = ErrUnsupportedMediaType
	case errors.Is(err, ErrNotImplemented):
		refusal = ErrNotImplemented
	case errors.Is(err, fasthttp.ErrBodyTooLarge):
		refusal = ErrRequestEntityTooLarge
	default:
		return b.returnBindErr(err, BindSourceBody)
	}

	if refusal != ErrRequestEntityTooLarge {
		b.ctx.Set(HeaderAcceptEncoding, acceptedContentCodings)
	}
	if !b.shouldSkipErrHandling {
		b.ctx.Status(refusal.Code)
	}
	return refusal
}

// Struct validation.
func (b *Bind) validateStruct(out any) error {
	if b.shouldSkipValidation {
		return nil
	}

	validator := b.ctx.App().config.StructValidator
	if validator == nil {
		return nil
	}

	t := reflect.TypeOf(out)
	if t == nil {
		return nil
	}

	// Unwrap pointers (e.g. *T, **T) to inspect the underlying destination type.
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	if t.Kind() != reflect.Struct {
		return nil
	}

	return validator.Validate(out)
}

// Custom To use custom binders, you have to use this method.
// You can register them from RegisterCustomBinder method of Fiber instance.
// They're checked by name, if it's not found, it will return an error.
// NOTE: WithAutoHandling/WithAutoHandling is still valid for Custom binders.
func (b *Bind) Custom(name string, dest any) error {
	binders := b.ctx.App().customBinders
	for _, customBinder := range binders {
		if customBinder.Name() == name {
			if err := b.returnBindErr(customBinder.Parse(b.ctx, dest), name); err != nil {
				return err
			}
			return b.validateStruct(dest)
		}
	}

	return ErrCustomBinderNotFound
}

// Header binds the request header strings into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) Header(out any) error {
	b.report(BindSourceHeader, "", out)
	bind := binder.GetFromThePool[*binder.HeaderBinding](&binder.HeaderBinderPool)
	bind.EnableSplitting = b.ctx.App().config.EnableSplittingOnParsers

	defer releasePooledBinder(&binder.HeaderBinderPool, bind)

	if err := b.returnBindErr(bind.Bind(b.ctx.Request(), out), BindSourceHeader); err != nil {
		return err
	}

	return b.validateStruct(out)
}

// RespHeader binds the response header strings into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) RespHeader(out any) error {
	bind := binder.GetFromThePool[*binder.RespHeaderBinding](&binder.RespHeaderBinderPool)
	bind.EnableSplitting = b.ctx.App().config.EnableSplittingOnParsers

	defer releasePooledBinder(&binder.RespHeaderBinderPool, bind)

	if err := b.returnBindErr(bind.Bind(b.ctx.Response(), out), BindSourceRespHeader); err != nil {
		return err
	}

	return b.validateStruct(out)
}

// Cookie binds the request cookie strings into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
// NOTE: If your cookie is like key=val1,val2; they'll be bound as a slice if your map is map[string][]string. Else, it'll use last element of cookie.
func (b *Bind) Cookie(out any) error {
	b.report(BindSourceCookie, "", out)
	bind := binder.GetFromThePool[*binder.CookieBinding](&binder.CookieBinderPool)
	bind.EnableSplitting = b.ctx.App().config.EnableSplittingOnParsers

	defer releasePooledBinder(&binder.CookieBinderPool, bind)

	if err := b.returnBindErr(bind.Bind(&b.ctx.RequestCtx().Request, out), BindSourceCookie); err != nil {
		return err
	}

	return b.validateStruct(out)
}

// Query binds the query string into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) Query(out any) error {
	b.report(BindSourceQuery, "", out)
	bind := binder.GetFromThePool[*binder.QueryBinding](&binder.QueryBinderPool)
	bind.EnableSplitting = b.ctx.App().config.EnableSplittingOnParsers

	defer releasePooledBinder(&binder.QueryBinderPool, bind)

	if err := b.returnBindErr(bind.Bind(&b.ctx.RequestCtx().Request, out), BindSourceQuery); err != nil {
		return err
	}

	return b.validateStruct(out)
}

// JSON binds the body string into the struct.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) JSON(out any) error {
	b.report(BindSourceBody, MIMEApplicationJSON, out)
	return b.json(out)
}

// json is JSON without the report to the OnBind handlers, for Body, which reports itself.
func (b *Bind) json(out any) error { //nolint:revive // confusing-naming: the twin of JSON that Body calls
	bind := binder.GetFromThePool[*binder.JSONBinding](&binder.JSONBinderPool)
	bind.JSONDecoder = b.ctx.App().Config().JSONDecoder

	defer releasePooledBinder(&binder.JSONBinderPool, bind)

	body, err := b.requestBody()
	if err != nil {
		return b.returnBodyErr(err)
	}
	if err := b.returnBindErr(bind.Bind(body, out), BindSourceBody); err != nil {
		return err
	}

	return b.validateStruct(out)
}

// CBOR binds the body string into the struct.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) CBOR(out any) error {
	b.report(BindSourceBody, MIMEApplicationCBOR, out)
	return b.cbor(out)
}

// cbor is CBOR without the report to the OnBind handlers, for Body, which reports itself.
func (b *Bind) cbor(out any) error { //nolint:revive // confusing-naming: the twin of CBOR that Body calls
	bind := binder.GetFromThePool[*binder.CBORBinding](&binder.CBORBinderPool)
	bind.CBORDecoder = b.ctx.App().Config().CBORDecoder

	defer releasePooledBinder(&binder.CBORBinderPool, bind)

	body, err := b.requestBody()
	if err != nil {
		return b.returnBodyErr(err)
	}
	if err := b.returnBindErr(bind.Bind(body, out), BindSourceBody); err != nil {
		return err
	}
	return b.validateStruct(out)
}

// XML binds the body string into the struct.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) XML(out any) error {
	b.report(BindSourceBody, MIMEApplicationXML, out)
	return b.xml(out)
}

// xml is XML without the report to the OnBind handlers, for Body, which reports itself.
func (b *Bind) xml(out any) error { //nolint:revive // confusing-naming: the twin of XML that Body calls
	bind := binder.GetFromThePool[*binder.XMLBinding](&binder.XMLBinderPool)
	bind.XMLDecoder = b.ctx.App().config.XMLDecoder

	defer releasePooledBinder(&binder.XMLBinderPool, bind)

	body, err := b.requestBody()
	if err != nil {
		return b.returnBodyErr(err)
	}
	if err := b.returnBindErr(bind.Bind(body, out), BindSourceBody); err != nil {
		return err
	}

	return b.validateStruct(out)
}

// Form binds the form into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
// If Content-Type is "application/x-www-form-urlencoded" or "multipart/form-data", it will bind the form values.
// Multipart file fields are supported using *multipart.FileHeader, []*multipart.FileHeader, or *[]*multipart.FileHeader.
func (b *Bind) Form(out any) error {
	b.report(BindSourceBody, MIMEApplicationForm, out)
	return b.form(out)
}

// form is Form without the report to the OnBind handlers, for Body, which reports itself.
func (b *Bind) form(out any) error { //nolint:revive // confusing-naming: the twin of Form that Body calls
	// The Content-Type is deliberately not normalized here: FormBinding.Bind opens
	// by doing it itself, so a fold here would be a second pass over the same
	// header. Body still folds, because it must read the media type to dispatch.
	bind := binder.GetFromThePool[*binder.FormBinding](&binder.FormBinderPool)
	bind.EnableSplitting = b.ctx.App().config.EnableSplittingOnParsers
	bind.MaxBodySize = b.ctx.App().config.BodyLimit

	defer releasePooledBinder(&binder.FormBinderPool, bind)

	if err := b.returnBindErr(bind.Bind(&b.ctx.RequestCtx().Request, out), BindSourceBody); err != nil {
		return err
	}

	return b.validateStruct(out)
}

// URI binds the route parameters into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) URI(out any) error {
	b.report(BindSourceURI, "", out)
	bind := binder.GetFromThePool[*binder.URIBinding](&binder.URIBinderPool)

	defer releasePooledBinder(&binder.URIBinderPool, bind)

	if err := b.returnBindErr(bind.Bind(b.ctx.Route().Params, b.ctx.Params, out), BindSourceURI); err != nil {
		return err
	}

	return b.validateStruct(out)
}

// sentURI is URI for All: it leaves out the route parameters the request omitted, such as an optional :id?, so
// that they do not count as set and a later source can fill their fields. Those keptURIParams names stay in, empty,
// as URI supplies them.
func (b *Bind) sentURI(out any) error {
	bind := binder.GetFromThePool[*binder.URIBinding](&binder.URIBinderPool)

	defer releasePooledBinder(&binder.URIBinderPool, bind)

	params := b.ctx.Route().Params
	sent := params
	var kept map[string]struct{}
	omitted, dropped := false, false
	for i, name := range params {
		if b.ctx.Params(name) == "" {
			if !omitted {
				omitted = true
				kept = keptURIParams(out)
			}
			if !isKeptURIParam(kept, name) {
				if !dropped {
					dropped = true
					sent = params[:i:i] // full, so that an append copies it and leaves the route's own slice alone
				}
				continue
			}
		}
		if dropped {
			sent = append(sent, name)
		}
	}

	return b.returnBindErr(bind.Bind(sent, b.ctx.Params, out), BindSourceURI)
}

var keptURIParamsCache sync.Map // map[reflect.Type]map[string]struct{}

// keptURIParams returns the lowercase names of the route parameters that All supplies as an empty string when the
// request omits them, because leaving them out would change more than whether their field counts as set. It is nil
// if there are none, as for an out that is not a pointer to a struct.
func keptURIParams(out any) map[string]struct{} {
	t := reflect.TypeOf(out)
	if t == nil || t.Kind() != reflect.Pointer || t.Elem().Kind() != reflect.Struct {
		return nil
	}
	t = t.Elem()
	if cached, ok := keptURIParamsCache.Load(t); ok {
		if kept, ok := cached.(map[string]struct{}); ok {
			return kept
		}
	}
	var kept map[string]struct{}
	for name, keep := range uriNames(t, nil) {
		if keep {
			if kept == nil {
				kept = make(map[string]struct{})
			}
			kept[name] = struct{}{}
		}
	}
	keptURIParamsCache.Store(t, kept)
	return kept
}

func isKeptURIParam(kept map[string]struct{}, name string) bool {
	if len(kept) == 0 {
		return false
	}
	_, ok := kept[utilsstrings.ToLower(name)]
	return ok
}

// uriNames returns the lowercase names by which the URI decoder reaches the fields of the struct type t, and whether
// keepsOmittedURI holds for the field of each. As in the decoder, names and not Go field names shadow each other: a
// field of t takes its name from a promoted one, and a name that two embedded structs promote reaches neither. path
// holds the types t is embedded in, so that the recursion ends for a type that embeds a pointer to itself.
func uriNames(t reflect.Type, path []reflect.Type) map[string]bool {
	path = append(path, t)
	names := make(map[string]bool, t.NumField())
	var embedded []reflect.Type
	for i := range t.NumField() {
		f := t.Field(i)
		alias, options, _ := strings.Cut(f.Tag.Get("uri"), ",")
		if alias == "-" {
			continue
		}
		name := utilsstrings.ToLower(cmp.Or(alias, f.Name))
		if _, taken := names[name]; !taken {
			names[name] = keepsOmittedURI(f.Type, options)
		}
		if !f.Anonymous || !isReachable(t, i) {
			continue
		}
		typ := f.Type
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if typ.Kind() == reflect.Struct && !slices.Contains(path, typ) {
			embedded = append(embedded, typ)
		}
	}

	promoted := make(map[string]bool)
	ambiguous := make(map[string]struct{})
	for _, typ := range embedded {
		for name, keep := range uriNames(typ, path) {
			if _, twice := promoted[name]; twice {
				ambiguous[name] = struct{}{}
			}
			promoted[name] = keep
		}
	}
	for name, keep := range promoted {
		_, taken := names[name]
		if _, twice := ambiguous[name]; !taken && !twice {
			names[name] = keep
		}
	}
	return names
}

// keepsOmittedURI reports whether a field of type t with these uri tag options needs its route parameter also when
// the request omitted it: with a default, which would apply otherwise, and with required on a type for which the
// decoder takes an empty value as provided, which would fail otherwise. That is any type but those of a plain kind.
func keepsOmittedURI(t reflect.Type, options string) bool {
	for option := range strings.SplitSeq(options, ",") {
		if value, ok := strings.CutPrefix(option, "default:"); ok && value != "" {
			return true
		}
		if option == "required" && !isPlainKind(t.Kind()) {
			return true
		}
	}
	return false
}

// isPlainKind reports whether the decoder counts an empty value for a required field of kind k as missing. The kind
// alone decides, also for a type that implements encoding.TextUnmarshaler.
func isPlainKind(k reflect.Kind) bool {
	switch k {
	case reflect.Bool, reflect.String, reflect.Float32, reflect.Float64,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	default:
		return false
	}
}

// MsgPack binds the body string into the struct.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) MsgPack(out any) error {
	b.report(BindSourceBody, MIMEApplicationMsgPack, out)
	return b.msgPack(out)
}

// msgPack is MsgPack without the report to the OnBind handlers, for Body, which reports itself.
func (b *Bind) msgPack(out any) error { //nolint:revive // confusing-naming: the twin of MsgPack that Body calls
	bind := binder.GetFromThePool[*binder.MsgPackBinding](&binder.MsgPackBinderPool)
	bind.MsgPackDecoder = b.ctx.App().Config().MsgPackDecoder

	defer releasePooledBinder(&binder.MsgPackBinderPool, bind)

	body, err := b.requestBody()
	if err != nil {
		return b.returnBodyErr(err)
	}
	if err := b.returnBindErr(bind.Bind(body, out), BindSourceBody); err != nil {
		return err
	}

	return b.validateStruct(out)
}

// Body binds the request body into the struct, map[string]string and map[string][]string.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
// It supports decoding the following content types based on the Content-Type header:
// application/json, application/vnd.msgpack, application/xml, text/xml, application/cbor,
// application/x-www-form-urlencoded, multipart/form-data
// Custom binders are checked first, so the first one whose MIMETypes() holds the
// request's content type runs instead of the built-in decoder for that type.
// If neither matches the content type, it will return an ErrUnprocessableEntity error.
func (b *Bind) Body(out any) error {
	b.report(BindSourceBody, "", out)
	ctype := bindMediaType(&b.ctx.RequestCtx().Request.Header)

	// Check custom binders
	binders := b.ctx.App().customBinders
	for _, customBinder := range binders {
		if slices.Contains(customBinder.MIMETypes(), ctype) {
			if err := b.returnBindErr(b.parseCustom(customBinder, out), BindSourceBody); err != nil {
				return err
			}
			return b.validateStruct(out)
		}
	}

	// Parse body accordingly
	switch ctype {
	case MIMEApplicationJSON:
		return b.json(out)
	case MIMEApplicationMsgPack:
		return b.msgPack(out)
	case MIMETextXML, MIMEApplicationXML:
		return b.xml(out)
	case MIMEApplicationCBOR:
		return b.cbor(out)
	case MIMEApplicationForm, MIMEMultipartForm:
		return b.form(out)
	}

	// No suitable content type found
	return ErrUnprocessableEntity
}

// parseCustom runs a custom binder for Body, which has reported the call: the binds the binder makes with the context
// are not reported again. The reports resume however it ends, also when it panics.
func (b *Bind) parseCustom(customBinder CustomBinder, out any) error {
	defer b.resumeReports(b.shouldSkipReport)
	b.shouldSkipReport = true
	return customBinder.Parse(b.ctx, out)
}

type bindSource int

const (
	sourceURI bindSource = iota
	sourceBody
	sourceQuery
	sourceHeader
	sourceCookie
)

type cachedPrecedence struct {
	err     error
	sources []bindSource
}

var bindingPrecedenceCache sync.Map // map[reflect.Type]cachedPrecedence

func getBindingPrecedence(t reflect.Type) ([]bindSource, error) {
	if cached, ok := bindingPrecedenceCache.Load(t); ok {
		if cp, ok := cached.(cachedPrecedence); ok {
			return cp.sources, cp.err
		}
	}
	var precedence []bindSource
	var tagFound bool
	for i := range t.NumField() {
		if tag := t.Field(i).Tag.Get("binding_source"); tag != "" {
			if tagFound {
				err := fmt.Errorf("multiple binding_source tags found on struct %s", t.Name())
				bindingPrecedenceCache.Store(t, cachedPrecedence{err: err, sources: nil})
				return nil, err
			}
			tagFound = true

			parts := strings.SplitSeq(tag, ",")
			for p := range parts {
				sourceName := strings.TrimSpace(p)
				if sourceName == "" {
					continue
				}
				var source bindSource
				switch sourceName {
				case "uri":
					source = sourceURI
				case "body":
					source = sourceBody
				case "query":
					source = sourceQuery
				case "header":
					source = sourceHeader
				case "cookie":
					source = sourceCookie
				default:
					err := fmt.Errorf("unknown binding_source %q", sourceName)
					bindingPrecedenceCache.Store(t, cachedPrecedence{err: err, sources: nil})
					return nil, err
				}

				// check for duplicates
				if !slices.Contains(precedence, source) {
					precedence = append(precedence, source)
				}
			}
		}
	}
	bindingPrecedenceCache.Store(t, cachedPrecedence{err: nil, sources: precedence})
	return precedence, nil
}

// hasBodySource reports whether All binds the body: both Content-Type and body are set.
// Content-Type goes first, so a streamed body All does not bind stays unread. A streamed body that cannot be read
// fails All here, before Body runs, and so for a custom context as well, whose own Body is not asked: a body past
// BodyLimit with 413 where Body decodes what Ctx.Body returns, as Body fails it for DefaultCtx, and with a parse
// failure where Body hands it to the form parser or a custom binder.
func (b *Bind) hasBodySource() (bool, error) {
	req := b.ctx.Request()
	if len(req.Header.ContentType()) == 0 {
		return false, nil
	}
	if err := bodystream.Buffer(req, b.ctx.App().config.BodyLimit); err != nil {
		if b.decodesRequestBody(bindMediaType(&req.Header)) {
			return false, b.returnBodyErr(err)
		}
		return false, b.returnBindErr(err, BindSourceBody)
	}
	return len(req.Body()) > 0, nil
}

// decodesRequestBody reports whether Body binds a body of media type ctype with one of the decoders of what
// Ctx.Body returns, JSON, XML, MsgPack and CBOR, rather than with a custom binder or the form parser.
func (b *Bind) decodesRequestBody(ctype string) bool {
	for _, customBinder := range b.ctx.App().customBinders {
		if slices.Contains(customBinder.MIMETypes(), ctype) {
			return false
		}
	}
	switch ctype {
	case MIMEApplicationJSON, MIMEApplicationMsgPack, MIMETextXML, MIMEApplicationXML, MIMEApplicationCBOR:
		return true
	default:
		return false
	}
}

// All binds values from URI params, the request body, the query string,
// headers, and cookies into the provided struct in precedence order.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
// A streamed body that cannot be read fails it before Body runs, for a custom context as well: one past BodyLimit
// with ErrRequestEntityTooLarge in both modes where Body would decode it as JSON, XML, MsgPack or CBOR.
func (b *Bind) All(out any) error {
	b.report(BindSourceAll, "", out)
	outVal := reflect.ValueOf(out)
	if outVal.Kind() != reflect.Pointer || outVal.Elem().Kind() != reflect.Struct {
		return ErrUnprocessableEntity
	}

	outElem := outVal.Elem()

	sources := make([]func(any) error, 0, 5)
	customPrecedence, err := getBindingPrecedence(outElem.Type())
	if err != nil {
		// Note: A malformed binding_source tag is a programmer error, not a client error.
		// Returning the raw error here bypasses b.returnErr, intentionally resulting in a 500
		// rather than a 400 even in auto-handling mode.
		return err
	}

	if len(customPrecedence) > 0 {
		for _, source := range customPrecedence {
			switch source {
			case sourceURI:
				sources = append(sources, b.sentURI)
			case sourceBody:
				hasBody, err := b.hasBodySource()
				if err != nil {
					return err
				}
				if hasBody {
					sources = append(sources, b.Body)
				}
			case sourceQuery:
				sources = append(sources, b.Query)
			case sourceHeader:
				sources = append(sources, b.Header)
			case sourceCookie:
				sources = append(sources, b.Cookie)
			}
		}
	} else {
		// Precedence: URL Params -> Body -> Query -> Headers -> Cookies
		sources = append(sources, b.sentURI)

		hasBody, err := b.hasBodySource()
		if err != nil {
			return err
		}
		if hasBody {
			sources = append(sources, b.Body)
		}
		sources = append(sources, b.Query, b.Header, b.Cookie)
	}

	// The sources bind without validating; All validates the merged struct. The setting comes back however All
	// ends, also when a source panics and the caller recovers.
	prevSkip := b.shouldSkipValidation
	defer b.resumeValidation(prevSkip)
	b.shouldSkipValidation = true
	// All has reported the call; the methods it binds with do not report it again. The reports resume however All
	// ends, also when a source panics and the caller recovers.
	defer b.resumeReports(b.shouldSkipReport)
	b.shouldSkipReport = true

	// Promoted fields merge one by one, and with MergeNested so do the fields of every struct the sources reach.
	merges := isPromoted
	if b.shouldMergeNested {
		merges = isReachable
	}

	// The pointers mergeStruct follows on its way into out, which it does not follow twice. The stack holds the
	// first of them, so the merge allocates nothing for it.
	path := make([]mergedPointer, 1, 8)
	path[0] = mergedPointer{typ: outVal.Type(), addr: outVal.Pointer()}

	// TODO: Create WithOverrideEmptyValues
	// Bind from each source, but only update unset fields
	for _, bindFunc := range sources {
		tempStruct := reflect.New(outElem.Type()).Interface()
		if err := bindFunc(tempStruct); err != nil {
			return err
		}

		tempStructVal := reflect.ValueOf(tempStruct).Elem()
		mergeStruct(outElem, tempStructVal, merges, path)
	}

	b.shouldSkipValidation = prevSkip
	return b.returnErr(b.validateStruct(out))
}

// mergedPointer is a pointer mergeStruct followed. The type is part of it because an address alone does not name a
// struct: the first field of a struct has the address of the struct.
type mergedPointer struct {
	typ  reflect.Type
	addr uintptr
}

// mergeStruct fills the fields of dst that are still at their zero value from src, a decoded value of the same
// type. A struct field, or a pointer to a struct, that is already set merges field by field where merges reports
// so for it, isPromoted or with MergeNested isReachable, and is kept whole otherwise. path holds the pointers
// followed to dst, the one to out first: a pointer back to a struct that is being merged is not followed again,
// so the recursion ends for values that form a cycle too, as those a custom decoder builds or the caller set on
// out can.
func mergeStruct(dst, src reflect.Value, merges func(t reflect.Type, i int) bool, path []mergedPointer) {
	dstFields := dst.NumField()
	for i := range dstFields {
		dstField := dst.Field(i)
		srcField := src.Field(i)

		// Skip if the destination field is already set.
		// Use reflect.Value.IsZero() directly to avoid Interface() boxing
		// and reflect.ValueOf() overhead — saves ~12 allocs/op on Bind.All().
		if dstField.IsZero() {
			if dstField.CanSet() && srcField.IsValid() {
				dstField.Set(srcField)
				continue
			}
		}

		// A struct that is already set merges field by field where merges says so, like the struct's own fields.
		switch dstField.Kind() {
		case reflect.Struct:
			if !srcField.IsZero() && merges(dst.Type(), i) {
				mergeStruct(dstField, srcField, merges, path)
			}
		case reflect.Pointer:
			if !dstField.IsNil() && !srcField.IsNil() && dstField.Elem().Kind() == reflect.Struct && merges(dst.Type(), i) {
				if ptr := (mergedPointer{typ: dstField.Type(), addr: dstField.Pointer()}); !slices.Contains(path, ptr) {
					mergeStruct(dstField.Elem(), srcField.Elem(), merges, append(path, ptr))
				}
			}
		default:
		}
	}
}

// textUnmarshalerType is the interface of the types that decode themselves from one text value.
var textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()

// isReachable reports whether a source can set the fields of field i of t, a struct or a pointer to one, each on
// its own. None can in an unexported field that is not embedded, nor in one whose type is an
// encoding.TextUnmarshaler: the query, header, cookie and URI binders decode such a type from one value, as JSON
// and XML do, so merging its fields would mix two values into one that no source sent. A type of unexported fields
// only, such as time.Time, has nothing to merge either, since mergeStruct stops at each of them.
func isReachable(t reflect.Type, i int) bool {
	sf := t.Field(i)
	if !sf.IsExported() && !sf.Anonymous {
		return false
	}
	typ := sf.Type
	if typ.Kind() != reflect.Pointer {
		typ = reflect.PointerTo(typ)
	}
	return !typ.Implements(textUnmarshalerType)
}

// bindNameTags are the tags in which a source can give an embedded struct a name of its own.
var bindNameTags = [...]string{"uri", "json", "xml", "cbor", "msgpack", "form", "query", "header", "cookie"}

// isPromoted reports whether the sources promote the fields of field i of t: a name in a bind tag, such as
// `json:"meta"`, makes an embedded struct a nested one for the decoders.
func isPromoted(t reflect.Type, i int) bool {
	sf := t.Field(i)
	if !sf.Anonymous {
		return false
	}
	if sf.Tag == "" {
		return true
	}
	for _, key := range bindNameTags {
		// A bare "-" drops the field, but "-," names it "-".
		if value := sf.Tag.Get(key); value != "-" {
			if name, _, _ := strings.Cut(value, ","); name != "" {
				return false
			}
		}
	}
	return true
}
