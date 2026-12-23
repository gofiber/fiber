package openapi

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/handlerinfo"
	"github.com/gofiber/utils/v2"
)

// maxLearnedReads is the number of names kept of what the handlers of a route read: one can take a name from the request.
const maxLearnedReads = 64

// formLocation is where Config.InferParameter is told that a field of a form is.
const formLocation ParamLocation = "form"

var stringReadType = reflect.TypeFor[string]()

// learnedRead is a value that a handler of a route reads from the request by its name.
type learnedRead struct {
	typ    reflect.Type // what it is parsed into, a string when it is taken as it is
	name   string
	source string // BindSourceURI, BindSourceQuery, BindSourceHeader, BindSourceCookie, ReadSourceForm or ReadSourceFile of fiber
}

// is reports whether two reads are of one value.
func (r *learnedRead) is(other *learnedRead) bool {
	if r.source != other.source {
		return false
	}
	if r.source == fiber.BindSourceHeader || r.source == fiber.BindSourceURI {
		return utils.EqualFold(r.name, other.name)
	}
	return r.name == other.name
}

// learnRead stores what a handler reads, the first time its route does. The route c.Route() names after c.Next() has
// returned, or for the app's error handler, is not that of the reader.
func (s *learnedStore) learnRead(c fiber.Ctx, data fiber.ReadData) {
	route := c.Route()
	if data.AfterNext || route == nil || len(route.Handlers) == 0 {
		return
	}
	entry := s.route(route)
	if entry.undocumented || (data.Handler < len(entry.settled) && entry.settled[data.Handler]) {
		return
	}
	read := learnedRead{typ: data.Type, name: data.Key, source: data.Source}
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
	s.mu.Lock()
	defer s.mu.Unlock()
	reads := loaded(&entry.reads) // a concurrent request may have read the same since
	at, changed := withRead(reads, &read)
	if !changed {
		return
	}
	next := slices.Clone(reads) // a document may be reading the current array
	if at >= 0 {
		next[at].typ = read.typ
	} else {
		read.name = strings.Clone(read.name) // it can point into the buffer of the request
		next = append(next, read)
	}
	entry.reads.Store(&next)
	s.changed(entry)
}

// withRead returns where the reads of a route have one, -1 for none, and whether it says anything new: a name that is
// not known, or the type of one that was only known as text.
func withRead(reads []learnedRead, read *learnedRead) (at int, changed bool) { //nolint:nonamedreturns // two results read better named
	at = slices.IndexFunc(reads, func(known learnedRead) bool { return known.is(read) })
	if at >= 0 {
		return at, reads[at].typ == stringReadType && read.typ != stringReadType
	}
	return at, len(reads) < maxLearnedReads && read.describes()
}

// describes reports whether a read says something of the API. A route's pattern names its path parameters, so only a
// type adds to one. A name that looks like data, as one taken from the request can be, is not published.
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

// namesNestedField reports whether the name of a query parameter or a form value looks like that of a field, as
// namesField does, also with keys in brackets, as in "filter[status]" and "ids[]".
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

// clientHeaders are the headers that browsers, HTTP libraries and proxies send on their own, whatever the API.
var clientHeaders = map[string]struct{}{
	"Accept": {}, "Authorization": {}, "Baggage": {}, "Cache-Control": {}, "Connection": {}, "Cookie": {}, "Date": {},
	"DNT": {}, "Early-Data": {}, "Expect": {}, "Forwarded": {}, "From": {}, "Host": {}, "Keep-Alive": {},
	"Last-Event-ID": {}, "Max-Forwards": {}, "Origin": {}, "Pragma": {}, "Priority": {}, "Range": {}, "Referer": {},
	"Save-Data": {}, "TE": {}, "Traceparent": {}, "Tracestate": {}, "Trailer": {}, "Transfer-Encoding": {},
	"True-Client-IP": {}, "Upgrade": {}, "Upgrade-Insecure-Requests": {}, "User-Agent": {}, "Via": {}, "X-Real-IP": {},
	"X-Request-ID": {}, "X-Requested-With": {},
}

// clientHeaderPrefixes are the beginnings of the names of others.
var clientHeaderPrefixes = [...]string{"Accept-", "Access-Control-", "CF-", "Content-", "If-", "Proxy-", "Sec-", "X-Amzn-", "X-B3-", "X-Forwarded-"}

// sentByClients reports whether a header is one that a client sends without being told to by the document. A handler
// asks for one on every request, nearly always in the spelling of the map.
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

// hostingDirs are the directories of Fiber's middleware that run a handler of the application within their own, so that
// what is read there is the application's.
var hostingDirs = [...]string{"adaptor", "openapi", "skip", "sse", "timeout"}

// settledHandlers tells which handlers of a route are recognized middleware, or another one of Fiber's. What those read
// is documented from their settings, or is nothing of the API, as with a logger.
func settledHandlers(route *fiber.Route) []bool {
	handlers := route.InnerHandlers()
	settled := make([]bool, len(handlers))
	for i, handler := range handlers {
		file := siteOf(handler).file
		if path, ok := strings.CutPrefix(file, fiberRoot()+"/middleware/"); ok {
			dir, _, _ := strings.Cut(path, "/")
			settled[i] = !slices.Contains(hostingDirs[:], dir) || path == "openapi/openapi.go" // where New makes its handler
			continue
		}
		_, settled[i] = middlewareInFile(file) // of gofiber/contrib
	}
	return settled
}

