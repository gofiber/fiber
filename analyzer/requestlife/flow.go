package requestlife

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// origin is where a tainted value comes from: a call that read the request, the request context itself, or,
// while facts are computed, a parameter of the function.
type origin struct {
	param   *ssa.Parameter // the parameter the taint starts at, when facts are computed
	what    string         // "request data from c.Get", "the request context c"
	pos     token.Pos
	end     token.Pos
	index   int  // the index of param among the parameters of its function
	context bool // the value is the request context rather than data read from it
}

// afterFunc runs its function argument after the call returns: a closure handed to it escapes.
const afterFunc = "time.AfterFunc"

// escape is a place where a tainted value outlives the handler.
type escape struct {
	block *ssa.BasicBlock // the block of the instruction through which it escapes
	via   string          // how it escapes, as the diagnostic says it
	inner string          // how it finally escapes, which a fact about a parameter records
	from  []*origin       // the origins of the values that escape there
	pos   token.Pos
}

// flow is the taint analysis of one function and the closures it declares. Taint starts at the seeds and
// follows values through views, conversions that do not copy, memory the function owns, captured variables
// and the calls that preserve aliasing; any other call stops it.
type flow struct {
	c        *checker
	root     *ssa.Function
	scope    map[*ssa.Function]*ssa.Function // each function to the handler whose request it tracks, or nil
	bindings map[*ssa.FreeVar]ssa.Value      // each captured variable to the value its closure was given
	taint    map[ssa.Value]*origin
	funcs    []*ssa.Function
	handlers bool // the request is tracked from the parameters and source calls of handlers
	changed  bool
}

// newHandlerFlow prepares the analysis of root and its closures that tracks the request data the handlers
// among them read, from their request parameters and source calls.
func newHandlerFlow(c *checker, root *ssa.Function) *flow {
	f := newFlow(c, root)
	f.handlers = true
	for _, fn := range f.funcs { // a function comes after the one that declares it
		owner := f.scope[fn.Parent()]
		if f.requestParams(fn) != nil {
			owner = fn
		}
		f.scope[fn] = owner
	}
	return f
}

// newParamFlow prepares the analysis of root and its closures that tracks only what seedParam seeds.
func newParamFlow(c *checker, root *ssa.Function) *flow {
	return newFlow(c, root)
}

func newFlow(c *checker, root *ssa.Function) *flow {
	f := &flow{
		c:        c,
		root:     root,
		scope:    make(map[*ssa.Function]*ssa.Function),
		bindings: make(map[*ssa.FreeVar]ssa.Value),
		taint:    make(map[ssa.Value]*origin),
	}
	var add func(fn *ssa.Function)
	add = func(fn *ssa.Function) {
		f.funcs = append(f.funcs, fn)
		f.scope[fn] = root
		for _, anon := range fn.AnonFuncs {
			add(anon)
		}
	}
	add(root)
	for _, fn := range f.funcs {
		for _, b := range fn.Blocks {
			for _, in := range b.Instrs {
				closure, ok := in.(*ssa.MakeClosure)
				if !ok {
					continue
				}
				anon, ok := closure.Fn.(*ssa.Function)
				if !ok {
					continue
				}
				for i, bound := range closure.Bindings {
					f.bindings[anon.FreeVars[i]] = bound
				}
			}
		}
	}
	return f
}

// requestParams returns the parameters of fn that are request state. A function with one is a handler,
// whichever of the shapes adapter.go accepts it has.
func (f *flow) requestParams(fn *ssa.Function) []*ssa.Parameter {
	var params []*ssa.Parameter
	for _, p := range fn.Params {
		if f.c.isRequestType(p.Type()) {
			params = append(params, p)
		}
	}
	return params
}

// seedHandlers taints the request parameters of the handlers in the flow and reports whether there is one.
func (f *flow) seedHandlers() bool {
	seeded := false
	for _, fn := range f.funcs {
		if f.scope[fn] != fn {
			continue
		}
		for _, p := range f.requestParams(fn) {
			f.taint[p] = &origin{
				pos: p.Pos(), end: p.Pos() + token.Pos(len(p.Name())), what: "the request context " + p.Name(),
				context: true,
			}
			seeded = true
		}
	}
	return seeded
}

// seedParam taints the i-th parameter of the root function.
func (f *flow) seedParam(i int) {
	p := f.root.Params[i]
	f.taint[p] = &origin{param: p, index: i, pos: p.Pos(), what: p.Name()}
}

// solve propagates the taint until nothing changes. Taint only grows, so it ends.
func (f *flow) solve() {
	for f.changed = true; f.changed; {
		f.changed = false
		for _, fn := range f.funcs {
			for _, b := range fn.Blocks {
				for _, in := range b.Instrs {
					f.propagate(in)
				}
			}
		}
		for fv, bound := range f.bindings {
			f.follow(fv, bound)
		}
	}
}

