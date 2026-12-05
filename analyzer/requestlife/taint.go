package requestlife

import (
	"go/token"
	"go/types"
	"iter"
	"slices"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"
)

// origin is the request source that a diagnostic names.
type origin struct {
	name string
	pos  token.Pos
}

// all is the set of every field of a struct, or of every result of a call.
const all = ^uint64(0)

// mark is what the checker knows about a value.
type mark struct {
	data   *origin // the request data that the value holds
	object *origin // the request object that the value is or holds, which no copy keeps alive
	fields uint64  // the fields that hold the data when the value is a struct or points to one, all for any other value
	params uint64  // the parameters of the enclosing declared function that the value may hold
}

// bit returns the set that holds the field i alone. The fields of a struct
// that has more of them than a set has room for share their places.
func bit(i int) uint64 {
	return 1 << (i % 64)
}

// whole returns the mark of a value that is request data from src, or that
// holds it in a part that is not known.
func whole(src *origin) mark {
	return mark{data: src, fields: all}
}

func (m mark) merge(other mark) mark {
	if m.data == nil {
		m.data = other.data
	}
	if m.object == nil {
		m.object = other.object
	}
	m.fields |= other.fields
	m.params |= other.params
	return m
}

// field returns what field i, of type t, holds of a value with the mark m.
// The data is in the fields that m names. The request object is only where
// the type has room for one, such as the Request field of a
// fasthttp.RequestCtx, so the other fields of a struct that holds a context
// stay clean.
func (m mark) field(i int, t types.Type) mark {
	part := m
	if m.fields&bit(i) != 0 {
		part.fields = all
	}
	return narrow(part, t)
}

// without returns m without the data in the fields gone.
func (m mark) without(gone uint64) mark {
	if m.fields &^= gone; m.fields == 0 {
		m.data = nil
	}
	return m
}

// checker follows request values through the functions of one package.
type checker struct {
	pass      *analysis.Pass
	marks     map[ssa.Value]mark
	contexts  map[*types.Named]string               // the display name of each type that is a context
	closures  map[*ssa.Function]*ssa.MakeClosure    // where each function literal is created
	handlers  map[*ssa.Function]bool                // the methods that Fiber keeps as handlers
	writes    map[*ssa.Alloc][]write                // the marked values that go into each local variable
	scoped    map[*ssa.Function]bool                // the functions that hold a context
	abandoned map[*ssa.Function]bool                // the functions that keep their context alive
	summaries map[*types.Func]summary               // what the declared functions do with their arguments
	sites     map[*types.Func][]ssa.CallInstruction // the calls of each declared function
	reported  map[report]bool
	ignores   map[line]*ignore
	found     []analysis.Diagnostic
	work      []ssa.Value
	immutable bool
}

func newChecker(pass *analysis.Pass, immutable bool) *checker {
	c := &checker{
		pass:      pass,
		immutable: immutable,
		marks:     make(map[ssa.Value]mark),
		contexts:  make(map[*types.Named]string),
		closures:  make(map[*ssa.Function]*ssa.MakeClosure),
		handlers:  make(map[*ssa.Function]bool),
		writes:    make(map[*ssa.Alloc][]write),
		scoped:    make(map[*ssa.Function]bool),
		abandoned: make(map[*ssa.Function]bool),
		summaries: make(map[*types.Func]summary),
		sites:     make(map[*types.Func][]ssa.CallInstruction),
		reported:  make(map[report]bool),
		ignores:   make(map[line]*ignore),
	}
	c.readIgnores()
	return c
}

// check marks the request values of fns and follows them until nothing
// changes. Marks only grow, so the work ends, and its order decides no more
// than which of two sources a report names.
func (c *checker) check(fns []*ssa.Function) {
	for _, fn := range fns {
		for instr := range instructions(fn) {
			if closure, ok := instr.(*ssa.MakeClosure); ok {
				if made, ok := closure.Fn.(*ssa.Function); ok {
					c.closures[made] = closure
				}
			}
		}
	}
	// A function literal in code that cannot run is never made: nothing binds its variables.
	fns = slices.DeleteFunc(fns, func(fn *ssa.Function) bool {
		for ; fn.Parent() != nil; fn = fn.Parent() {
			if len(fn.FreeVars) > 0 && c.closures[fn] == nil {
				return true
			}
		}
		return false
	})
	for _, fn := range fns {
		c.index(fn)
	}
	for _, fn := range fns {
		for instr := range instructions(fn) {
			if call, ok := instr.(ssa.CallInstruction); ok {
				c.call(call)
			}
		}
	}
	for len(c.work) > 0 {
		v := c.work[len(c.work)-1]
		c.work = c.work[:len(c.work)-1]
		for _, instr := range *v.Referrers() {
			c.flow(v, instr)
		}
	}
}

