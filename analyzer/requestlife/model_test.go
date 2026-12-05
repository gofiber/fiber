package requestlife

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
)

// The reasons why a handler may keep the result of a context method.
const (
	ownedByApp    = "the value belongs to the application"
	ownedByConn   = "the value belongs to the connection, not to the request buffers"
	newMemory     = "the result is built in new memory"
	callerOffer   = "the result is one of the offers of the caller"
	constant      = "the result is a constant"
	decodedCopy   = "the decoder writes into new memory"
	unknownBinder = "the binder of the application decides, and the analyzer does not guess"
)

// keepable lists the methods of the context API that return or fill a
// reference which a handler may keep, with the reason. Test_Model_ContextAPI
// makes sure that every other such method is in the model, so a new getter
// cannot be forgotten.
var keepable = map[string]string{
	"Ctx.Accepts":                  callerOffer,
	"Ctx.AcceptsCharsets":          callerOffer,
	"Ctx.AcceptsEncodings":         callerOffer,
	"Ctx.AcceptsLanguages":         callerOffer,
	"Ctx.AcceptsLanguagesExtended": callerOffer,
	"Ctx.AllCookies":               newMemory,
	"Ctx.App":                      ownedByApp,
	"Ctx.BaseURL":                  newMemory,
	"Ctx.ClientHelloInfo":          ownedByConn,
	"Ctx.Context":                  ownedByApp,
	"Ctx.CookieNames":              newMemory,
	"Ctx.Done":                     ownedByConn,
	"Ctx.FullURL":                  newMemory,
	"Ctx.GetCookie":                newMemory,
	"Ctx.GetCookies":               newMemory,
	"Ctx.GetRouteURL":              newMemory,
	"Ctx.LocalAddr":                ownedByConn,
	"Ctx.Locals":                   ownedByApp,
	"Ctx.Method":                   ownedByApp,
	"Ctx.MountPath":                ownedByApp,
	"Ctx.Port":                     newMemory,
	"Ctx.Range":                    newMemory,
	"Ctx.RemoteAddr":               ownedByConn,
	"Ctx.RouteName":                ownedByApp,
	"Ctx.Scheme":                   constant,
	"Ctx.String":                   newMemory,
	"Ctx.Value":                    ownedByApp,
	"Res.App":                      ownedByApp,
	"Res.GetCookie":                newMemory,
	"Res.GetCookies":               newMemory,
	"Res.GetRouteURL":              newMemory,

	// Only a request that matched no route gets a Route whose path points into the request.
	"Ctx.Endpoint": ownedByApp,
	"Ctx.FullPath": ownedByApp,
	"Ctx.Route":    ownedByApp,

	"Bind.CBOR":    decodedCopy,
	"Bind.JSON":    decodedCopy,
	"Bind.MsgPack": decodedCopy,
	"Bind.XML":     decodedCopy,
	"Bind.Custom":  unknownBinder,
	// Only a form body that is not multipart is bound without a copy, and the
	// content type is not known.
	"Bind.Body": decodedCopy,
	"Bind.Form": decodedCopy,
}

// contextAPI maps the types of the context API to the name the model uses for their methods.
var contextAPI = map[reflect.Type]string{
	reflect.TypeFor[fiber.Ctx]():   ctxAPI,
	reflect.TypeFor[fiber.Req]():   ctxAPI,
	reflect.TypeFor[fiber.Res]():   resAPI,
	reflect.TypeFor[*fiber.Bind](): bindAPI,
}

// functions holds the package-level functions that the model names.
var functions = map[string]any{
	"GetReqHeader": fiber.GetReqHeader[string],
	"NewError":     fiber.NewError,
	"Params":       fiber.Params[string],
	"Query":        fiber.Query[string],
}

func Test_Model_ContextAPI(t *testing.T) {
	t.Parallel()
	var unknown []string
	for typ, name := range contextAPI {
		needsModel := returnsReference
		if name == bindAPI {
			needsModel = fillsArgument
		}
		for method := range typ.Methods() {
			key := name + "." + method.Name
			_, modeled := fiberAPI[key]
			if method.IsExported() && !modeled && keepable[key] == "" && needsModel(method.Type) {
				unknown = append(unknown, key)
			}
		}
	}
	slices.Sort(unknown)
	require.Empty(t, slices.Compact(unknown), "add each method to fiberAPI when its result points into the request, or to keepable with the reason why it does not")
}

func Test_Model_NamesExist(t *testing.T) {
	t.Parallel()
	exists := func(key string) bool {
		recv, method, isMethod := strings.Cut(key, ".")
		if !isMethod {
			return functions[key] != nil
		}
		if recv == "App" {
			_, ok := reflect.TypeFor[*fiber.App]().MethodByName(method)
			return ok
		}
		for typ, name := range contextAPI {
			if _, ok := typ.MethodByName(method); ok && name == recv {
				return true
			}
		}
		return false
	}
	for key := range fiberAPI {
		require.True(t, exists(key), "fiberAPI names %s, which Fiber does not have", key)
	}
	for key := range keepable {
		require.True(t, exists(key), "keepable names %s, which Fiber does not have", key)
	}
}

// returnsReference reports whether a method with the signature sig returns a
// value that can point into the request.
func returnsReference(sig reflect.Type) bool {
	for result := range sig.Outs() {
		if isReference(result) {
			return true
		}
	}
	return false
}

// fillsArgument reports whether a method with the signature sig is a binder,
// which writes into the value behind its last argument.
func fillsArgument(sig reflect.Type) bool {
	return sig.NumIn() > 0 && sig.In(sig.NumIn()-1).Kind() == reflect.Interface
}

// isReference reports whether a value of type t can point into the request.
// A context type cannot be forgotten: the analyzer knows it by its type.
func isReference(t reflect.Type) bool {
	elem := t
	if t.Kind() == reflect.Pointer {
		elem = t.Elem()
	}
	if _, ok := fiberTypes[elem.Name()]; ok && elem.PkgPath() == fiberPath || t == reflect.TypeFor[time.Time]() {
		return false
	}
	switch t.Kind() {
	case reflect.String, reflect.Slice, reflect.Map, reflect.Pointer, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return true
	case reflect.Interface:
		return t != reflect.TypeFor[error]()
	case reflect.Array:
		return isReference(t.Elem())
	case reflect.Struct:
		for field := range t.Fields() {
			if isReference(field.Type) {
				return true
			}
		}
		return false
	default:
		return false
	}
}