func (f *flow) propagate(instr ssa.Instruction) {
	switch in := instr.(type) {
	case *ssa.Phi:
		for _, edge := range in.Edges {
			f.follow(in, edge)
		}
	case *ssa.MakeClosure:
		for _, bound := range in.Bindings {
			f.follow(in, bound)
		}
	case *ssa.Call:
		f.call(in)
	case *ssa.Store:
		f.taintOwner(in.Parent(), in.Addr, f.taint[in.Val])
	case *ssa.MapUpdate:
		f.taintOwner(in.Parent(), in.Map, f.first(in.Key, in.Value))
	case ssa.Value:
		if from := viewed(instr); from != nil {
			f.follow(in, from)
		}
	}
}

// viewed returns the value whose memory the result of in views or holds, or nil when in makes something new.
func viewed(in ssa.Instruction) ssa.Value {
	switch in := in.(type) {
	case *ssa.UnOp:
		if in.Op == token.MUL {
			return in.X
		}
	case *ssa.Convert:
		if !copies(in.X.Type(), in.Type()) {
			return in.X
		}
	case *ssa.ChangeType:
		return in.X
	case *ssa.ChangeInterface:
		return in.X
	case *ssa.MakeInterface:
		return in.X
	case *ssa.TypeAssert:
		return in.X
	case *ssa.SliceToArrayPointer:
		return in.X
	case *ssa.Slice:
		return in.X
	case *ssa.Field:
		return in.X
	case *ssa.FieldAddr:
		return in.X
	case *ssa.Index:
		return in.X
	case *ssa.IndexAddr:
		return in.X
	case *ssa.Lookup:
		return in.X
	case *ssa.Range:
		return in.X
	case *ssa.Next:
		return in.Iter
	case *ssa.Extract:
		return in.Tuple
	}
	return nil
}

func (f *flow) call(in *ssa.Call) {
	common := in.Common()
	if f.handlers && f.scope[in.Parent()] != nil {
		if o := f.c.source(in); o != nil {
			f.mark(in, o)
			return
		}
		// c.Req(), c.RequestCtx() and the like hand out more of the same request.
		if recv := receiver(common); recv != nil && f.c.isRequestType(in.Type()) {
			if o := f.taint[recv]; o != nil && o.context {
				f.mark(in, o)
			}
		}
	}
	if b, ok := common.Value.(*ssa.Builtin); ok && b.Name() == "append" {
		f.follow(in, common.Args[0])
		if slice, isSlice := in.Type().Underlying().(*types.Slice); isSlice && carries(slice.Elem()) {
			f.follow(in, common.Args[1])
		}
		return
	}
	callee := common.StaticCallee()
	if callee == nil {
		return
	}
	if aliasing[fullName(calledFunc(common))] && len(common.Args) > 0 {
		f.follow(in, common.Args[0])
	}
	// A closure the flow declares and calls: its parameters are what the call passes.
	if slices.Contains(f.funcs, callee) {
		for i, arg := range common.Args {
			f.follow(callee.Params[i], arg)
		}
	}
}

// taintOwner taints the memory that a store in fn through addr writes into, when it belongs to the handler of
// fn. A global, memory a parameter reaches and memory of an enclosing function are not tracked: storing there
// is the escape itself, which escapes reports, or memory the caller owns.
func (f *flow) taintOwner(fn *ssa.Function, addr ssa.Value, o *origin) {
	if o == nil {
		return
	}
	owner := f.owner(addr)
	if _, isParam := owner.(*ssa.Parameter); isParam {
		return
	}
	if home := parentOf(owner); home != nil && within(home, f.scope[fn]) {
		f.mark(owner, o)
	}
}

// owner returns the value that owns the memory v views: the variable, allocation or map at the root of its
// field, element and pointer accesses, followed out of closures to the value they captured.
func (f *flow) owner(v ssa.Value) ssa.Value {
	for {
		if fv, ok := v.(*ssa.FreeVar); ok {
			bound, found := f.bindings[fv]
			if !found {
				return v
			}
			v = bound
			continue
		}
		in, ok := v.(ssa.Instruction)
		if !ok {
			return v
		}
		from := viewed(in)
		if from == nil {
			return v
		}
		v = from
	}
}

func (f *flow) first(values ...ssa.Value) *origin {
	for _, v := range values {
		if o := f.taint[v]; o != nil {
			return o
		}
	}
	return nil
}

// follow taints dst with the origin of src, if src is tainted.
func (f *flow) follow(dst, src ssa.Value) {
	if o := f.taint[src]; o != nil {
		f.mark(dst, o)
	}
}

func (f *flow) mark(v ssa.Value, o *origin) {
	if f.taint[v] != nil || !carries(v.Type()) {
		return
	}
	f.taint[v] = o
	f.changed = true
}

