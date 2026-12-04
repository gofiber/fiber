// Package requestlife defines an Analyzer that reports Fiber request data that outlives the handler which
// read it.
//
// # Analyzer requestlife
//
// requestlife: report Fiber request data that escapes its handler
//
// Fiber pools its contexts: once a handler returns, the next request on the connection reuses the context and
// overwrites the buffers that the strings and byte slices of c.Get, c.Params, c.Query, c.Body and their kin
// view. A value kept past the handler silently becomes another request's. The analyzer follows those values,
// and the request context itself, through a handler and its closures, and reports where one provably escapes:
//
//   - a goroutine that captures it or receives it as an argument;
//   - a package-level variable, or a field, element or map entry reachable from one;
//   - a variable a handler shares across requests, such as a map its middleware constructor created;
//   - a send on a channel the handler did not create;
//   - a closure passed to time.AfterFunc;
//   - a call to a function that does one of these with its parameter, in this package or another.
//
// The diagnostic sits where the value escapes, and its related information points at the call that read it.
//
// The analyzer reports only what it proves: a call it knows nothing about stops the trail, and it does not
// follow values returned by such calls, through interface methods, or through memory reached from a
// parameter. It cannot see Config.Immutable, which makes every value safe to keep. A goroutine that the
// handler joins before it returns is still reported; a handler that hands its context to Abandon or
// ScheduleReclaim, as the timeout middleware does, may start goroutines with it.
//
// An intentional escape is silenced by a comment on the line of the diagnostic or the line above it, which
// must give the reason:
//
//	//fiberlint:ignore requestlife: the goroutine is joined before the handler returns
package requestlife

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"
)

// name is the Analyzer's name, which the suppression comment repeats.
const name = "requestlife"

// Analyzer reports Fiber request data that escapes the handler which read it.
var Analyzer = &analysis.Analyzer{
	Name:      name,
	Doc:       "report Fiber request data that escapes its handler\n\nSee the package documentation for details.",
	URL:       "https://pkg.go.dev/github.com/gofiber/fiber/v3/analyzer/requestlife",
	Requires:  []*analysis.Analyzer{buildssa.Analyzer},
	FactTypes: []analysis.Fact{(*leakFact)(nil)},
	Run:       run,
}

var errNoSSA = errors.New("requestlife: the buildssa result is missing")

func run(pass *analysis.Pass) (any, error) {
	built, ok := pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA)
	if !ok {
		return nil, errNoSSA
	}
	c := newChecker(pass, built.SrcFuncs)
	c.exportLeakFacts()
	// Fiber and fasthttp own the lifecycle of the request: their own code is what pools and reuses it.
	if path := pass.Pkg.Path(); path != fiberPath && path != fasthttpPath {
		c.findAbandons()
		c.checkHandlers()
	}
	return nil, nil //nolint:nilnil // the Analyzer has no ResultType: it reports diagnostics and exports facts
}

// checker holds what the analysis of one package needs across its functions.
type checker struct {
	pass             *analysis.Pass
	ctxIface         *types.Interface
	calls            map[token.Pos]*ast.CallExpr
	leaks            map[*types.Func]*leakFact
	abandoned        map[*ssa.Function]map[int]bool
	requestTypeCache map[types.Type]bool
	ignored          map[string]map[int]bool
	funcs            []*ssa.Function
}

func newChecker(pass *analysis.Pass, funcs []*ssa.Function) *checker {
	c := &checker{
		pass:             pass,
		ctxIface:         fiberCtx(pass.Pkg),
		calls:            make(map[token.Pos]*ast.CallExpr),
		leaks:            make(map[*types.Func]*leakFact),
		abandoned:        make(map[*ssa.Function]map[int]bool),
		requestTypeCache: make(map[types.Type]bool),
		funcs:            funcs,
	}
	for _, file := range pass.Files {
		ast.Inspect(file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				c.calls[call.Lparen] = call
			}
			return true
		})
	}
	c.ignored = collectIgnores(pass)
	return c
}

