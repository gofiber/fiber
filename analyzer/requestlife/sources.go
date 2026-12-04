package requestlife

import (
	"go/types"
)

const (
	fiberPath    = "github.com/gofiber/fiber/v3"
	fasthttpPath = "github.com/valyala/fasthttp"
	utilsPath    = "github.com/gofiber/utils/v2"
)

// sourceMethods are the methods of the request context whose results view memory Fiber reuses for the next
// request: they return through app.toString or app.GetString, or hand out the request body. Methods that copy,
// such as Method, Scheme, BaseURL, FullURL, CookieNames and AllCookies, are not listed; neither are IP and IPs,
// which view a header only when Config.ProxyHeader names one. Test_SourceMethods keeps the list in step with
// req.go and ctx.go.
var sourceMethods = map[string]bool{
	"AcceptEncoding": true,
	"AcceptLanguage": true,
	"Authorization":  true,
	"Bearer":         true,
	"Body":           true,
	"BodyRaw":        true,
	"Charset":        true,
	"ContentType":    true,
	"Cookies":        true,
	"FormValue":      true,
	"Get":            true,
	"GetAll":         true,
	"GetHeaders":     true,
	"GetReqHeaders":  true,
	"Host":           true,
	"Hostname":       true,
	"IfNoneMatch":    true,
	"MediaType":      true,
	"Origin":         true,
	"OriginalURL":    true,
	"Params":         true,
	"Path":           true,
	"Protocol":       true,
	"Queries":        true,
	"Query":          true,
	"Referer":        true,
	"RequestID":      true,
	"UserAgent":      true,
}

// sourceReceivers are the fiber types whose methods in sourceMethods read the request. Res is not one of
// them: its Get reads the response.
var sourceReceivers = map[string]bool{
	"Ctx":        true,
	"CustomCtx":  true,
	"DefaultCtx": true,
	"DefaultReq": true,
	"Req":        true,
}

// genericSources are the generic fiber functions that return request data when instantiated with string or
// []byte; with any other type they parse it into a fresh value.
var genericSources = map[string]bool{
	"GetReqHeader": true,
	"Params":       true,
	"Query":        true,
}

// requestTypes are the types that are themselves request state: a value of one of them is reused with the
// request, whatever is read from it. A type that implements fiber.Ctx, such as a context made for
// NewWithCustomCtx, is one as well.
var requestTypes = map[string]map[string]bool{
	fiberPath: {
		"Ctx": true, "CustomCtx": true, "DefaultCtx": true, "DefaultReq": true, "DefaultRes": true, "Req": true,
		"Res": true,
	},
	fasthttpPath: {
		"Args": true, "Request": true, "RequestCtx": true, "RequestHeader": true, "Response": true,
		"ResponseHeader": true, "URI": true,
	},
}

// aliasing are the functions whose result views their first argument instead of copying it, so request data
// stays request data through them. Any other call stops the taint: the analyzer reports what it can prove.
var aliasing = map[string]bool{
	"bytes.Cut":                 true,
	"bytes.CutPrefix":           true,
	"bytes.CutSuffix":           true,
	"bytes.Fields":              true,
	"bytes.FieldsFunc":          true,
	"bytes.Split":               true,
	"bytes.SplitAfter":          true,
	"bytes.SplitAfterN":         true,
	"bytes.SplitN":              true,
	"bytes.Trim":                true,
	"bytes.TrimFunc":            true,
	"bytes.TrimLeft":            true,
	"bytes.TrimLeftFunc":        true,
	"bytes.TrimPrefix":          true,
	"bytes.TrimRight":           true,
	"bytes.TrimRightFunc":       true,
	"bytes.TrimSpace":           true,
	"bytes.TrimSuffix":          true,
	"strings.Cut":               true,
	"strings.CutPrefix":         true,
	"strings.CutSuffix":         true,
	"strings.Fields":            true,
	"strings.FieldsFunc":        true,
	"strings.Split":             true,
	"strings.SplitAfter":        true,
	"strings.SplitAfterN":       true,
	"strings.SplitN":            true,
	"strings.Trim":              true,
	"strings.TrimFunc":          true,
	"strings.TrimLeft":          true,
	"strings.TrimLeftFunc":      true,
	"strings.TrimPrefix":        true,
	"strings.TrimRight":         true,
	"strings.TrimRightFunc":     true,
	"strings.TrimSpace":         true,
	"strings.TrimSuffix":        true,
	utilsPath + ".Trim":         true,
	utilsPath + ".TrimLeft":     true,
	utilsPath + ".TrimRight":    true,
	utilsPath + ".TrimSpace":    true,
	utilsPath + ".UnsafeBytes":  true,
	utilsPath + ".UnsafeString": true,
}

// isRequestType reports whether t is request state: one of requestTypes, a pointer to one, or a type that
// implements fiber.Ctx.
func (c *checker) isRequestType(t types.Type) bool {
	if known, ok := c.requestTypeCache[t]; ok {
		return known
	}
	is := namedIn(t, requestTypes) || (c.ctxIface != nil && implementsCtx(t, c.ctxIface))
	c.requestTypeCache[t] = is
	return is
}

func implementsCtx(t types.Type, ctx *types.Interface) bool {
	if _, isIface := t.Underlying().(*types.Interface); isIface {
		return types.Implements(t, ctx)
	}
	// A struct embedding *fiber.DefaultCtx implements fiber.Ctx through its pointer.
	return types.Implements(t, ctx) || types.Implements(types.NewPointer(t), ctx)
}

// namedIn reports whether t, or the type t points to, is named and listed in names under its package path.
func namedIn(t types.Type, names map[string]map[string]bool) bool {
	named := namedOf(t)
	return named != nil && named.Obj().Pkg() != nil && names[named.Obj().Pkg().Path()][named.Obj().Name()]
}

// namedOf returns the named type t is or points to, or nil.
func namedOf(t types.Type) *types.Named {
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	named, ok := t.(*types.Named)
	if !ok {
		return nil
	}
	return named
}

// carries reports whether a value of type t can hold a reference to request memory. Numbers and booleans
// cannot, so taint never sticks to len(s) or to the ok of a lookup. An unsafe.Pointer can, and it is also
// the type the SSA form gives the iterator of a range loop.
func carries(t types.Type) bool {
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Info()&types.IsString != 0 || u.Kind() == types.UnsafePointer
	case *types.Tuple:
		for v := range u.Variables() {
			if carries(v.Type()) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

// isText reports whether t is a string or a byte slice, the results of a generic source that view the request.
func isText(t types.Type) bool {
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Info()&types.IsString != 0
	case *types.Slice:
		elem, ok := u.Elem().Underlying().(*types.Basic)
		return ok && elem.Kind() == types.Byte
	default:
		return false
	}
}

// copies reports whether a conversion from one type to the other allocates: string([]byte), []byte(string)
// and []rune(string) do, a conversion between two string types does not.
func copies(from, to types.Type) bool {
	_, fromSlice := from.Underlying().(*types.Slice)
	_, toSlice := to.Underlying().(*types.Slice)
	return fromSlice != toSlice
}
