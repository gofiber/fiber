// Package requestlife defines an Analyzer that reports Fiber request data
// that is still reachable after the handler has returned.
//
// Fiber reuses the context and the request buffers for the next request as
// soon as a handler returns. The strings and byte slices that the context
// hands out point into those buffers, so a value that is kept changes under
// its holder. The analyzer reports a value that provably reaches one of these
// places without a copy:
//
//   - a package-level variable (category "global")
//   - a variable declared outside the handler, or the receiver of a method
//     value that is passed to Fiber as a handler (category "captured")
//   - a goroutine that the handler does not wait for (category "goroutine")
//   - a callback that runs after the handler, or a timer that nothing can
//     stop (category "deferred")
//   - a function that does one of the above with its argument (category "retained")
//
// The analyzer follows marks through the SSA form of each function. A value
// has one mark. A local variable has one for each write, so a read finds only
// the writes that can reach it, and a copy that replaces request data ends
// the trail. What a function does with its arguments goes into a summary,
// which other packages import as a fact. Calls into Fiber, fasthttp and the
// standard library are not followed: the model in model.go describes them.
//
// A call that the analyzer does not know ends the trail, so it never guesses
// what unknown code does: a call of a function value or of an interface
// method, and any function of the standard library that the model does not
// name. The elements of a slice, an array or a map share one mark.
//
// The -immutable flag describes an application that sets
// fiber.Config.Immutable. A report is silenced by a comment at the end of its
// line, or on the line above its statement:
//
//	//fiberlint:ignore requestlife: the worker is joined in Shutdown
package requestlife

import (
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"
)

const doc = `report Fiber request data that escapes its handler

Fiber reuses the context and the request buffers when a handler returns.
The analyzer reports request strings, byte slices and context objects that
provably reach a package-level variable, state declared outside the handler,
a goroutine that is not waited for, or a callback that runs after the handler.`

// Analyzer reports Fiber request data that is still reachable after the handler has returned.
var Analyzer = newAnalyzer()

func newAnalyzer() *analysis.Analyzer {
	a := &analysis.Analyzer{
		Name:      "requestlife",
		Doc:       doc,
		URL:       "https://docs.gofiber.io/guide/fiberlint",
		Requires:  []*analysis.Analyzer{buildssa.Analyzer},
		FactTypes: []analysis.Fact{new(summary)},
	}
	immutable := a.Flags.Bool("immutable", false, "assume fiber.Config.Immutable is set, so the context getters return copies")
	a.Run = func(pass *analysis.Pass) (any, error) {
		if standardLibrary(pass) {
			return nil, nil //nolint:nilnil // the analyzer has no result
		}
		built := pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA) //nolint:forcetypeassert,errcheck // buildssa returns nothing else
		c := newChecker(pass, *immutable)
		c.check(sourceFunctions(built))
		c.exportSummaries()
		c.reportIgnores()
		c.flush()
		return nil, nil //nolint:nilnil // the analyzer has no result
	}
	return a
}

// standardLibrary reports whether the package is one that the model describes
// and the analyzer does not read. Such a package has no module. A driver that
// knows no modules gives none for any package, so the path decides as well:
// only the standard library has no dot in its first element.
func standardLibrary(pass *analysis.Pass) bool {
	first, _, _ := strings.Cut(pass.Pkg.Path(), "/")
	return (pass.Module == nil || pass.Module.Path == "") && !strings.Contains(first, ".")
}

// sourceFunctions returns the functions of the package that have a body in its
// source. buildssa leaves out the function literals of package-level variables,
// which belong to the package initializer.
func sourceFunctions(built *buildssa.SSA) []*ssa.Function {
	fns := slices.Clone(built.SrcFuncs)
	var addLiterals func(fn *ssa.Function)
	addLiterals = func(fn *ssa.Function) {
		for _, lit := range fn.AnonFuncs {
			fns = append(fns, lit)
			addLiterals(lit)
		}
	}
	if initializer := built.Pkg.Func("init"); initializer != nil {
		addLiterals(initializer)
	}
	return fns
}
