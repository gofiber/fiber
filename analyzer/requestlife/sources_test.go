package requestlife

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// viewMarkers are the calls through which a method of the request context returns memory Fiber reuses: the
// unsafe conversion that Config.Immutable swaps, GetString, which copies only under Immutable, and the body.
var viewMarkers = []string{"app.toString(", "app.GetString(", "getBody()"}

// copiedViews are the methods that go through a view marker yet return memory of their own.
var copiedViews = map[string]string{
	"BaseURL": "converts a buffer it allocates for the call",
}

// Test_SourceMethods keeps sourceMethods in step with Fiber: every exported method of DefaultReq or DefaultCtx
// that returns text through a view marker is a source or a listed copy, and every source is a method.
func Test_SourceMethods(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	methods := make(map[string]bool)
	views := make(map[string]bool)
	for _, path := range []string{"../../req.go", "../../ctx.go"} {
		file, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || !fn.Name.IsExported() || fn.Body == nil || !onContext(fn) {
				continue
			}
			methods[fn.Name.Name] = true
			var body strings.Builder
			require.NoError(t, printer.Fprint(&body, fset, fn.Body))
			if returnsText(fn) && slices.ContainsFunc(viewMarkers, func(m string) bool { return strings.Contains(body.String(), m) }) {
				views[fn.Name.Name] = true
			}
		}
	}
	for _, m := range slices.Sorted(maps.Keys(views)) {
		_, copied := copiedViews[m]
		require.True(t, sourceMethods[m] || copied, "%s returns a view of the request: add it to sourceMethods or to copiedViews", m)
	}
	for m := range copiedViews {
		require.True(t, views[m], "%s no longer goes through a view marker: drop it from copiedViews", m)
	}
	for m := range sourceMethods {
		require.True(t, methods[m], "%s is not a method of DefaultReq or DefaultCtx: drop it from sourceMethods", m)
	}
}

func onContext(fn *ast.FuncDecl) bool {
	star, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	recv, ok := star.X.(*ast.Ident)
	return ok && (recv.Name == "DefaultReq" || recv.Name == "DefaultCtx")
}

// returnsText reports whether one of the results of fn is a string, a byte slice, or a slice or map of them.
func returnsText(fn *ast.FuncDecl) bool {
	if fn.Type.Results == nil {
		return false
	}
	for _, result := range fn.Type.Results.List {
		if text := exprText(result.Type); strings.Contains(text, "string") || strings.Contains(text, "[]byte") {
			return true
		}
	}
	return false
}

func exprText(expr ast.Expr) string {
	var b strings.Builder
	if err := printer.Fprint(&b, token.NewFileSet(), expr); err != nil {
		return ""
	}
	return b.String()
}
