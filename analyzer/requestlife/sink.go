package requestlife

import (
	"cmp"
	"go/token"
	"go/types"
	"iter"
	"slices"
	"strconv"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"
)

// The categories of the diagnostics.
const (
	global    = "global"
	captured  = "captured"
	goroutine = "goroutine"
	deferred  = "deferred"
	retained  = "retained"
)

// report identifies a diagnostic, so that one place is reported once.
type report struct {
	category string
	pos      token.Pos
}

// put records that the instruction at puts m into the memory behind addr.
func (c *checker) put(addr ssa.Value, m mark, at ssa.Instruction, pos token.Pos, verb string) {
	fn := at.Parent()
	root, field := rootOf(addr)
	if field != noField && m.data != nil {
		m.fields = bit(field)
	}
	switch category, place := c.outlives(root, fn); category {
	case global:
		c.sink(fn, pos, category, verb+" "+place, m)
		return
	case captured:
		// The place was there before the request began. A parameter proves
		// nothing here: it may come from the very call that made the place.
		c.sink(fn, pos, category, verb+" "+place, mark{data: m.data, object: m.object})
		m = mark{params: m.params}
	}
	if param, ok := root.(*ssa.Parameter); ok && m.data != nil {
		c.summarize(param.Parent(), summary{Fills: 1 << slices.Index(param.Parent().Params, param)})
	}
	// A variable that a function literal shares is the same variable in the
	// function around it, where the literal may write it at any time once it is made.
	for {
		c.write(root, write{at: at, field: field, mark: m})
		free, ok := root.(*ssa.FreeVar)
		if !ok {
			return
		}
		root, at = c.binding(free), c.closures[free.Parent()]
	}
}

// rootOf returns the value that owns the memory behind v, and the field
// which v lies in, if it is known: the field of the struct that the value is,
// points to, or has as its elements.
func rootOf(v ssa.Value) (root ssa.Value, field int) { //nolint:nonamedreturns // gocritic unnamedResult requires result names
	field = noField
	for {
		from, part := base(v)
		if from == nil {
			return v, field
		}
		if v = from; part != noField {
			field = part
		}
	}
}

// write is one place that puts a marked value into a local variable.
type write struct {
	at    ssa.Instruction // the store, the call, or the function literal that writes
	mark  mark
	field int // the field of the variable that is written, if it is known
}

// write records that w goes into root. A local variable keeps each write
// apart, because a use finds only some of them, and its uses are followed
// again when there is news. Other memory has one mark for all of it.
func (c *checker) write(root ssa.Value, w write) {
	local, ok := root.(*ssa.Alloc)
	if !ok {
		c.taint(root, w.mark)
		return
	}
	writes := c.writes[local]
	i := slices.IndexFunc(writes, func(old write) bool { return old.at == w.at && old.field == w.field })
	if i < 0 {
		i, writes = len(writes), append(writes, write{at: w.at, field: w.field})
	}
	if merged := writes[i].mark.merge(w.mark); merged != writes[i].mark {
		writes[i].mark = merged
		c.writes[local] = writes
		c.work = append(c.work, local)
	}
}

// markAt returns the mark of v as the instruction user finds it. A local
// variable holds what a write puts there, until a store to the same place
// replaces it. So a read finds the writes that can run before it with no such
// store in between. Two things are not known to that precision: a function
// literal writes at any time once it is made, and a user that gets the
// variable itself, as a call or a function literal does, can read at any time,
// so the writes that can run after it count too.
func (c *checker) markAt(v ssa.Value, user ssa.Instruction) mark {
	m := c.marks[v]
	local, ok := v.(*ssa.Alloc)
	if !ok {
		return m
	}
	field, reads := noField, false
	if made, ok := user.(ssa.Value); ok {
		var from ssa.Value
		from, field = base(made)
		reads = from == v
	}
	is := func(at ssa.Instruction) func(ssa.Instruction) bool {
		return func(instr ssa.Instruction) bool { return instr == at }
	}
	for _, w := range c.writes[local] {
		_, literal := w.at.(*ssa.MakeClosure)
		// A store replaces the write when it covers all that the write
		// marks, or the one field that user reads.
		replaces := func(instr ssa.Instruction) bool {
			store, ok := instr.(*ssa.Store)
			if !ok || literal {
				return false
			}
			part, ok := store.Addr.(*ssa.FieldAddr)
			if !ok || part.X != v {
				return store.Addr == v
			}
			return part.Field == w.field || w.mark == (mark{data: w.mark.data, fields: bit(part.Field)}) || reads && part.Field == field
		}
		if !has(after(w.at, replaces), is(user)) && (reads || !has(after(user, never), is(w.at))) {
			continue
		}
		found := w.mark
		if reads && field != noField {
			found = found.without(^bit(field)) // the data in the other fields
		}
		m = m.merge(found)
	}
	return m
}

// after yields the instructions that can run after at in the function of at,
// up to the ones that end a path.
func after(at ssa.Instruction, ends func(ssa.Instruction) bool) iter.Seq[ssa.Instruction] {
	return func(yield func(ssa.Instruction) bool) {
		seen := make(map[*ssa.BasicBlock]bool)
		var walk func(block *ssa.BasicBlock, instrs []ssa.Instruction) bool
		walk = func(block *ssa.BasicBlock, instrs []ssa.Instruction) bool {
			for _, instr := range instrs {
				if ends(instr) {
					return true
				}
				if !yield(instr) {
					return false
				}
			}
			for _, next := range block.Succs {
				if !seen[next] {
					seen[next] = true
					if !walk(next, next.Instrs) {
						return false
					}
				}
			}
			return true
		}
		block := at.Block()
		walk(block, block.Instrs[slices.Index(block.Instrs, at)+1:])
	}
}

