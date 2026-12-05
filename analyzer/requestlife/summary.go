package requestlife

import (
	"fmt"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// summary says what a declared function does with request values, so that its
// callers need not read its body. Bit i stands for parameter i, and the
// receiver of a method is parameter 0.
//
// It is exported as a fact, which lets the callers in other packages use it.
type summary struct {
	Source  bool   // a result holds request data that the function reads itself
	Returns uint64 // the parameter may come back in a result
	Results uint64 // the results that Source and Returns are about
	Fills   uint64 // the memory behind the parameter receives request data
	Retains uint64 // the parameter is kept in a place that outlives the handler
	Spawns  uint64 // the parameter is used by a goroutine that the function does not wait for
}

// AFact marks summary as a fact.
func (*summary) AFact() {}

// String shows the parameters as bit sets, for the tests and for go vet -debug=f.
func (s *summary) String() string {
	return fmt.Sprintf("source:%t returns:%b results:%b fills:%b retains:%b spawns:%b", s.Source, s.Returns, s.Results, s.Fills, s.Retains, s.Spawns)
}

func (s summary) merge(other summary) summary {
	s.Source = s.Source || other.Source
	s.Returns |= other.Returns
	s.Results |= other.Results
	s.Fills |= other.Fills
	s.Retains |= other.Retains
	s.Spawns |= other.Spawns
	return s
}

// summaryOf returns the summary of fn, which may be declared in a package that
// this one imports.
func (c *checker) summaryOf(fn *types.Func) summary {
	s, ok := c.summaries[fn]
	if !ok && fn.Pkg() != c.pass.Pkg {
		c.pass.ImportObjectFact(fn, &s)
	}
	return s
}

// summarize adds what the checker has learned to the summary of fn, and looks
// at the callers of fn again when that is news. Function literals have no
// summary: a call of one is a call of an unknown function.
func (c *checker) summarize(fn *ssa.Function, learned summary) {
	decl, ok := fn.Object().(*types.Func)
	if !ok {
		return
	}
	old := c.summaries[decl]
	merged := old.merge(learned)
	if merged == old {
		return
	}
	c.summaries[decl] = merged
	for _, site := range c.sites[decl] {
		c.call(site)
	}
}

// apply uses the summary s of fn at a call of fn.
func (c *checker) apply(call ssa.CallInstruction, fn *types.Func, s summary) {
	if s == (summary{}) {
		return
	}
	src := whole(&origin{name: displayName(fn), pos: call.Pos()})
	if s.Source {
		c.result(call, s.Results, src)
	}
	for i, arg := range call.Common().Args {
		bit := uint64(1) << i
		if s.Fills&bit != 0 {
			c.put(arg, src, call, call.Pos(), "stored in")
		}
		m := c.markAt(arg, call)
		if s.Returns&bit != 0 {
			// The result may be the argument, or any part of it.
			c.result(call, s.Results, narrow(m, call.Common().Signature().Results()))
		}
		if s.Spawns&bit != 0 {
			c.spawn(call, m)
		}
		if s.Retains&bit != 0 {
			c.sink(call.Parent(), call.Pos(), retained, "kept by "+displayName(fn), m)
		}
	}
}

// exportSummaries makes the summaries of this package available to the
// packages that import it. The model describes Fiber and fasthttp for their
// callers, so those two export nothing.
func (c *checker) exportSummaries() {
	if path := c.pass.Pkg.Path(); path == fiberPath || path == fasthttpPath {
		return
	}
	for fn, s := range c.summaries {
		if fn.Exported() {
			c.pass.ExportObjectFact(fn, &s)
		}
	}
}