func instructions(fn *ssa.Function) iter.Seq[ssa.Instruction] {
	return func(yield func(ssa.Instruction) bool) {
		for _, block := range fn.Blocks {
			for _, instr := range block.Instrs {
				if !yield(instr) {
					return
				}
			}
		}
	}
}

// index records what the sinks need to know about fn before any value is
// followed, and marks its parameters and its contexts.
func (c *checker) index(fn *ssa.Function) {
	for i, param := range fn.Params {
		if fn.Parent() == nil {
			c.taint(param, mark{params: 1 << i})
		}
		c.markContext(param)
	}
	for _, free := range fn.FreeVars {
		c.markContext(free)
	}
	for instr := range instructions(fn) {
		if v, ok := instr.(ssa.Value); ok {
			c.markContext(v)
		}
		switch instr := instr.(type) {
		case *ssa.MakeClosure:
			// Only the wrapper of a method value has a declared function behind it.
			made, ok := instr.Fn.(*ssa.Function)
			if !ok {
				continue
			}
			if method, ok := made.Object().(*types.Func); ok && registered(instr) {
				c.handlers[fn.Prog.FuncValue(method)] = true
			}
		case ssa.CallInstruction:
			callee := calleeOf(instr.Common())
			if callee == nil {
				continue
			}
			if callee.Pkg() == c.pass.Pkg {
				c.sites[callee] = append(c.sites[callee], instr)
			}
			if e, ok := modelOf(callee); ok && e.effect == abandon {
				c.abandoned[fn] = true
			}
		}
	}
}

// markContext marks v when its type says that it is a context.
func (c *checker) markContext(v ssa.Value) {
	name := c.contextName(v.Type())
	if name == "" {
		return
	}
	c.scoped[v.Parent()] = true
	c.taint(v, mark{object: &origin{name: name, pos: v.Pos()}})
}

// contextName returns the display name of t when t is one of Fiber's context
// types, a pointer to one, or a type that embeds one. It returns "" otherwise.
func (c *checker) contextName(t types.Type) string {
	named := namedType(t)
	if named == nil || named.Obj().Pkg() == nil {
		return ""
	}
	if name, ok := c.contexts[named]; ok {
		return name
	}
	c.contexts[named] = "" // ends the walk of a type that embeds a pointer to itself
	obj := named.Obj()
	found := false
	switch u := named.Underlying().(type) {
	case *types.Struct:
		for field := range u.Fields() {
			found = found || field.Embedded() && c.contextName(field.Type()) != ""
		}
	case *types.Interface:
		for embedded := range u.EmbeddedTypes() {
			found = found || c.contextName(embedded) != ""
		}
	}
	if _, ok := fiberTypes[obj.Name()]; found || ok && obj.Pkg().Path() == fiberPath {
		c.contexts[named] = obj.Pkg().Name() + "." + obj.Name()
	}
	return c.contexts[named]
}

// taint adds m to what is known about v, and queues v when that is news.
func (c *checker) taint(v ssa.Value, m mark) {
	// A constant, a function or a package-level variable has no referrers to follow.
	if !mayAlias(v.Type()) || v.Referrers() == nil {
		return
	}
	old := c.marks[v]
	merged := old.merge(m)
	if merged == old {
		return
	}
	c.marks[v] = merged
	c.work = append(c.work, v)
}

// flow moves the mark of v to what instr makes of it.
func (c *checker) flow(v ssa.Value, instr ssa.Instruction) {
	m := c.markAt(v, instr)
	if made, ok := instr.(ssa.Value); ok {
		if from, field := base(made); from == v {
			if field != noField {
				m = m.field(field, made.Type())
			}
			c.taint(made, m)
			return
		}
	}
	fn := instr.Parent()
	switch instr := instr.(type) {
	case *ssa.Phi:
		c.taint(instr, m)
	case *ssa.UnOp:
		if instr.Op == token.ARROW {
			c.taint(instr, m)
		}
	case *ssa.Store:
		if instr.Val == v {
			c.put(instr.Addr, m, instr, instr.Pos(), "stored in")
		}
	case *ssa.MapUpdate:
		if instr.Map != v {
			c.put(instr.Map, m, instr, instr.Pos(), "stored in")
		}
	case *ssa.Send:
		if instr.X == v {
			c.put(instr.Chan, m, instr, instr.Pos(), "sent on")
		}
	case *ssa.Select:
		for _, state := range instr.States {
			if state.Send == v {
				c.put(state.Chan, m, instr, state.Pos, "sent on")
			}
		}
	case *ssa.MakeClosure:
		// The wrapper of a method value has a declared function behind it, and is not read.
		if made, ok := instr.Fn.(*ssa.Function); ok && made.Object() == nil {
			for i, binding := range instr.Bindings {
				if binding == v {
					c.taint(made.FreeVars[i], m)
				}
			}
		}
		c.taint(instr, m)
	case *ssa.Return:
		if returned := (summary{Source: m.data != nil, Returns: m.params}); returned != (summary{}) {
			returned.Results = 1 << slices.Index(instr.Results, v)
			c.summarize(fn, returned)
		}
	case ssa.CallInstruction:
		c.call(instr)
	}
}

