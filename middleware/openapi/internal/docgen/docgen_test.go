package docgen

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3/middleware/openapi/internal/docgen/fixture"

	"github.com/stretchr/testify/require"
)

const fixturePath = "github.com/gofiber/fiber/v3/middleware/openapi/internal/docgen/fixture"

// runtimeKey is the name the middleware looks documentation up by: the runtime name of fn without type arguments
// and without the -fm suffix of a method value.
func runtimeKey(t *testing.T, fn any) string {
	t.Helper()
	name := runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name()
	if open := strings.IndexByte(name, '['); open >= 0 {
		name = name[:open] + name[strings.LastIndexByte(name, ']')+1:]
	}
	return strings.TrimSuffix(name, "-fm")
}

func parseFixture(t *testing.T) *Package {
	t.Helper()
	pkg, err := Parse("fixture", fixturePath, []string{"fixture.go"})
	require.NoError(t, err)
	return pkg
}

func Test_Docgen_KeysAreTheRuntimeNames(t *testing.T) {
	t.Parallel()
	keys := map[string]bool{}
	for _, doc := range parseFixture(t).Docs {
		keys[doc.Key] = true
	}
	server := &fixture.Server{}
	for name, fn := range map[string]any{
		"function":                       fixture.ListPets,
		"pointer-receiver method value":  server.CreatePet,
		"value-receiver method value":    fixture.Server{}.Health,
		"value method through a pointer": server.Health,
		"method expression":              (*fixture.Server).CreatePet,
		"generic function":               fixture.Generic[int],
		"typed handler":                  fixture.AddPet,
	} {
		require.True(t, keys[runtimeKey(t, fn)], "%s: %s is not among %v", name, runtimeKey(t, fn), keys)
	}
	require.Len(t, keys, 6, "an undocumented handler and a documented non-handler are left out")
}

func Test_Docgen_ReadsTheDocComment(t *testing.T) {
	t.Parallel()
	docs := map[string]Doc{}
	for _, doc := range parseFixture(t).Docs {
		docs[strings.TrimPrefix(doc.Key, fixturePath+".")] = doc
	}
	require.Equal(t, Doc{
		Key:         fixturePath + ".ListPets",
		Summary:     "Returns every pet in the shop",
		Description: "The list is sorted by name and holds:\n\n  - cats\n  - dogs",
		Tags:        []string{"pets", "shop"},
	}, docs["ListPets"])
	require.Equal(t, Doc{
		Key:         fixturePath + ".GetPet",
		Summary:     "Returns one pet",
		Description: "It answers 404 for an unknown ID.\n\nDeprecated: list the pets with ListPets instead.",
		OperationID: "fetchPet",
		Deprecated:  true,
	}, docs["GetPet"])
	require.Equal(t, "Adds a pet to the shop", docs["(*Server).CreatePet"].Summary)
}

func Test_Docgen_RenderMatchesTheCommittedFile(t *testing.T) {
	t.Parallel()
	want, err := Render(parseFixture(t), "openapidoc")
	require.NoError(t, err)
	have, err := os.ReadFile(filepath.Join("fixture", "openapi_docs_gen.go"))
	require.NoError(t, err)
	require.Equal(t, string(want), string(have), "run go generate ./middleware/openapi/...")
	empty, err := Render(&Package{Name: "x"}, "openapidoc")
	require.NoError(t, err)
	require.Nil(t, empty)
}

// writePackage writes a package of one file to a new directory and returns the directory.
// mainFile is the one file writePackage writes.
var mainFile = []string{"main.go"}

func writePackage(t *testing.T, source string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(source), 0o600))
	return dir
}

