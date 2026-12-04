package requestlife

import (
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// leakFact records the parameters of a function that reach an escape, so a handler that passes request data
// to the function, from this package or another, is reported at the call.
type leakFact struct {
	Params []leakedParam
}

// leakedParam is one parameter of a leakFact; Index counts the receiver of a method as parameter 0.
type leakedParam struct {
	Name  string
	Via   string // how the parameter finally escapes, such as "a package-level variable"
	Index int
}

// AFact marks leakFact as an analysis.Fact.
func (*leakFact) AFact() {}

func (f *leakFact) String() string {
	parts := make([]string, len(f.Params))
	for i, p := range f.Params {
		parts[i] = "leaks " + p.Name + " through " + p.Via
	}
	return strings.Join(parts, ", ")
}

// exportLeakFacts computes which parameters of the functions of the package escape and exports a fact for
// each function that has one. Functions of the package that call each other, recursion included, see each
// other's facts as they grow, until none does.
func (c *checker) exportLeakFacts() {
	var declared []*ssa.Function
	for _, fn := range c.funcs {
		if fn.Parent() == nil && fn.Object() != nil && len(c.paramsToSeed(fn)) > 0 {
			declared = append(declared, fn)
		}
	}
	for changed := true; changed; {
		changed = false
		for _, fn := range declared {
			obj, ok := fn.Object().(*types.Func)
			if !ok {
				continue
			}
			fact := c.paramLeaks(fn)
			if fact != nil && (c.leaks[obj] == nil || len(fact.Params) > len(c.leaks[obj].Params)) {
				c.leaks[obj] = fact
				changed = true
			}
		}
	}
	for obj, fact := range c.leaks {
		c.pass.ExportObjectFact(obj, fact)
	}
}

// paramsToSeed returns the indexes of the parameters of fn whose escape a fact records: those that can hold
// request data. A request context is not one of them: a function that receives it is a handler, whose escapes
// are reported where they happen.
func (c *checker) paramsToSeed(fn *ssa.Function) []int {
	var seeds []int
	for i, p := range fn.Params {
		if carries(p.Type()) && !c.isRequestType(p.Type()) {
			seeds = append(seeds, i)
		}
	}
	return seeds
}

// paramLeaks returns the fact of fn, or nil when none of its parameters escapes. Only an escape that every
// call of fn goes through counts: one in fn itself, not in a closure fn may never run, on a block that every
// return of fn passes. A parameter that escapes on some paths only, such as the parent a context.WithCancel
// watches when it is not one of the context package's own, earns no fact.
func (c *checker) paramLeaks(fn *ssa.Function) *leakFact {
	f := newParamFlow(c, fn)
	for _, i := range c.paramsToSeed(fn) {
		f.seedParam(i)
	}
	f.solve()
	var fact leakFact
	for _, e := range f.escapes() {
		if !alwaysRuns(fn, e.block) {
			continue
		}
		for _, o := range e.from {
			if o.param == nil || slices.ContainsFunc(fact.Params, func(p leakedParam) bool { return p.Index == o.index }) {
				continue
			}
			fact.Params = append(fact.Params, leakedParam{Index: o.index, Name: o.param.Name(), Via: e.inner})
		}
	}
	if len(fact.Params) == 0 {
		return nil
	}
	slices.SortFunc(fact.Params, func(a, b leakedParam) int { return a.Index - b.Index })
	return &fact
}

// leaksOf returns the fact of the function obj, from this package while it is computed or from the package
// that declares it, or nil.
func (c *checker) leaksOf(obj *types.Func) *leakFact {
	if obj.Pkg() == c.pass.Pkg {
		return c.leaks[obj]
	}
	var fact leakFact
	if c.pass.ImportObjectFact(obj, &fact) {
		return &fact
	}
	return nil
}

// source returns the origin of the request data a call reads, or nil when the call reads none.
func (c *checker) source(call *ssa.Call) *origin {
	obj := calledFunc(call.Common())
	if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != fiberPath {
		return nil
	}
	if recv := obj.Signature().Recv(); recv != nil {
		named := namedOf(recv.Type())
		if !sourceMethods[obj.Name()] || named == nil || !sourceReceivers[named.Obj().Name()] {
			return nil
		}
	} else if !genericSources[obj.Name()] || !isText(call.Type()) {
		return nil
	}
	expr := c.calls[call.Pos()]
	if expr == nil {
		return &origin{pos: call.Pos(), end: call.Pos(), what: "request data from " + obj.Name()}
	}
	return &origin{pos: expr.Pos(), end: expr.End(), what: "request data from " + types.ExprString(expr.Fun)}
}

// findAbandons records, for each function of the package, the parameters it passes to Abandon or
// ScheduleReclaim, directly or through another function of the package.
func (c *checker) findAbandons() {
	for changed := true; changed; {
		changed = false
		for _, fn := range c.funcs {
			for _, b := range fn.Blocks {
				for _, in := range b.Instrs {
					call, ok := in.(ssa.CallInstruction)
					if !ok {
						continue
					}
					for _, i := range c.abandonedBy(fn, call.Common()) {
						if !c.abandoned[fn][i] {
							if c.abandoned[fn] == nil {
								c.abandoned[fn] = make(map[int]bool)
							}
							c.abandoned[fn][i] = true
							changed = true
						}
					}
				}
			}
		}
	}
}

// abandonedBy returns the indexes of the parameters of fn that a call abandons.
func (c *checker) abandonedBy(fn *ssa.Function, common *ssa.CallCommon) []int {
	if obj := calledFunc(common); obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == fiberPath &&
		(obj.Name() == "Abandon" || obj.Name() == "ScheduleReclaim") {
		if i := paramIndex(fn, receiver(common)); i >= 0 {
			return []int{i}
		}
		return nil
	}
	callee := common.StaticCallee()
	if callee == nil || c.abandoned[callee] == nil {
		return nil
	}
	var indexes []int
	for j, arg := range common.Args {
		if c.abandoned[callee][j] {
			if i := paramIndex(fn, arg); i >= 0 {
				indexes = append(indexes, i)
			}
		}
	}
	return indexes
}

// abandons reports whether the handler fn hands one of its parameters to Abandon or ScheduleReclaim.
func (c *checker) abandons(fn *ssa.Function) bool {
	return len(c.abandoned[fn]) > 0
}

// paramIndex returns the index of the parameter of fn that v is, or -1. It sees through interface conversions
// and through the cell the SSA form moves a parameter into when a closure captures it.
func paramIndex(fn *ssa.Function, v ssa.Value) int {
	for {
		switch x := v.(type) {
		case *ssa.UnOp:
			cell, ok := x.X.(*ssa.Alloc)
			if x.Op != token.MUL || !ok {
				return -1
			}
			v = storedParam(cell)
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.TypeAssert:
			v = x.X
		case *ssa.Parameter:
			if x.Parent() == fn {
				return slices.Index(fn.Params, x)
			}
			return -1
		default:
			return -1
		}
	}
}

// storedParam returns the parameter stored into cell, the cell of a captured parameter, or nil.
func storedParam(cell *ssa.Alloc) ssa.Value {
	for _, ref := range *cell.Referrers() {
		if store, ok := ref.(*ssa.Store); ok && store.Addr == cell {
			if p, isParam := store.Val.(*ssa.Parameter); isParam {
				return p
			}
		}
	}
	return nil
}

// alwaysRuns reports whether every call of fn that returns runs block: block belongs to fn itself and
// dominates each block that returns.
func alwaysRuns(fn *ssa.Function, block *ssa.BasicBlock) bool {
	if block == nil || block.Parent() != fn {
		return false
	}
	returns := false
	for _, b := range fn.Blocks {
		if len(b.Instrs) == 0 {
			continue
		}
		if _, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return); ok {
			if !block.Dominates(b) {
				return false
			}
			returns = true
		}
	}
	return returns
}
