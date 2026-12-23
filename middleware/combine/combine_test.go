package combine_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/internal/handlergroup"
	"github.com/gofiber/fiber/v3/middleware/combine"
)

const (
	headerPass = "X-Pass" // names the methods of a rule that let the request through
	granted    = "granted"
)

// ctxKey is the key of a value in c.Context().
type ctxKey string

// write leaves the mark of name everywhere a handler can write to, except in its answer: in a header, a Local and the
// context. Each of them has an entry of its own for every name, and a "latest" entry that all names share.
func write(c fiber.Ctx, name string) {
	for _, key := range []string{name, "latest"} {
		c.Set("X-"+key, name)
		c.Locals(key, name)
		c.SetContext(context.WithValue(c.Context(), ctxKey(key), name))
	}
}

// written returns the name that wrote last, followed by all of names whose mark is on c. The header, the Locals and the
// context have to agree.
func written(tb testing.TB, c fiber.Ctx, names []string) []string {
	tb.Helper()
	var marks [3][]string
	for _, key := range append([]string{"latest"}, names...) {
		header := c.GetRespHeader("X-" + key)
		for i, value := range []any{header, c.Locals(key), c.Context().Value(ctxKey(key))} {
			if name, ok := value.(string); ok && name != "" {
				marks[i] = append(marks[i], name)
			}
		}
	}
	require.Equal(tb, marks[0], marks[1], "the Locals do not match the header")
	require.Equal(tb, marks[0], marks[2], "the context does not match the header")
	return marks[0]
}

// rule is a method or a group of rules. It builds the handler, and predicts what that handler does with a request.
type rule struct {
	group func(...fiber.Handler) fiber.Handler // nil for a method
	name  string
	rules []rule
}

func method(name string) rule { return rule{name: name} }

func anyOf(rules ...rule) rule { return rule{name: "any", group: combine.Any, rules: rules} }

func allOf(rules ...rule) rule { return rule{name: "all", group: combine.All, rules: rules} }

func (r rule) String() string {
	if r.group == nil {
		return r.name
	}
	names := make([]string, len(r.rules))
	for i, member := range r.rules {
		names[i] = member.String()
	}
	return r.name + "(" + strings.Join(names, ", ") + ")"
}

// methods returns the names of the methods of r.
func (r rule) methods() []string {
	if r.group == nil {
		return []string{r.name}
	}
	var names []string
	for _, member := range r.rules {
		names = append(names, member.methods()...)
	}
	return names
}

// handler builds r. A method adds its name to ran and leaves its mark on the request (see write). It passes if the
// request names it in headerPass, and answers with a 401 and its name otherwise.
func (r rule) handler(ran *[]string) fiber.Handler {
	if r.group != nil {
		members := make([]fiber.Handler, len(r.rules))
		for i, member := range r.rules {
			members[i] = member.handler(ran)
		}
		return r.group(members...)
	}
	return func(c fiber.Ctx) error {
		*ran = append(*ran, r.name)
		write(c, r.name)
		if strings.Contains(c.Get(headerPass), r.name) {
			return c.Next()
		}
		return c.Status(fiber.StatusUnauthorized).SendString(r.name)
	}
}

// outcome is what a rule does with a request.
type outcome struct {
	ran    []string // the methods that ran, in order
	kept   []string // the ones among them whose marks stay on the request
	passes bool
}

// expect works out the outcome of r for a request that names the methods in passing.
func (r rule) expect(passing []string) outcome {
	if r.group == nil {
		return outcome{ran: []string{r.name}, kept: []string{r.name}, passes: slices.Contains(passing, r.name)}
	}
	var out outcome
	for _, member := range r.rules {
		got := member.expect(passing)
		out.ran = append(out.ran, got.ran...)
		if r.name == "any" {
			out.kept = nil // the member before did not pass
		}
		out.kept = append(out.kept, got.kept...)
		out.passes = got.passes
		if got.passes == (r.name == "any") {
			break // any-of ends with the first that passes, all-of with the first that does not
		}
	}
	return out
}

// rules returns the groups to test: groups on their own, an all-of group in every position of an any-of group, the
// other way around, and groups that are nested three levels deep.
func rules() []rule {
	a, b, c, d := method("a"), method("b"), method("c"), method("d")
	return []rule{
		anyOf(a),
		allOf(a),
		anyOf(a, b),
		allOf(a, b),
		anyOf(a, b, c),
		allOf(a, b, c),
		anyOf(a, allOf(b, c)),
		anyOf(allOf(a, b), c),
		anyOf(allOf(a, b), allOf(c, d)),
		allOf(a, anyOf(b, c)),
		allOf(anyOf(a, b), c),
		allOf(anyOf(a, b), anyOf(c, d)),
		anyOf(a, allOf(b, anyOf(c, d))),
		anyOf(allOf(anyOf(a, b), c), d),
		allOf(a, anyOf(b, allOf(c, d))),
		allOf(anyOf(allOf(a, b), c), d),
	}
}

