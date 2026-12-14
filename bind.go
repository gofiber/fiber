package fiber

import (
	"encoding"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"mime/multipart"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3/binder"
	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/nilerror"
	"github.com/gofiber/schema"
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
	bind := binder.GetFromThePool[*binder.URIBinding](&binder.URIBinderPool)

	defer releasePooledBinder(&binder.URIBinderPool, bind)

	if err := b.returnBindErr(bind.Bind(b.ctx.Route().Params, b.ctx.Params, out), BindSourceURI); err != nil {
		return err
	}

	return b.validateStruct(out)
}

// MsgPack binds the body string into the struct.
// Returns *BindError on parse failure (manual mode) or *Error with status 400 (auto-handling mode).
func (b *Bind) MsgPack(out any) error {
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
	ctype := bindMediaType(&b.ctx.RequestCtx().Request.Header)

	// Check custom binders
	binders := b.ctx.App().customBinders
	for _, customBinder := range binders {
		if slices.Contains(customBinder.MIMETypes(), ctype) {
			if err := b.returnBindErr(customBinder.Parse(b.ctx, out), BindSourceBody); err != nil {
				return err
			}
			return b.validateStruct(out)
		}
	}

	// Parse body accordingly
	switch ctype {
	case MIMEApplicationJSON:
		return b.JSON(out)
	case MIMEApplicationMsgPack:
		return b.MsgPack(out)
	case MIMETextXML, MIMEApplicationXML:
		return b.XML(out)
	case MIMEApplicationCBOR:
		return b.CBOR(out)
	case MIMEApplicationForm, MIMEMultipartForm:
		return b.Form(out)
	}

	// No suitable content type found
	return ErrUnprocessableEntity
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
				sources = append(sources, b.URI)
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
		sources = append(sources, b.URI)

		hasBody, err := b.hasBodySource()
		if err != nil {
			return err
		}
		if hasBody {
			sources = append(sources, b.Body)
		}
		sources = append(sources, b.Query, b.Header, b.Cookie)
	}

	prevSkip := b.shouldSkipValidation
	b.shouldSkipValidation = true

	// TODO: Create WithOverrideEmptyValues
	// Bind from each source, but only update unset fields
	for _, bindFunc := range sources {
		tempStruct := reflect.New(outElem.Type()).Interface()
		if err := bindFunc(tempStruct); err != nil {
			b.shouldSkipValidation = prevSkip
			return err
		}

		tempStructVal := reflect.ValueOf(tempStruct).Elem()
		mergeStruct(outElem, tempStructVal)
	}

	b.shouldSkipValidation = prevSkip
	return b.returnErr(b.validateStruct(out))
}

const maxMergeDepth = 64

var (
	bindJSONUnmarshalerType     = reflect.TypeFor[json.Unmarshaler]()
	bindTextUnmarshalerType     = reflect.TypeFor[encoding.TextUnmarshaler]()
	bindXMLUnmarshalerType      = reflect.TypeFor[xml.Unmarshaler]()
	bindBinaryUnmarshalerType   = reflect.TypeFor[encoding.BinaryUnmarshaler]()
	bindMultipartFileHeaderType = reflect.TypeFor[multipart.FileHeader]()
)

// isAtomicStruct reports whether struct type t is decoded as a single value
// rather than as independent fields that should be merged across sources.
func isAtomicStruct(t reflect.Type) bool {
	if t == bindMultipartFileHeaderType {
		return true
	}
	pt := reflect.PointerTo(t)
	return pt.Implements(bindTextUnmarshalerType) ||
		pt.Implements(bindJSONUnmarshalerType) ||
		pt.Implements(bindXMLUnmarshalerType) ||
		pt.Implements(bindBinaryUnmarshalerType)
}

func mergeStruct(dst, src reflect.Value) {
	mergeStructDepth(dst, src, 0, nil)
}

func mergeStructDepth(dst, src reflect.Value, depth int, active map[uintptr]struct{}) {
	if depth >= maxMergeDepth {
		return
	}
	dstType := dst.Type()
	dstFields := dst.NumField()
	for i := range dstFields {
		dstField := dst.Field(i)
		srcField := src.Field(i)
		if !srcField.IsValid() {
			continue
		}

		switch dstField.Kind() {
		case reflect.Struct:
			sf := dstType.Field(i)
			if !sf.IsExported() && !sf.Anonymous {
				continue
			}
			if srcField.IsZero() {
				continue
			}
			if isAtomicStruct(sf.Type) {
				if dstField.IsZero() && dstField.CanSet() {
					dstField.Set(srcField)
				}
				continue
			}
			if dstField.CanSet() && dstField.IsZero() {
				dstField.Set(srcField)
				continue
			}
			mergeStructDepth(dstField, srcField, depth+1, active)
		case reflect.Pointer:
			if srcField.IsNil() {
				continue
			}
			if dstField.Type().Elem().Kind() == reflect.Struct {
				sf := dstType.Field(i)
				if !sf.IsExported() && !sf.Anonymous {
					continue
				}
				if dstField.IsNil() {
					if dstField.CanSet() {
						dstField.Set(srcField)
					}
					continue
				}
				if isAtomicStruct(sf.Type.Elem()) || dstField.Pointer() == srcField.Pointer() {
					continue
				}
				if !srcField.Elem().IsZero() {
					if active == nil {
						active = make(map[uintptr]struct{})
						if dst.CanAddr() {
							active[dst.UnsafeAddr()] = struct{}{}
						}
					}
					targetAddr := dstField.Pointer()
					if _, seen := active[targetAddr]; seen {
						continue
					}
					active[targetAddr] = struct{}{}
					mergeStructDepth(dstField.Elem(), srcField.Elem(), depth+1, active)
					delete(active, targetAddr)
				}
				continue
			}
			if dstField.IsZero() && dstField.CanSet() {
				dstField.Set(srcField)
			}
		default:
			// Skip if the destination field is already set.
			// Use reflect.Value.IsZero() directly to avoid Interface() boxing
			// and reflect.ValueOf() overhead — saves ~12 allocs/op on Bind.All().
			if dstField.IsZero() && dstField.CanSet() {
				dstField.Set(srcField)
			}
		}
	}
}
