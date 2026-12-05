package requestlife

import (
	"go/types"
	"iter"
	"strings"

	"golang.org/x/tools/go/ssa"
)

const (
	fiberPath    = "github.com/gofiber/fiber/v3"
	fasthttpPath = "github.com/valyala/fasthttp"
)

// effect says what a modeled call does with request memory.
type effect uint8

const (
	data    effect = iota + 1 // the result points into the request buffers
	object                    // the result is an object that the request owns
	fills                     // the arguments receive values that point into the request buffers
	later                     // the arguments are callbacks that run after the handler has returned
	timer                     // the arguments are callbacks that run later, unless the caller stops the timer that the call returns
	alias                     // the result shares memory with the arguments
	stores                    // the receiver keeps the arguments
	abandon                   // the context stays valid after the handler has returned
)

// The parameters that an effect applies to. The receiver is not one of them.
const (
	arg0 uint8 = 1 << iota
	arg1
	arg2
)

// entry is the model of one function or method.
type entry struct {
	effect    effect
	args      uint8 // the parameters that the effect applies to
	immutable bool  // fiber.Config.Immutable turns the result into a copy
}

// The names that the model uses for the methods of the context types.
const (
	ctxAPI  = "Ctx" // the context and its request half
	resAPI  = "Res"
	bindAPI = "Bind"
)

// of yields the arguments that the effect applies to.
func (e entry) of(args []ssa.Value) iter.Seq[ssa.Value] {
	return func(yield func(ssa.Value) bool) {
		for i, arg := range args {
			if e.args&(1<<i) != 0 && !yield(arg) {
				return
			}
		}
	}
}

// getter is a context method that returns a view of the request buffers.
var getter = entry{effect: data, immutable: true}

// fiberTypes holds the types that a request owns, with the name the model uses
// for their methods. The interfaces and their default implementations share one.
var fiberTypes = map[string]string{
	"Ctx": ctxAPI, "CustomCtx": ctxAPI, "DefaultCtx": ctxAPI, "Req": ctxAPI, "DefaultReq": ctxAPI,
	"Res": resAPI, "DefaultRes": resAPI,
	"Bind":     bindAPI,
	"Redirect": "Redirect",
}

// fiberAPI models package fiber. Methods of the context that are not listed
// return copies, constants or values that live as long as the application.
var fiberAPI = map[string]entry{
	"Ctx.AcceptEncoding": getter,
	"Ctx.AcceptLanguage": getter,
	"Ctx.Authorization":  getter,
	"Ctx.Bearer":         getter,
	"Ctx.Body":           getter,
	"Ctx.BodyRaw":        getter,
	"Ctx.Charset":        getter,
	"Ctx.ContentType":    getter,
	"Ctx.Cookies":        getter,
	"Ctx.FormValue":      getter,
	"Ctx.Get":            getter,
	"Ctx.GetAll":         getter,
	"Ctx.GetHeaders":     getter,
	"Ctx.GetReqHeaders":  getter,
	"Ctx.GetRespHeader":  getter,
	"Ctx.GetRespHeaders": getter,
	"Ctx.Host":           getter,
	"Ctx.Hostname":       getter,
	"Ctx.IfNoneMatch":    getter,
	"Ctx.IP":             getter,
	"Ctx.IPs":            getter,
	"Ctx.MediaType":      getter,
	"Ctx.Origin":         getter,
	"Ctx.OriginalURL":    getter,
	"Ctx.Params":         getter,
	"Ctx.Path":           getter,
	"Ctx.Protocol":       getter,
	"Ctx.Queries":        getter,
	"Ctx.Query":          getter,
	"Ctx.Referer":        getter,
	"Ctx.RequestID":      getter,
	"Ctx.Subdomains":     getter,
	"Ctx.UserAgent":      getter,
	"Res.ContentType":    getter,
	"Res.Get":            getter,
	"Res.GetHeaders":     getter,
	"Res.OriginalURL":    getter,
	"GetReqHeader":       getter,
	"Params":             getter,
	"Query":              getter,

	// The response buffer is live, with or without Immutable.
	"Res.Body": {effect: data},

	"Ctx.BodyStream":    {effect: object},
	"Ctx.FormFile":      {effect: object},
	"Ctx.MultipartForm": {effect: object},
	"Ctx.Request":       {effect: object},
	"Ctx.RequestCtx":    {effect: object},
	"Ctx.Response":      {effect: object},
	"Ctx.URI":           {effect: object},
	"Res.RequestCtx":    {effect: object},
	"Res.Response":      {effect: object},

	// These binders decode strings without a copy. The others parse the body
	// into new memory, which Form does as well when the body is multipart.
	"Bind.All":        {effect: fills, args: arg0},
	"Bind.Cookie":     {effect: fills, args: arg0},
	"Bind.Header":     {effect: fills, args: arg0},
	"Bind.Query":      {effect: fills, args: arg0},
	"Bind.RespHeader": {effect: fills, args: arg0},
	"Bind.URI":        {effect: fills, args: arg0},

	"Ctx.Hijack":           {effect: later, args: arg0},
	"Ctx.SendStreamWriter": {effect: later, args: arg0},
	"Res.SendStreamWriter": {effect: later, args: arg0},

	"Ctx.Abandon":         {effect: abandon},
	"Ctx.ScheduleReclaim": {effect: abandon},

	"App.GetBytes":  {effect: alias, args: arg0, immutable: true},
	"App.GetString": {effect: alias, args: arg0, immutable: true},
	"NewError":      {effect: alias, args: arg1},
}