func never(ssa.Instruction) bool { return false }

// outlives returns the category and the description of root when root
// provably lives longer than the call of the handler that fn is a part of.
func (c *checker) outlives(root ssa.Value, fn *ssa.Function) (category, place string) { //nolint:nonamedreturns // gocritic unnamedResult requires result names
	switch root := root.(type) {
	case *ssa.Global:
		return global, "package-level variable " + strconv.Quote(root.Name())
	case *ssa.FreeVar:
		// The handler is a function that holds a context, between fn and the declaration.
		declared := c.declaredIn(root)
		if within(c.scoped, declared) {
			break
		}
		for ; fn != nil && fn != declared; fn = fn.Parent() {
			if c.scoped[fn] {
				return captured, "variable " + strconv.Quote(root.Name()) + ", which is declared outside the handler"
			}
		}
	case *ssa.Parameter:
		// A method value that Fiber keeps as a handler binds a receiver that was there before the request.
		method := root.Parent()
		if c.handlers[method] && method.Params[0] == root {
			return captured, "the receiver of method value " + strconv.Quote(method.Name())
		}
	}
	return "", ""
}

// declaredIn returns the function that declares the variable behind free.
func (c *checker) declaredIn(free *ssa.FreeVar) *ssa.Function {
	for {
		outer, ok := c.binding(free).(*ssa.FreeVar)
		if !ok {
			return free.Parent().Parent()
		}
		free = outer
	}
}

// binding returns what the function around a literal binds to the literal's variable free.
func (c *checker) binding(free *ssa.FreeVar) ssa.Value {
	literal := free.Parent()
	return c.closures[literal].Bindings[slices.Index(literal.FreeVars, free)]
}

// within reports whether fn or a function around it is in set.
func within(set map[*ssa.Function]bool, fn *ssa.Function) bool {
	for ; fn != nil; fn = fn.Parent() {
		if set[fn] {
			return true
		}
	}
	return false
}

// spawn handles a value that a new goroutine uses. The statement at starts
// the goroutine, or calls a function that does.
func (c *checker) spawn(at ssa.CallInstruction, m mark) {
	if m != (mark{}) && !c.waits(at) {
		c.sink(at.Parent(), at.Pos(), goroutine, "used by a goroutine that is not waited for", m)
	}
}

// waits reports whether the handler can wait for what at starts: a deferred
// call waits, or a wait can run after at. A wait that can be reached is
// enough, because the analyzer reports only what it can prove. For a function
// literal within the handler, a wait after the place that makes it counts too.
func (c *checker) waits(at ssa.Instruction) bool {
	fn := at.Parent()
	for instr := range instructions(fn) {
		if deferral, ok := instr.(*ssa.Defer); ok {
			if callee := deferral.Common().StaticCallee(); isWait(deferral.Common()) || callee != nil && has(instructions(callee), joins) {
				return true
			}
		}
	}
	if has(after(at, never), joins) {
		return true
	}
	made := c.closures[fn]
	return made != nil && within(c.scoped, fn.Parent()) && c.waits(made)
}

func has(instrs iter.Seq[ssa.Instruction], match func(ssa.Instruction) bool) bool {
	for instr := range instrs {
		if match(instr) {
			return true
		}
	}
	return false
}

// joins reports whether instr blocks until another goroutine acts: a call of
// a Wait method, a receive, or a select that receives.
func joins(instr ssa.Instruction) bool {
	switch instr := instr.(type) {
	case *ssa.Call:
		return isWait(instr.Common())
	case *ssa.UnOp:
		return instr.Op == token.ARROW
	case *ssa.Select:
		receives := func(state *ssa.SelectState) bool { return state.Dir == types.RecvOnly }
		return instr.Blocking && slices.ContainsFunc(instr.States, receives)
	}
	return false
}

func isWait(common *ssa.CallCommon) bool {
	fn := calleeOf(common)
	return fn != nil && fn.Name() == "Wait"
}

// sink handles a value that reaches a place which outlives the handler. A
// request value is reported. A parameter goes into the summary of its function.
func (c *checker) sink(fn *ssa.Function, pos token.Pos, category, what string, m mark) {
	if within(c.abandoned, fn) {
		m.object = nil // the context stays valid, because the function abandons it
	}
	for fn.Parent() != nil {
		fn = fn.Parent()
	}
	if category == goroutine {
		c.summarize(fn, summary{Spawns: m.params})
	} else {
		c.summarize(fn, summary{Retains: m.params})
	}
	if !pos.IsValid() {
		pos = fn.Pos()
	}
	key := report{category: category, pos: pos}
	if m.data == nil && m.object == nil || !pos.IsValid() || c.reported[key] || c.ignored(pos) {
		return
	}
	c.reported[key] = true

	src, name, advice := m.data, "request data from ", "; copy it to keep it"
	if src == nil {
		src, name, advice = m.object, "", ""
	}
	name += src.name
	diagnostic := analysis.Diagnostic{Pos: pos, Category: category, Message: name + " escapes the handler: " + what}
	if src.pos.IsValid() {
		diagnostic.Related = []analysis.RelatedInformation{{Pos: src.pos, Message: name + " is only valid within the handler" + advice}}
	}
	c.found = append(c.found, diagnostic)
}

// flush hands the diagnostics to the driver in the order of the source.
func (c *checker) flush() {
	slices.SortStableFunc(c.found, func(a, b analysis.Diagnostic) int { return cmp.Compare(a.Pos, b.Pos) })
	for _, diagnostic := range c.found {
		c.pass.Report(diagnostic)
	}
}