// noField is the field of a view that is not one field of a struct.
const noField = -1

// base returns the operand that v is a view of: another form of it, a part of
// it, or what is stored in it. It also returns the field when v is one field
// of a struct, the one view for which the analyzer knows what it leaves out.
func base(v ssa.Value) (from ssa.Value, field int) { //nolint:nonamedreturns // gocritic unnamedResult requires result names
	switch v := v.(type) {
	case *ssa.Field:
		return v.X, v.Field
	case *ssa.FieldAddr:
		return v.X, v.Field
	case *ssa.ChangeInterface:
		return v.X, noField
	case *ssa.ChangeType:
		return v.X, noField
	case *ssa.Convert:
		// Every other conversion makes a number or a copy.
		if isUnsafePointer(v.Type()) || isUnsafePointer(v.X.Type()) {
			return v.X, noField
		}
	case *ssa.Extract:
		return v.Tuple, noField
	case *ssa.Index:
		return v.X, noField
	case *ssa.IndexAddr:
		return v.X, noField
	case *ssa.Lookup:
		return v.X, noField
	case *ssa.MakeInterface:
		return v.X, noField
	case *ssa.Next:
		return v.Iter, noField
	case *ssa.Range:
		return v.X, noField
	case *ssa.Slice:
		return v.X, noField
	case *ssa.SliceToArrayPointer:
		return v.X, noField
	case *ssa.TypeAssert:
		return v.X, noField
	case *ssa.UnOp:
		if v.Op == token.MUL {
			return v.X, noField
		}
	}
	return nil, noField
}

// narrow returns what a value of type t holds of m when the value may be
// only a part of what m describes. The data must be in every part. The
// request object needs a type with room for a fasthttp object.
func narrow(m mark, t types.Type) mark {
	if m.fields != all {
		m.data, m.fields = nil, 0
	}
	if !isFasthttp(t) {
		m.object = nil
	}
	return m
}

func isUnsafePointer(t types.Type) bool {
	basic, ok := t.Underlying().(*types.Basic)
	return ok && basic.Kind() == types.UnsafePointer
}

// call applies what is known about the callee of call to its operands.
func (c *checker) call(call ssa.CallInstruction) {
	common := call.Common()
	if builtin, ok := common.Value.(*ssa.Builtin); ok {
		c.builtin(call, builtin.Name())
		return
	}
	if _, ok := call.(*ssa.Go); ok {
		for _, operand := range call.Operands(nil) {
			c.spawn(call, c.markAt(*operand, call))
		}
	}
	fn := calleeOf(common)
	if fn == nil {
		return
	}
	if e, ok := modelOf(fn); ok {
		c.model(call, fn, e)
		return
	}
	recv, _ := operands(common)
	if recv != nil {
		c.fasthttp(call, fn, c.markAt(recv, call))
	}
	c.apply(call, fn, c.summaryOf(fn))
}

// calleeOf returns the declared function or the interface method that a call
// names. It returns nil for a call of a function value, and for the methods of
// the predeclared error type, which have no package.
func calleeOf(common *ssa.CallCommon) *types.Func {
	if common.IsInvoke() {
		if common.Method.Pkg() == nil {
			return nil
		}
		return common.Method
	}
	callee := common.StaticCallee()
	if callee == nil {
		return nil
	}
	fn, ok := callee.Object().(*types.Func)
	// The wrapper of a method value or a method expression takes other arguments than its method.
	if !ok || (fn.Signature().Recv() == nil) != (callee.Signature.Recv() == nil) {
		return nil
	}
	return fn.Origin()
}

// operands splits the operands of a call into the receiver, if any, and the arguments.
func operands(common *ssa.CallCommon) (recv ssa.Value, args []ssa.Value) { //nolint:nonamedreturns // gocritic unnamedResult requires result names
	switch {
	case common.IsInvoke():
		return common.Value, common.Args
	case common.Signature().Recv() != nil:
		return common.Args[0], common.Args[1:]
	}
	return nil, common.Args
}