// coveringReads returns what the Use handlers in front of a route were seen to read, but for the values of a form: one
// that looks for a method override in every request does not give each route behind it a form. A path parameter is that
// of the route only when both patterns have it at the same place.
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
			case fiber.ReadSourceForm, fiber.ReadSourceFile:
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

// sameParam reports whether two patterns, that of a Use route and that of a route behind it, have a path parameter in
// the same segment. Behind a wildcard or an optional segment a parameter has no fixed place, so it is not the same.
func sameParam(prefix, path, name string) bool {
	at := paramSegment(prefix, name)
	return at >= 0 && at == paramSegment(path, name)
}

// paramSegment returns the index of the segment of a pattern that holds a path parameter, or -1.
func paramSegment(pattern, name string) int {
	at := 0
	for segment := range strings.SplitSeq(utils.Trim(pattern, '/'), "/") {
		kind, tokens := classifySegment(segment)
		for rest, found := tokens, true; found; {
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
		if kind == segmentGreedy || kind == segmentOptional {
			return -1
		}
		at++
	}
	return -1
}

// addedReads adds up what is read in front of a route and by its own handlers: each value once, with the type of the
// reader closest to the route that parses it.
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

// readSchema is the schema of a value that is parsed into t. Bytes are the text as it was sent.
func readSchema(t reflect.Type) any {
	if t.Kind() == reflect.Slice {
		return ""
	}
	return reflect.Zero(t).Interface()
}

// readParameters documents what the handlers of a route read from the query, the headers and the cookies, for the names
// nothing else documents: known has the parameters the route, the config and the middleware do.
func (b *specBuilder) readParameters(r *fiber.Route, facts *routeFacts, known []RouteParameter) []RouteParameter {
	var parameters []RouteParameter
	for _, read := range facts.reads {
		in := bindLocations[read.source]
		if read.source == fiber.ReadSourceForm && isBodylessMethod(r.Method) {
			in = ParamInQuery // where FormValue looks first
		}
		if in == "" || in == ParamInPath || (in == ParamInQuery && facts.doc.strictQuery) {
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

// documents reports whether one of parameters is the one of a location and name, or with object the one that a name with
// a key in brackets belongs to.
func documents(parameters []RouteParameter, in ParamLocation, name string, object bool) bool { //nolint:revive // flag-parameter: object is a property of the location
	identity := parameterIdentity(in, name)
	base, _, nested := strings.Cut(name, "[")
	return slices.ContainsFunc(parameters, func(p RouteParameter) bool {
		known := parameterIdentity(effectiveLocation(p.In), p.Name)
		return known == identity || (object && nested && known == parameterIdentity(in, base))
	})
}

// requirementsOf returns the security requirements of a route, those of the document when it has none of its own.
func (b *specBuilder) requirementsOf(facts *routeFacts) []map[string][]string {
	if facts.security != nil {
		return *facts.security
	}
	return b.cfg.Security
}

func (b *specBuilder) infersParameter(r *fiber.Route, in ParamLocation, name string) bool {
	return b.cfg.InferParameter == nil || b.cfg.InferParameter(r, in, name)
}

// readPathSchema returns the schema of a path parameter that a handler parses, or nil. raw is its name in the pattern.
func (b *specBuilder) readPathSchema(facts *routeFacts, name, raw string) map[string]any {
	for _, read := range facts.reads {
		if read.source == fiber.BindSourceURI && (utils.EqualFold(read.name, name) || utils.EqualFold(read.name, raw)) {
			return b.reg.resolve(readSchema(read.typ))
		}
	}
	return nil
}

// readBody joins what the handlers of a route read from a form to the body their binds document, a struct, if there is
// one. A media type of that body that is no form stays beside the form. A body that the route declares, or that has no
// form, is left as it is.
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

// formFields are the fields that the handlers of a route read from a form, by name, with their schemas, and whether one
// is a file. A name that is read both ways is a file.
func (b *specBuilder) formFields(r *fiber.Route, facts *routeFacts) (fields map[string]any, upload bool) { //nolint:nonamedreturns // two results read better named
	fields = map[string]any{}
	for _, read := range facts.reads {
		if read.source != fiber.ReadSourceForm && read.source != fiber.ReadSourceFile {
			continue
		}
		if !b.infersParameter(r, formLocation, read.name) {
			continue
		}
		if read.source == fiber.ReadSourceFile {
			fields[read.name], upload = map[string]any{schemaKeyType: schemaTypeString, schemaKeyFormat: schemaFormatBinary}, true
		} else if _, known := fields[read.name]; !known {
			fields[read.name] = map[string]any{schemaKeyType: schemaTypeString}
		}
	}
	return fields, upload
}

// joinedForm describes a form that a handler binds into a struct and reads fields of besides: those the struct has not.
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
