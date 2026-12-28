package openapi

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
	"github.com/gofiber/fiber/v3/internal/requestwatch"
	"github.com/gofiber/utils/v2"
)

// maxLearnedReads limits the names that are kept per route, because a handler can take a name from the request.
const maxLearnedReads = 64

// formLocation is the location that Config.InferParameter gets for a form field.
const formLocation ParamLocation = "form"

var stringReadType = reflect.TypeFor[string]()

// learnedRead is a value that a handler of a route reads from the request by name.
type learnedRead struct {
	typ    reflect.Type // what it is parsed into; string if it is not parsed
	name   string
	source string // what requestwatch.Read says about it
}

// compareReads orders the reads of a route by their source and name.
func compareReads(a, b learnedRead) int {
	return cmp.Or(cmp.Compare(a.source, b.source), cmp.Compare(a.name, b.name))
}

// is reports whether two reads are of the same value. The spelling of a header can differ, and so can that of a path
// parameter.
func (r *learnedRead) is(other *learnedRead) bool {
	if r.source != other.source {
		return false
	}
	if r.source == fiber.BindSourceHeader || r.source == fiber.BindSourceURI {
		return utils.EqualFold(r.name, other.name)
	}
	return r.name == other.name
}

// location returns where a request to a route of a method has the value: a parameter location, or formLocation.
func (r *learnedRead) location(method string) ParamLocation {
	switch {
	case r.source == requestwatch.SourceForm && isBodylessMethod(method):
		return ParamInQuery // where FormValue looks first
	case r.source == requestwatch.SourceForm, r.source == requestwatch.SourceFile:
		return formLocation
	default:
		return bindLocations[r.source]
	}
}