// result marks the results of call that are in the set results. A go or
// defer statement has none.
func (c *checker) result(call ssa.CallInstruction, results uint64, m mark) {
	v := call.Value()
	if v == nil {
		return
	}
	if _, ok := v.Type().(*types.Tuple); !ok {
		c.taint(v, m)
		return
	}
	for _, instr := range *v.Referrers() {
		if extract, ok := instr.(*ssa.Extract); ok && results&(1<<extract.Index) != 0 {
			c.taint(extract, m)
		}
	}
}

// values returns the set of the results of call that are not an error: the
// error that comes with a result of the modeled API holds nothing of the request.
func values(call ssa.CallInstruction) uint64 {
	var set uint64
	results := call.Common().Signature().Results()
	for i := range results.Len() {
		if !types.Identical(results.At(i).Type(), types.Universe.Lookup("error").Type()) {
			set |= 1 << i
		}
	}
	return set
}

// registered reports whether the function value v is handed to Fiber, which
// keeps a handler for as long as the application runs.
func registered(v ssa.Value) bool {
	for _, instr := range *v.Referrers() {
		switch instr := instr.(type) {
		case ssa.CallInstruction:
			if fn := calleeOf(instr.Common()); fn != nil && fn.Pkg().Path() == fiberPath {
				return true
			}
		case *ssa.MakeInterface:
			if registered(instr) {
				return true
			}
		case *ssa.Slice:
			if registered(instr) {
				return true
			}
		case *ssa.Store:
			// The handlers after the first one travel in a slice.
			if root, _ := rootOf(instr.Addr); instr.Val == v && registered(root) {
				return true
			}
		}
	}
	return false
}

// builtin handles the built-in functions that return memory of their arguments.
func (c *checker) builtin(call ssa.CallInstruction, name string) {
	args := call.Common().Args
	switch name {
	case "append":
		// The result shares the array of the first argument. It holds the new
		// elements only when they are references: bytes and numbers are copied.
		c.result(call, all, c.markAt(args[0], call))
		if slice, ok := call.Common().Signature().Results().At(0).Type().Underlying().(*types.Slice); ok && mayAlias(slice.Elem()) {
			c.result(call, all, c.markAt(args[1], call))
		}
	case "max", "min":
		for _, arg := range args {
			c.result(call, all, c.markAt(arg, call))
		}
	case "Add", "Slice", "SliceData", "String", "StringData": //nolint:usestdlibvars // these are the functions of package unsafe
		c.result(call, all, c.markAt(args[0], call))
	}
}

// model applies the entry e of the model to a call of fn.
func (c *checker) model(call ssa.CallInstruction, fn *types.Func, e entry) {
	if e.immutable && c.immutable {
		return
	}
	recv, args := operands(call.Common())
	src := &origin{name: displayName(fn), pos: call.Pos()}
	switch e.effect {
	case data:
		c.result(call, values(call), whole(src))
	case object:
		c.result(call, values(call), mark{object: src})
	case fills:
		for arg := range e.of(args) {
			c.put(arg, whole(src), call, call.Pos(), "stored in")
		}
	case later:
		for arg := range e.of(args) {
			c.sink(call.Parent(), call.Pos(), deferred, "used by a callback that runs after the handler has returned", c.markAt(arg, call))
		}
	case timer:
		// Only a timer that the caller drops, and does not wait for, is sure to fire late.
		if v := call.Value(); (v != nil && len(*v.Referrers()) > 0) || c.waits(call) {
			return
		}
		for arg := range e.of(args) {
			c.sink(call.Parent(), call.Pos(), deferred, "used by a timer that nothing can stop", c.markAt(arg, call))
		}
	case alias:
		for arg := range e.of(args) {
			c.result(call, all, c.markAt(arg, call))
		}
	case stores:
		for arg := range e.of(args) {
			c.put(recv, c.markAt(arg, call), call, call.Pos(), "stored in")
		}
	case abandon:
		// index has recorded it for the sinks.
	}
}

// fasthttp marks the result of a method of a fasthttp object that the request owns.
func (c *checker) fasthttp(call ssa.CallInstruction, fn *types.Func, recv mark) {
	result := fasthttpResult(fn)
	if result == data && (recv.data != nil || recv.object != nil) {
		recv = whole(&origin{name: displayName(fn), pos: call.Pos()}).merge(mark{params: recv.params})
	}
	if result != 0 {
		c.result(call, all, recv)
	}
}