// fiberCtx returns the fiber.Ctx interface when pkg depends on Fiber, or nil.
func fiberCtx(pkg *types.Package) *types.Interface {
	seen := make(map[*types.Package]bool)
	var find func(*types.Package) *types.Package
	find = func(p *types.Package) *types.Package {
		if p.Path() == fiberPath {
			return p
		}
		if seen[p] {
			return nil
		}
		seen[p] = true
		for _, imported := range p.Imports() {
			if found := find(imported); found != nil {
				return found
			}
		}
		return nil
	}
	fiber := find(pkg)
	if fiber == nil {
		return nil
	}
	obj := fiber.Scope().Lookup("Ctx")
	if obj == nil {
		return nil
	}
	iface, ok := obj.Type().Underlying().(*types.Interface)
	if !ok {
		return nil
	}
	return iface
}

// checkHandlers reports the escapes of every function that receives a request, with its closures.
func (c *checker) checkHandlers() {
	for _, fn := range c.funcs {
		if fn.Parent() != nil {
			continue // a closure is analyzed with the function that declares it
		}
		f := newHandlerFlow(c, fn)
		if !f.seedHandlers() {
			continue
		}
		f.solve()
		for _, e := range f.escapes() {
			c.report(e)
		}
	}
}

func (c *checker) report(e escape) {
	pos := c.pass.Fset.Position(e.pos)
	if c.ignored[pos.Filename][pos.Line] || c.ignored[pos.Filename][pos.Line-1] {
		return
	}
	first := e.from[0]
	consequence := "Fiber reuses it after the handler returns"
	if !first.context {
		consequence += " unless Config.Immutable is set, so copy it first (utils.CopyString, bytes.Clone)"
	}
	related := make([]analysis.RelatedInformation, 0, len(e.from))
	for _, o := range e.from {
		msg := "request data obtained here"
		if o.context {
			msg = "the request context enters the handler here"
		}
		related = append(related, analysis.RelatedInformation{Pos: o.pos, End: o.end, Message: msg})
	}
	c.pass.Report(analysis.Diagnostic{
		Pos:     e.pos,
		Message: fmt.Sprintf("%s escapes the handler through %s; %s", first.what, e.via, consequence),
		Related: related,
	})
}

// calledFunc returns the function or method a call names, the generic one for an instantiation, or nil for a
// call of a function value.
func calledFunc(common *ssa.CallCommon) *types.Func {
	if common.IsInvoke() {
		return common.Method
	}
	fn := common.StaticCallee()
	if fn == nil {
		return nil
	}
	if origin := fn.Origin(); origin != nil {
		fn = origin
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok {
		return nil
	}
	return obj
}

// receiver returns the receiver of a method call, or nil for a call of a function.
func receiver(common *ssa.CallCommon) ssa.Value {
	if common.IsInvoke() {
		return common.Value
	}
	if fn := common.StaticCallee(); fn != nil && fn.Signature.Recv() != nil && len(common.Args) > 0 {
		return common.Args[0]
	}
	return nil
}

// displayName names obj as the code calling it from pkg would: save, store.Keep, Keeper.Keep.
func displayName(pkg *types.Package, obj *types.Func) string {
	text := obj.Name()
	if recv := obj.Signature().Recv(); recv != nil {
		if named := namedOf(recv.Type()); named != nil {
			text = named.Obj().Name() + "." + text
		}
	}
	if obj.Pkg() != nil && obj.Pkg() != pkg {
		text = obj.Pkg().Name() + "." + text
	}
	return text
}

// fullName returns the package path qualified name of a function, the key of the aliasing table, or "" for a
// method.
func fullName(obj *types.Func) string {
	if obj == nil || obj.Pkg() == nil || obj.Signature().Recv() != nil {
		return ""
	}
	return obj.Pkg().Path() + "." + obj.Name()
}