// combinations returns every subset of names.
func combinations(names []string) [][]string {
	subsets := [][]string{nil}
	for _, name := range names {
		for _, subset := range subsets {
			subsets = append(subsets, append(slices.Clone(subset), name))
		}
	}
	return subsets
}

// abandon is a middleware that keeps the context out of the pool, as one does for a goroutine that reads it later, and
// then goes on with the request.
func abandon(c fiber.Ctx) error {
	c.Abandon()
	return c.Next()
}

// Test_EveryCombination sends each rule a request for every combination of methods that pass. Among them is a check
// that fails in every position of a nested group. Nothing changes if a handler in front has abandoned the context.
func Test_EveryCombination(t *testing.T) {
	t.Parallel()
	for _, r := range rules() {
		for name, front := range map[string]fiber.Handler{"kept": pass, "abandoned": abandon} {
			t.Run(r.String()+"/"+name, func(t *testing.T) {
				t.Parallel()
				var ran, kept, seen []string
				names := append(r.methods(), "outer")
				app := fiber.New()
				app.Use(front, func(c fiber.Ctx) error {
					write(c, "outer")
					err := c.Next()
					kept = written(t, c, names)
					return err
				})
				app.Get("/", r.handler(&ran), func(c fiber.Ctx) error {
					require.Nil(t, seen, "the handler ran twice")
					seen = written(t, c, names)
					return c.SendString(granted)
				})

				for _, passing := range combinations(r.methods()) {
					ran, kept, seen = nil, nil, nil
					want := r.expect(passing)
					req := apptest.Req(fiber.MethodGet, "/", apptest.WithHeaderIf(headerPass, strings.Join(passing, ",")))

					wantKept := append([]string{want.kept[len(want.kept)-1]}, append(want.kept, "outer")...)

					if want.passes {
						apptest.ExpectBody(t, app, req, fiber.StatusOK, granted)
						require.Equal(t, wantKept, seen, "passing: %v", passing)
					} else {
						// The method that failed last answers.
						apptest.ExpectBody(t, app, req, fiber.StatusUnauthorized, want.ran[len(want.ran)-1])
						require.Nil(t, seen, "the handler ran, passing: %v", passing)
					}
					require.Equal(t, want.ran, ran, "passing: %v", passing)
					require.Equal(t, wantKept, kept, "passing: %v", passing)
				}
			})
		}
	}
}

func Test_Panics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		message  string
		handlers []fiber.Handler
	}{
		{name: "no handler", message: "needs at least one handler"},
		{name: "nil handler", handlers: []fiber.Handler{nil}, message: "handler 0 is nil"},
		{name: "nil among others", handlers: []fiber.Handler{pass, nil}, message: "handler 1 is nil"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.PanicsWithValue(t, "combine: Any "+tc.message, func() { combine.Any(tc.handlers...) })
			require.PanicsWithValue(t, "combine: All "+tc.message, func() { combine.All(tc.handlers...) })
		})
	}
}

// A caller may reuse the slice it passed, for example for another route's group, without changing the first group.
func Test_CopiesTheHandlers(t *testing.T) {
	t.Parallel()
	for name, group := range map[string]func(...fiber.Handler) fiber.Handler{"any": combine.Any, "all": combine.All} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			handlers := twice(refuse("check"))
			app := fiber.New()
			app.Get("/", group(handlers...), func(c fiber.Ctx) error { return c.SendString(granted) })
			handlers[0], handlers[1] = pass, pass

			apptest.ExpectBody(t, app, "/", fiber.StatusUnauthorized, "check")
		})
	}
}

// Test_Group asks groups for their handlers, as the openapi middleware does to document them.
func Test_Group(t *testing.T) {
	t.Parallel()
	for enough, group := range map[bool]func(...fiber.Handler) fiber.Handler{true: combine.Any, false: combine.All} {
		ran := 0
		handler := func(fiber.Ctx) error { ran++; return nil }
		var asked handlergroup.Group
		require.NoError(t, group(twice(handler)...)(&asked))
		require.Len(t, asked.Handlers, 2)
		require.Equal(t, enough, asked.Any)
		require.Zero(t, ran, "a group that is asked runs nothing")
	}
}