// escapes returns the places where tainted values outlive the handler, once the taint is solved.
func (f *flow) escapes() []escape {
	var found []escape
	var block *ssa.BasicBlock
	add := func(pos token.Pos, via, inner string, from ...*origin) {
		found = append(found, escape{block: block, pos: pos, via: via, inner: inner, from: from})
	}
	for _, fn := range f.funcs {
		for _, b := range fn.Blocks {
			block = b
			for _, in := range b.Instrs {
				switch in := in.(type) {
				case *ssa.Go:
					if f.handlers && f.c.abandons(f.scope[fn]) {
						continue // the context is not reused while the goroutine runs
					}
					if from := f.origins(goOperands(in.Common())...); len(from) > 0 {
						add(in.Pos(), "a goroutine", "a goroutine", from...)
					}
				case *ssa.Store:
					if o := f.taint[in.Val]; o != nil {
						if via := f.kept(fn, in.Addr); via != "" {
							add(in.Pos(), via, via, o)
						}
					}
				case *ssa.MapUpdate:
					if o := f.first(in.Key, in.Value); o != nil {
						if via := f.kept(fn, in.Map); via != "" {
							add(in.Pos(), via, via, o)
						}
					}
				case *ssa.Send:
					if o := f.taint[in.X]; o != nil && !f.createdIn(fn, in.Chan) {
						add(in.Pos(), "a channel send", "a channel send", o)
					}
				case *ssa.Call:
					if e := f.callEscape(in); e != nil {
						e.block = b
						found = append(found, *e)
					}
				}
			}
		}
	}
	return found
}

// callEscape returns the escape of a call that keeps a tainted argument, time.AfterFunc or a function whose
// fact says so, or nil.
func (f *flow) callEscape(in *ssa.Call) *escape {
	common := in.Common()
	obj := calledFunc(common)
	if obj == nil || common.IsInvoke() {
		return nil
	}
	pos := in.Pos()
	if expr := f.c.calls[pos]; expr != nil {
		pos = expr.Pos()
	}
	if fullName(obj) == afterFunc && len(common.Args) == 2 {
		if o := f.taint[common.Args[1]]; o != nil {
			return &escape{pos: pos, via: afterFunc, inner: afterFunc, from: []*origin{o}}
		}
	}
	fact := f.c.leaksOf(obj)
	if fact == nil {
		return nil
	}
	for _, p := range fact.Params {
		if p.Index >= len(common.Args) {
			continue
		}
		if o := f.taint[common.Args[p.Index]]; o != nil {
			via := "a call to " + displayName(f.c.pass.Pkg, obj) + " (" + p.Via + ")"
			return &escape{pos: pos, via: via, inner: p.Via, from: []*origin{o}}
		}
	}
	return nil
}

// goOperands returns the values a go statement hands to the goroutine: its arguments and receiver, or what
// its closure captured.
func goOperands(common *ssa.CallCommon) []ssa.Value {
	ops := slices.Clone(common.Args)
	if closure, ok := common.Value.(*ssa.MakeClosure); ok {
		return append(ops, closure.Bindings...)
	}
	return append(ops, common.Value)
}

// origins returns the distinct origins of the tainted values among values, in order.
func (f *flow) origins(values ...ssa.Value) []*origin {
	var from []*origin
	for _, v := range values {
		if o := f.taint[v]; o != nil && !slices.Contains(from, o) {
			from = append(from, o)
		}
	}
	return from
}

// kept says how a store through addr outlives the handler of fn, or returns "" when the memory belongs to the
// handler or to a caller.
func (f *flow) kept(fn *ssa.Function, addr ssa.Value) string {
	handler := f.scope[fn]
	if handler == nil {
		return ""
	}
	owner := f.owner(addr)
	if _, ok := owner.(*ssa.Global); ok {
		return "a package-level variable"
	}
	if home := parentOf(owner); home != nil && !within(home, handler) {
		return "a variable shared across requests"
	}
	return ""
}

// createdIn reports whether ch was made by the handler of fn or one of its closures.
func (f *flow) createdIn(fn *ssa.Function, ch ssa.Value) bool {
	made, ok := f.owner(ch).(*ssa.MakeChan)
	return ok && within(made.Parent(), f.scope[fn])
}

// parentOf returns the function a value belongs to, or nil for a global, constant or function.
func parentOf(v ssa.Value) *ssa.Function {
	switch v := v.(type) {
	case *ssa.Parameter:
		return v.Parent()
	case ssa.Instruction:
		return v.Parent()
	}
	return nil
}

// within reports whether fn is outer or one of the closures declared in it.
func within(fn, outer *ssa.Function) bool {
	for ; fn != nil; fn = fn.Parent() {
		if fn == outer {
			return true
		}
	}
	return false
}