// Read stores a value that a handler reads, the first time its route does.
func (s *learnedStore) Read(c fiber.Ctx, seen requestwatch.Read) {
	route := c.Route()
	entry := s.route(route)
	if entry.undocumented || (seen.Handler < len(entry.settled) && entry.settled[seen.Handler]) {
		return
	}
	read := learnedRead{typ: seen.Type, name: seen.Key, source: seen.Source}
	if read.source == fiber.BindSourceURI {
		if read.name == "*" || read.name == "+" {
			read.name += "1" // the first wildcard of the pattern
		}
		if !slices.ContainsFunc(route.Params, func(name string) bool { return utils.EqualFold(name, read.name) }) {
			return
		}
	}
	if _, changed := withRead(loaded(&entry.reads), &read); !changed {
		return
	}
	if in := read.location(route.Method); s.inferParameter != nil && in != ParamInPath {
		// As for a document, this is about the route of the request, also if a Use handler reads.
		endpoint := c.Endpoint()
		read.name = strings.Clone(read.name) // it can point into the request's buffer
		if endpoint == nil || !s.inferParameter(endpoint, in, read.name) {
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	reads := loaded(&entry.reads) // another request may have stored the same in the meantime
	at, changed := withRead(reads, &read)
	if !changed {
		return
	}
	next := slices.Clone(reads) // a document may be reading the current array
	if at >= 0 {
		next[at].typ = read.typ
	} else {
		read.name = strings.Clone(read.name) // it can point into the request's buffer
		next = append(next, read)
	}
	entry.reads.Store(&next)
	s.changed(entry)
}

// withRead returns the index of read in the reads of a route, or -1, and whether it adds anything. That is the case for
// a new name, and for a type if the name was only known as text. Of two types, the one whose name comes first is kept,
// whichever a request read first.
func withRead(reads []learnedRead, read *learnedRead) (at int, changed bool) { //nolint:nonamedreturns // two results read better named
	at = slices.IndexFunc(reads, func(known learnedRead) bool { return known.source == read.source && known.name == read.name })
	if at >= 0 {
		known := reads[at].typ
		return at, read.typ != stringReadType && (known == stringReadType || compareTypes(read.typ, known) < 0)
	}
	return at, len(reads) < maxLearnedReads && read.describes()
}

// describes reports whether a read is worth documenting. The pattern of a route already names its path parameters, so a
// read of one only matters if it has a type. A name that looks like data is not published, because a handler can take
// it from the request.
func (r *learnedRead) describes() bool {
	switch r.source {
	case fiber.BindSourceURI:
		return r.typ != stringReadType
	case fiber.BindSourceHeader:
		return !sentByClients(r.name) && namesField(r.name)
	case fiber.BindSourceCookie:
		return namesField(r.name)
	default:
		return namesNestedField(r.name)
	}
}

// namesNestedField does the same as namesField for query parameters and form values, whose names can have keys in
// brackets, as in "filter[status]" and "ids[]".
func namesNestedField(name string) bool {
	base, rest, nested := strings.Cut(name, "[")
	if len(name) > maxFieldName || !namesField(base) {
		return false
	}
	for nested {
		key, after, closed := strings.Cut(rest, "]")
		if !closed || (key != "" && !namesField(key)) {
			return false
		}
		if after == "" {
			return true
		}
		if after[0] != '[' {
			return false
		}
		rest = after[1:]
	}
	return true
}

// clientHeaders are the headers that browsers, HTTP libraries and proxies send on their own, no matter what the API is.
var clientHeaders = map[string]struct{}{
	"Accept": {}, "Authorization": {}, "Baggage": {}, "Cache-Control": {}, "Connection": {}, "Cookie": {}, "Date": {},
	"DNT": {}, "Early-Data": {}, "Expect": {}, "Forwarded": {}, "From": {}, "Host": {}, "Keep-Alive": {},
	"Last-Event-ID": {}, "Max-Forwards": {}, "Origin": {}, "Pragma": {}, "Priority": {}, "Range": {}, "Referer": {},
	"Save-Data": {}, "TE": {}, "Traceparent": {}, "Tracestate": {}, "Trailer": {}, "Transfer-Encoding": {},
	"True-Client-IP": {}, "Upgrade": {}, "Upgrade-Insecure-Requests": {}, "User-Agent": {}, "Via": {}, "X-Real-IP": {},
	"X-Request-ID": {}, "X-Requested-With": {},
}

// clientHeaderPrefixes are the prefixes of more such headers.
var clientHeaderPrefixes = [...]string{"Accept-", "Access-Control-", "CF-", "Content-", "If-", "Proxy-", "Sec-", "X-Amzn-", "X-B3-", "X-Forwarded-"}

// sentByClients reports whether clients send a header without a document telling them to. Handlers ask for such headers
// on every request, nearly always in the spelling of the map, so the map is checked first.
func sentByClients(name string) bool {
	if _, ok := clientHeaders[name]; ok {
		return true
	}
	for _, prefix := range clientHeaderPrefixes {
		if len(name) > len(prefix) && utils.EqualFold(name[:len(prefix)], prefix) {
			return true
		}
	}
	for known := range clientHeaders {
		if utils.EqualFold(known, name) {
			return true
		}
	}
	return false
}

// hostingDirs are the directories of the middleware that runs a handler of the application inside its own handler. What
// is read there counts as read by the application.
var hostingDirs = [...]string{"adaptor", "openapi", "skip", "sse", "timeout"}

// settledHandlers tells which handlers are recognized middleware or other middleware of Fiber, or a combine group of
// nothing else. What they read is documented from their settings, or it is not part of the API, as with a logger.
func settledHandlers(handlers []fiber.Handler) []bool {
	settled := make([]bool, len(handlers))
	for i, handler := range handlers {
		file := siteOf(handler).file
		if group, ok := groupOf(handler, file); ok {
			settled[i] = !slices.Contains(settledHandlers(group.Handlers), false)
			continue
		}
		if path, ok := strings.CutPrefix(file, fiberRoot()+"/middleware/"); ok {
			dir, _, _ := strings.Cut(path, "/")
			settled[i] = !slices.Contains(hostingDirs[:], dir) || path == "openapi/openapi.go" // where New makes its handler
			continue
		}
		_, settled[i] = middlewareInFile(file) // of gofiber/contrib
	}
	return settled
}

// coveringReads returns the reads learned for the Use handlers in front of a route. It leaves out form values, because
// a middleware that looks for a method override in every request would give each route behind it a form. It only
// includes a path parameter if both patterns have it in the same position.
func coveringReads(covering []coveringMiddleware, route *fiber.Route, equal segmentEqual) []learnedRead {
	host, _ := effectiveHost(route.Domains())
	var reads []learnedRead
	for i := range covering {
		cover := &covering[i]
		if len(cover.reads) == 0 || !cover.covers(route, host, equal) {
			continue
		}
		for _, read := range cover.reads {
			switch read.source {
			case requestwatch.SourceForm, requestwatch.SourceFile:
			case fiber.BindSourceURI:
				if sameParam(cover.prefix, route.Path, read.name) {
					reads = append(reads, read)
				}
			default:
				reads = append(reads, read)
			}
		}
	}
	return reads
}

// sameParam reports whether a path parameter is in the same segment of the pattern of a Use route and of the pattern of
// a route it covers. coversRoute never matches a Use pattern that has a parameter behind a wildcard or an optional
// segment, so the segments can be compared by their index.
func sameParam(prefix, path, name string) bool {
	at := paramSegment(prefix, name)
	return at >= 0 && at == paramSegment(path, name)
}

// paramSegment returns the index of the segment of a pattern that holds a path parameter, or -1.
func paramSegment(pattern, name string) int {
	at := 0
	for segment := range strings.SplitSeq(utils.Trim(pattern, '/'), "/") {
		for rest, found := routeTokens(segment), true; found; {
			if _, rest, found = strings.Cut(rest, ":"); !found {
				break
			}
			end := 0
			for end < len(rest) && !parameterEnd[rest[end]] {
				end++
			}
			if utils.EqualFold(rest[:end], name) {
				return at
			}
		}
		at++
	}
	return -1
}

// addedReads combines the reads in front of a route with those of its own handlers. Each value is listed once, with the
// type that the handler closest to the route parses it into.
func addedReads(outer, own []learnedRead) []learnedRead {
	var reads []learnedRead
	for _, read := range slices.Concat(outer, own) {
		at := slices.IndexFunc(reads, func(known learnedRead) bool { return known.is(&read) })
		switch {
		case at < 0:
			reads = append(reads, read)
		case read.typ != stringReadType:
			reads[at].typ = read.typ
		default:
		}
	}
	return reads
}

// readSchema returns the schema of a value that is parsed into t. A []byte holds the text as it was sent, so it is a
// string.
func readSchema(t reflect.Type) any {
	if t.Kind() == reflect.Slice {
		return ""
	}
	return reflect.Zero(t).Interface()
}

// readParameters documents what the handlers of a route read from the query, the headers and the cookies. It skips the
// parameters in known, which the route, the config or the middleware document already.
func (b *specBuilder) readParameters(r *fiber.Route, facts *routeFacts, known []RouteParameter) []RouteParameter {
	var parameters []RouteParameter
	for _, read := range facts.reads {
		in := read.location(r.Method)
		if in == formLocation || in == ParamInPath || (in == ParamInQuery && facts.doc.strictQuery) {
			continue
		}
		object := in == ParamInQuery // "filter[status]" is a key of the object "filter", and "ids[]" is the list "ids"
		if documents(known, in, read.name, object) || documents(parameters, in, read.name, object) || !b.infersParameter(r, in, read.name) {
			continue
		}
		if b.schemes.presents(credential{in: string(in), name: read.name}, b.requirementsOf(facts)) {
			continue // the scheme documents it
		}
		if in == ParamInCookie && facts.anySetting(kindCSRF, func(info *handlerinfo.Info) bool { return info.Cookie == read.name }) {
			continue // the csrf middleware reads its cookie for a handler that calls its DeleteToken
		}
		parameters = append(parameters, RouteParameter{Name: read.name, In: in, Schema: readSchema(read.typ)})
	}
	return parameters
}

// requirementsOf returns the security requirements of a route, or those of the document if the route has none of its
// own.
func (b *specBuilder) requirementsOf(facts *routeFacts) []map[string][]string {
	if facts.security != nil {
		return *facts.security
	}
	return b.cfg.Security
}

func (b *specBuilder) infersParameter(r *fiber.Route, in ParamLocation, name string) bool {
	return b.cfg.InferParameter == nil || b.cfg.InferParameter(r, in, name)
}

// readPathSchema returns the schema of a path parameter that a handler parses, or nil. name is its name in the pattern
// of the route, which another parameter can have in the document.
func (b *specBuilder) readPathSchema(facts *routeFacts, name string) map[string]any {
	for _, read := range facts.reads {
		if read.source == fiber.BindSourceURI && utils.EqualFold(read.name, name) {
			return b.reg.resolve(readSchema(read.typ))
		}
	}
	return nil
}

// readBody adds the form values and files that the handlers of a route read to the body that their binds document, if
// there is one. Other media types of that body stay as they are. A body that the route declares, or that has no form,
// is returned unchanged.
func (b *specBuilder) readBody(r *fiber.Route, facts *routeFacts) *RouteRequestBody {
	body := facts.doc.RequestBody
	if !facts.bodyOpen || isBodylessMethod(r.Method) || (facts.ownConsumes != "" && !isFormMediaType(facts.ownConsumes)) {
		return body
	}
	fields, upload := b.formFields(r, facts)
	if len(fields) == 0 {
		return body
	}
	forms := []string{fiber.MIMEApplicationForm, fiber.MIMEMultipartForm}
	switch {
	case facts.ownConsumes != "":
		forms = []string{facts.ownConsumes}
	case upload:
		forms = forms[1:]
	default:
	}
	if body == nil {
		return &RouteRequestBody{MediaTypes: forms, Schema: map[string]any{schemaKeyType: schemaTypeObject, schemaKeyProperties: fields}}
	}
	others := body.MediaTypes
	if len(others) == 0 && facts.bodyType != "" { // Bind().Body takes any media type a binder reads
		others = []string{facts.bodyType}
	} else if !slices.ContainsFunc(others, isFormMediaType) {
		return body
	}
	joined := &RouteRequestBody{Required: body.Required, Content: make(map[string]RouteMediaType, len(others)+len(forms))}
	for _, mediaType := range others {
		if !isFormMediaType(mediaType) {
			joined.Content[mediaType] = RouteMediaType{Schema: body.Schema}
		}
	}
	form := b.joinedForm(body.Schema, fields)
	for _, mediaType := range forms {
		joined.Content[mediaType] = form
	}
	return joined
}

// formFields returns the fields that the handlers of a route read from a form, by name, with their schemas, and whether
// one of them is a file. A name that is read both as a value and as a file is a file.
func (b *specBuilder) formFields(r *fiber.Route, facts *routeFacts) (fields map[string]any, upload bool) { //nolint:nonamedreturns // two results read better named
	fields = map[string]any{}
	for _, read := range facts.reads {
		if read.location(r.Method) != formLocation || !b.infersParameter(r, formLocation, read.name) {
			continue
		}
		if read.source == requestwatch.SourceFile {
			fields[read.name], upload = map[string]any{schemaKeyType: schemaTypeString, schemaKeyFormat: schemaFormatBinary}, true
		} else if _, known := fields[read.name]; !known {
			fields[read.name] = map[string]any{schemaKeyType: schemaTypeString}
		}
	}
	return fields, upload
}

// joinedForm describes a form that a handler binds into a struct and also reads single fields of. It only adds the
// fields that the struct does not have.
func (b *specBuilder) joinedForm(model any, fields map[string]any) RouteMediaType {
	bound := b.reg.boundFields(derefType(reflect.TypeOf(model)), tagForm)
	maps.DeleteFunc(fields, func(name string, _ any) bool {
		base, _, _ := strings.Cut(name, "[") // "price[min]" is a key of the object "price"
		_, whole := bound[name]
		_, key := bound[base]
		return whole || key
	})
	if len(fields) == 0 {
		return RouteMediaType{Schema: model}
	}
	var form RouteMediaType
	b.reg.withTag(tagForm, func() {
		form.Schema = AllOf(b.reg.resolveContent(model), map[string]any{schemaKeyType: schemaTypeObject, schemaKeyProperties: fields})
		form.Encoding = b.reg.formEncoding(model)
	})
	return form
}