// stdAPI models the standard library, which the analyzer does not read.
// A function that is not listed ends the trail of a value.
var stdAPI = func() map[string]entry {
	api := map[string]entry{
		"bytes.NewBuffer":   {effect: alias, args: arg0},
		"context.WithValue": {effect: alias, args: arg0 | arg1 | arg2},
		"errors.New":        {effect: alias, args: arg0},
		// These return their input when they have nothing to change.
		"strings.Replace":    {effect: alias, args: arg0},
		"strings.ReplaceAll": {effect: alias, args: arg0},
		"strings.ToLower":    {effect: alias, args: arg0},
		"strings.ToUpper":    {effect: alias, args: arg0},

		"time.AfterFunc": {effect: timer, args: arg1},

		"sync.Map.LoadOrStore":      {effect: stores, args: arg0 | arg1},
		"sync.Map.Store":            {effect: stores, args: arg0 | arg1},
		"sync.Map.Swap":             {effect: stores, args: arg0 | arg1},
		"sync/atomic.Pointer.Store": {effect: stores, args: arg0},
		"sync/atomic.Pointer.Swap":  {effect: stores, args: arg0},
		"sync/atomic.Value.Store":   {effect: stores, args: arg0},
		"sync/atomic.Value.Swap":    {effect: stores, args: arg0},
	}
	// These return a part of their input in both packages.
	for name := range strings.FieldsSeq(`Cut CutPrefix CutSuffix Fields FieldsFunc NewReader Split SplitAfter SplitAfterN SplitN
		Trim TrimFunc TrimLeft TrimLeftFunc TrimPrefix TrimRight TrimRightFunc TrimSpace TrimSuffix`) {
		api["bytes."+name] = entry{effect: alias, args: arg0}
		api["strings."+name] = entry{effect: alias, args: arg0}
	}
	return api
}()

// modelOf returns the model of fn.
func modelOf(fn *types.Func) (entry, bool) {
	name := qualifiedName(fn)
	if fn.Pkg().Path() == fiberPath {
		e, ok := fiberAPI[name]
		return e, ok
	}
	e, ok := stdAPI[fn.Pkg().Path()+"."+name]
	return e, ok
}