func Test_Docgen_Packages(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		source string
		want   []string
	}{
		"command": {want: []string{"main.handle"}, source: `package main

import "github.com/gofiber/fiber/v3"

// handle answers.
func handle(c fiber.Ctx) error { return nil }

func main() {}
`},
		"renamed import": {want: []string{"example.com/app.Handle", "example.com/app.Typed"}, source: `package app

import f "github.com/gofiber/fiber/v3"

// Handle answers.
func Handle(c f.Ctx) error { return nil }

// Typed answers.
func Typed(c f.Ctx, req *int) (*int, error) { return nil, nil }

// NotCtx takes something else.
func NotCtx(c int) error { return nil }

// NoError returns nothing.
func NoError(c f.Ctx) {}

// NotPointers is typed without pointers.
func NotPointers(c f.Ctx, req int) (int, error) { return 0, nil }

// ThreeParams takes too much.
func ThreeParams(c f.Ctx, a, b *int) (*int, error) { return nil, nil }

// Lit is no declaration with a body.
var Lit = func(c f.Ctx) error { return nil }
`},
		"no fiber": {source: `package app

// Handle answers.
func Handle(c any) error { return nil }
`},
		"blank import": {source: `package app

import _ "github.com/gofiber/fiber/v3"

// Handle answers.
func Handle(c any) error { return nil }
`},
		"generic receiver": {want: []string{"example.com/app.(*Box).Handle", "example.com/app.Pair.Handle"}, source: `package app

import "github.com/gofiber/fiber/v3"

type Box[T any] struct{}

type Pair[K, V any] struct{}

// Handle answers.
func (b *Box[T]) Handle(c fiber.Ctx) error { return nil }

// Handle answers.
func (p Pair[K, V]) Handle(c fiber.Ctx) error { return nil }
`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pkg, err := Parse(writePackage(t, tc.source), "example.com/app", mainFile)
			require.NoError(t, err)
			var keys []string
			for _, doc := range pkg.Docs {
				keys = append(keys, doc.Key)
			}
			require.Equal(t, tc.want, keys)
		})
	}
}

func Test_Docgen_Errors(t *testing.T) {
	t.Parallel()
	_, err := Parse(writePackage(t, `package app

import "github.com/gofiber/fiber/v3"

// Handle answers.
//
//openapi:summery Typo
func Handle(c fiber.Ctx) error { return nil }
`), "example.com/app", mainFile)
	require.ErrorIs(t, err, errUnknownDirective)
	require.ErrorContains(t, err, "//openapi:summery")

	_, err = Parse(writePackage(t, "package app\nfunc {"), "example.com/app", mainFile)
	require.Error(t, err)
	_, err = Parse(filepath.Join(t.TempDir(), "missing"), "example.com/app", mainFile)
	require.ErrorContains(t, err, "docgen: open")

	mixed := writePackage(t, "package app\n")
	require.NoError(t, os.WriteFile(filepath.Join(mixed, "other.go"), []byte("package other\n"), 0o600))
	_, err = Parse(mixed, "example.com/app", []string{"main.go", "other.go"})
	require.ErrorContains(t, err, "docgen: found packages app and other")

	empty, err := Parse(t.TempDir(), "example.com/app", nil)
	require.NoError(t, err)
	require.Empty(t, empty.Docs)
}

func Test_Docgen_RuntimePrefix(t *testing.T) {
	t.Parallel()
	require.Equal(t, "example.com/app/users", runtimePrefix("example.com/app/users"))
	require.Equal(t, "example.com/my%2epkg", runtimePrefix("example.com/my.pkg"), "a dot in the last element is escaped")
	require.Equal(t, "gopkg.in/yaml%2ev3", runtimePrefix("gopkg.in/yaml.v3"))
	require.Equal(t, "a%25b/c%22d%20e", runtimePrefix(`a%b/c"d e`))
}

func Test_Docgen_Sentences(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ text, name, summary, rest string }{
		{text: "ListUsers lists users.", name: "ListUsers", summary: "Lists users"},
		{text: "Lists users. Sorted by name.", name: "ListUsers", summary: "Lists users", rest: " Sorted by name."},
		{text: "listUsers lists\nevery user.\n\nMore.", name: "listUsers", summary: "Lists every user", rest: "More."},
		{text: "No period here\n\nNext.", name: "x", summary: "No period here", rest: "Next."},
		{text: "", name: "x"},
		{text: "version 1.2 is the current one", name: "x", summary: "Version 1.2 is the current one"},
	} {
		sentence, rest := firstSentence(tc.text)
		require.Equal(t, tc.summary, withoutName(sentence, tc.name), tc.text)
		require.Equal(t, tc.rest, rest, tc.text)
	}
}

func Test_Docgen_DescriptionMarkdownWorksOutsideGodoc(t *testing.T) {
	t.Parallel()
	pkg, err := Parse(writePackage(t, `package app

import "github.com/gofiber/fiber/v3"

// Handle answers.
//
// # Details
//
// It serves a [net/http.Handler] and a [fiber.Ctx].
func Handle(c fiber.Ctx) error { return nil }
`), "example.com/app", mainFile)
	require.NoError(t, err)
	require.Len(t, pkg.Docs, 1)
	description := pkg.Docs[0].Description
	require.NotContains(t, description, "{#", "no godoc heading anchor")
	require.Contains(t, description, "Details")
	require.Contains(t, description, "(https://pkg.go.dev/net/http#Handler)")
}
