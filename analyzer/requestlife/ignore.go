package requestlife

import (
	"bytes"
	"go/ast"
	"go/token"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ast/astutil"
)

// ignoreDirective starts a comment that silences the diagnostics of one
// analyzer. At the end of a line it covers that line. On a line of its own it
// covers the next line, and the statement that begins there:
//
//	//fiberlint:ignore requestlife: the worker is joined in Shutdown
const ignoreDirective = "//fiberlint:ignore "

// line is a line of a source file.
type line struct {
	file   string
	number int
}

// ignore is one ignore comment.
type ignore struct {
	pos  token.Pos
	used bool
}

// readIgnores collects the ignore comments of the package that name this
// analyzer. A comment without a reason is reported and silences nothing.
func (c *checker) readIgnores() {
	for _, file := range c.pass.Files {
		for _, group := range file.Comments {
			for _, comment := range group.List {
				rest, ok := strings.CutPrefix(comment.Text, ignoreDirective)
				name, reason, _ := strings.Cut(rest, ":")
				words := strings.Fields(name)
				if !ok || len(words) == 0 || words[0] != c.pass.Analyzer.Name {
					continue
				}
				if len(words) > 1 || strings.TrimSpace(reason) == "" {
					c.found = append(c.found, analysis.Diagnostic{
						Pos:     comment.Pos(),
						Message: "ignore comment needs a reason: " + ignoreDirective + c.pass.Analyzer.Name + ": <reason>",
					})
					continue
				}
				at := c.pass.Fset.Position(comment.Pos())
				if c.startsLine(comment) {
					at.Line++
				}
				c.ignores[line{file: at.Filename, number: at.Line}] = &ignore{pos: comment.Pos()}
			}
		}
	}
}

// startsLine reports whether nothing but space comes before comment on its line.
func (c *checker) startsLine(comment *ast.Comment) bool {
	file := c.pass.Fset.File(comment.Pos())
	source, err := c.pass.ReadFile(file.Name())
	if err != nil {
		return false
	}
	start := file.Offset(file.LineStart(file.Line(comment.Pos())))
	return len(bytes.TrimSpace(source[start:file.Offset(comment.Pos())])) == 0
}

// ignored reports whether an ignore comment covers pos: the line of pos, or
// the line on which the statement of pos begins.
func (c *checker) ignored(pos token.Pos) bool {
	for _, pos := range []token.Pos{pos, c.statement(pos)} {
		at := c.pass.Fset.Position(pos)
		if found, ok := c.ignores[line{file: at.Filename, number: at.Line}]; ok {
			found.used = true
			return true
		}
	}
	return false
}

// statement returns where the innermost statement around pos begins.
func (c *checker) statement(pos token.Pos) token.Pos {
	for _, file := range c.pass.Files {
		if pos < file.FileStart || file.FileEnd <= pos {
			continue
		}
		path, _ := astutil.PathEnclosingInterval(file, pos, pos)
		for _, node := range path {
			if stmt, ok := node.(ast.Stmt); ok {
				return stmt.Pos()
			}
		}
	}
	return pos
}

// reportIgnores reports the ignore comments that silence nothing, so that
// they do not outlive the code they were written for. With the immutable
// flag fewer values are request data, and a comment may be idle for that
// reason alone.
func (c *checker) reportIgnores() {
	if c.immutable {
		return
	}
	for _, found := range c.ignores {
		if !found.used {
			c.found = append(c.found, analysis.Diagnostic{Pos: found.pos, Message: "ignore comment silences no report"})
		}
	}
}