// qualifiedName returns "Type.Method" for a method and the plain name for a function.
func qualifiedName(fn *types.Func) string {
	recv := fn.Signature().Recv()
	if recv == nil {
		return fn.Name()
	}
	named := namedType(recv.Type())
	if named == nil {
		return fn.Name()
	}
	name := named.Obj().Name()
	if fn.Pkg().Path() == fiberPath {
		if modelName, ok := fiberTypes[name]; ok {
			name = modelName
		}
	}
	return name + "." + fn.Name()
}

// displayName returns the name that a diagnostic uses for fn.
func displayName(fn *types.Func) string {
	if fn.Signature().Recv() == nil {
		return fn.Pkg().Name() + "." + fn.Name()
	}
	return qualifiedName(fn)
}

// fasthttpResult says how the result of a fasthttp method relates to a receiver
// that the request owns. A lone []byte is a view of the request buffers, and a
// pointer to another fasthttp type is a part of the receiver. The Append
// methods and SwapBody return their argument instead.
func fasthttpResult(fn *types.Func) effect {
	sig := fn.Signature()
	if fn.Pkg().Path() != fasthttpPath || sig.Recv() == nil || sig.Results().Len() != 1 ||
		strings.HasPrefix(fn.Name(), "Append") || fn.Name() == "SwapBody" {
		return 0
	}
	switch result := sig.Results().At(0).Type().(type) {
	case *types.Slice:
		if types.Identical(result.Elem(), types.Typ[types.Byte]) {
			return data
		}
	case *types.Pointer:
		if named := namedType(result); named != nil && named.Obj().Pkg() == fn.Pkg() {
			return object
		}
	}
	return 0
}

// isFasthttp reports whether a value of type t can be a fasthttp object, or a
// pointer to one. A tuple can when one of its values can.
func isFasthttp(t types.Type) bool {
	if tuple, ok := t.(*types.Tuple); ok {
		for v := range tuple.Variables() {
			if isFasthttp(v.Type()) {
				return true
			}
		}
		return false
	}
	for {
		ptr, ok := types.Unalias(t).(*types.Pointer)
		if !ok {
			break
		}
		t = ptr.Elem()
	}
	named := namedType(t)
	return named != nil && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == fasthttpPath
}

// namedType returns the named type behind t or behind the pointer t, or nil.
func namedType(t types.Type) *types.Named {
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		t = ptr.Elem()
	}
	if named, ok := types.Unalias(t).(*types.Named); ok {
		return named
	}
	return nil
}

// mayAlias reports whether a value of type t can hold a reference to memory.
// A number or a bool cannot. A type parameter can when every type that it
// stands for can.
func mayAlias(t types.Type) bool {
	if param, ok := types.Unalias(t).(*types.TypeParam); ok {
		return everyTermAliases(param.Constraint())
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Info()&types.IsString != 0 || u.Kind() == types.UnsafePointer
	case *types.Array:
		return mayAlias(u.Elem())
	case *types.Struct:
		for field := range u.Fields() {
			if mayAlias(field.Type()) {
				return true
			}
		}
		return false
	case *types.Tuple:
		for v := range u.Variables() {
			if mayAlias(v.Type()) {
				return true
			}
		}
		return false
	}
	return true
}

// everyTermAliases reports whether the constraint lists types, and all of them may alias.
func everyTermAliases(constraint types.Type) bool {
	iface, ok := constraint.Underlying().(*types.Interface)
	if !ok || iface.NumEmbeddeds() == 0 {
		return false
	}
	for embedded := range iface.EmbeddedTypes() {
		union, ok := types.Unalias(embedded).(*types.Union)
		switch {
		case ok:
			for term := range union.Terms() {
				if !mayAlias(term.Type()) {
					return false
				}
			}
		case types.IsInterface(embedded):
			if !everyTermAliases(embedded) {
				return false
			}
		case !mayAlias(embedded):
			return false
		}
	}
	return true
}
