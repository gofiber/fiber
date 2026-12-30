package answer_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/answer"
)

func Test_Answer(t *testing.T) {
	t.Parallel()
	hijack := func(ctx *fasthttp.RequestCtx) { ctx.Hijack(func(net.Conn) {}) }
	hijackAfter := func(method string, status int) func(*fasthttp.RequestCtx) {
		return func(ctx *fasthttp.RequestCtx) {
			ctx.Request.Header.SetMethod(method)
			ctx.SetStatusCode(status)
			hijack(ctx)
		}
	}
	for _, tc := range []struct {
		run       func(*fasthttp.RequestCtx)
		name      string
		abandoned bool
		timedOut  bool
		dropped   bool
		noFinal   bool
		unsent    bool
	}{
		{name: "answered", run: func(*fasthttp.RequestCtx) {}},
		{name: "abandoned without a timeout", abandoned: true, run: func(*fasthttp.RequestCtx) {}},
		{name: "timed out", abandoned: true, timedOut: true, run: func(ctx *fasthttp.RequestCtx) { ctx.TimeoutError("late") }},
		{name: "dropped", dropped: true, noFinal: true, unsent: true, run: answer.MarkDropped},
		{name: "dropped by a timed-out handler", abandoned: true, timedOut: true, unsent: true, run: func(ctx *fasthttp.RequestCtx) {
			answer.MarkDropped(ctx)
			ctx.TimeoutError("late")
		}},
		// What the hijack handler writes is not in the response, so a hijack fasthttp answers first is unsent as well.
		{name: "hijacked after the response", unsent: true, run: hijack},
		{name: "hijacked with no response", noFinal: true, unsent: true, run: func(ctx *fasthttp.RequestCtx) {
			ctx.HijackSetNoResponse(true)
			hijack(ctx)
		}},
		{name: "hijacked after MarkHijack", noFinal: true, unsent: true, run: func(ctx *fasthttp.RequestCtx) {
			answer.MarkHijack(ctx)
			ctx.HijackSetNoResponse(false)
			hijack(ctx)
		}},
		{name: "MarkHijack without a hijack", run: answer.MarkHijack},
		{name: "hijacked by a timed-out handler", abandoned: true, timedOut: true, unsent: true, run: func(ctx *fasthttp.RequestCtx) {
			ctx.HijackSetNoResponse(true)
			hijack(ctx)
			ctx.TimeoutError("late")
		}},
		{name: "hijacked after a 101", noFinal: true, unsent: true, run: hijackAfter(fasthttp.MethodGet, fasthttp.StatusSwitchingProtocols)},
		{name: "CONNECT hijacked after a 200", noFinal: true, unsent: true, run: hijackAfter(fasthttp.MethodConnect, fasthttp.StatusOK)},
		{name: "CONNECT hijacked after a 407", unsent: true, run: hijackAfter(fasthttp.MethodConnect, fasthttp.StatusProxyAuthRequired)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := &fasthttp.RequestCtx{}
			before := answer.Before(ctx)
			tc.run(ctx)
			after := before.After(tc.abandoned)
			want := &ctx.Response
			if tc.timedOut {
				want = ctx.LastTimeoutErrorResponse()
			}
			require.Same(t, want, after.Response())
			require.Equal(t, tc.timedOut, after.TimedOut())
			require.Equal(t, tc.timedOut, after.Unfinished(), "no timeout.New is in front")
			require.Equal(t, tc.dropped, after.Dropped())
			require.Equal(t, tc.noFinal, after.NoFinal(ctx.Response.StatusCode()))
			require.Equal(t, tc.unsent, after.Unsent())
		})
	}
}

// Behind a timeout.New the response is finished once c.Next returned, unless a handler further back was given up on.
func Test_Result_BehindTimeout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		inner      func(*answer.Run)
		name       string
		unfinished bool
	}{
		{name: "handlers done", inner: func(*answer.Run) {}},
		{name: "given up on", inner: (*answer.Run).GiveUp, unfinished: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, inner := &fasthttp.RequestCtx{}, new(answer.Run)
			ctx.SetUserValue(answer.RunKey, new(answer.Run))
			before := answer.Before(ctx)
			tc.inner(inner)
			require.Equal(t, tc.unfinished, answer.RunOf(ctx).Inherit(inner))
			ctx.TimeoutError("late")
			after := before.After(true)
			require.True(t, after.TimedOut())
			require.Equal(t, tc.unfinished, after.Unfinished())
		})
	}
}

// Whether a handler was given up on can take a while to find out. The client may wait for the caller of GiveUpIf, so the
// middleware that asks does it, unless that started after the timeout.
func Test_Run_GiveUpIf(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		before, after bool // the timeout.New times out before or after the middleware started
		atOnce        bool
	}{
		"in time":                       {atOnce: true},
		"timed out behind a middleware": {after: true},
		"timed out in front of one":     {before: true, atOnce: true},
	} {
		for _, runs := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, runs %t", name, runs), func(t *testing.T) {
				t.Parallel()
				ctx, run, asked := &fasthttp.RequestCtx{}, new(answer.Run), 0
				ctx.SetUserValue(answer.RunKey, run)
				if tc.before {
					run.Leave()
				}
				before := answer.Before(ctx)
				if tc.after {
					run.Leave()
				}
				run.GiveUpIf(func() bool { asked++; return runs })
				require.Equal(t, tc.atOnce, asked == 1)
				if tc.after { // one that starts later does not find out for a handler that is not behind it
					require.False(t, answer.Before(ctx).After(false).Unfinished())
					require.Zero(t, asked)
				}
				require.Equal(t, runs, before.After(false).Unfinished())
				require.Equal(t, 1, asked)
			})
		}
	}
	(*answer.Run)(nil).GiveUpIf(func() bool { t.Error("nobody asks"); return true })
}

// A middleware that goes on after c.Next() may find a response that is not its to use. Its tests run answertest.Run,
// which fails unless it asks this package.
func Test_MiddlewaresAsk(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob(filepath.Join("..", "..", "middleware", "*", "*.go"))
	require.NoError(t, err)
	goesOn, tested := map[string]bool{}, map[string]bool{}
	for _, path := range files {
		src, err := os.ReadFile(path)
		require.NoError(t, err)
		pkg := filepath.Base(filepath.Dir(path))
		if strings.HasSuffix(path, "_test.go") {
			tested[pkg] = tested[pkg] || strings.Contains(string(src), "answertest.Run(")
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
		require.NoError(t, err)
		last := map[ast.Node]bool{} // the calls of c.Next() that nothing comes after
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				markReturned(n.Body, last)
			case *ast.FuncLit:
				markReturned(n.Body, last)
			case *ast.CallExpr:
				goesOn[pkg] = goesOn[pkg] || !last[n] && isNext(n)
			default:
			}
			return true
		})
	}
	require.NotEmpty(t, goesOn)
	for pkg, asks := range goesOn {
		require.True(t, !asks || tested[pkg], "middleware/%s goes on after c.Next(): have its tests call answertest.Run", pkg)
	}
}

// markReturned adds what the function with body returns to last, but not behind a defer, whose call comes after.
func markReturned(body *ast.BlockStmt, last map[ast.Node]bool) {
	deferred := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.DeferStmt:
			deferred = true
		case *ast.ReturnStmt:
			for _, result := range n.Results {
				last[result] = !deferred
			}
		default:
		}
		return true
	})
}

func isNext(call *ast.CallExpr) bool {
	fun, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || fun.Sel.Name != "Next" {
		return false
	}
	recv, ok := fun.X.(*ast.Ident)
	return ok && recv.Name == "c"
}
