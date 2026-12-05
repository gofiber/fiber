package requestlife

import (
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	driver "golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"
)

func Test_Analyzer(t *testing.T) {
	t.Parallel()
	results := analysistest.Run(t, analysistest.TestData(), Analyzer,
		"./basic", "./copies", "./precision", "./closures", "./lifetime", "./goroutines", "./model", "./summary/...", "./ignore")

	// analysistest does not look at the related information, which names the source.
	sources := 0
	for _, result := range results {
		for _, diagnostic := range result.Diagnostics {
			if diagnostic.Category == "" {
				continue // a remark about an ignore comment has no source
			}
			require.Len(t, diagnostic.Related, 1, diagnostic.Message)
			related := diagnostic.Related[0]
			at := result.Pass.Fset.Position(related.Pos)
			source, err := os.ReadFile(at.Filename)
			require.NoError(t, err)
			name, _, found := strings.Cut(related.Message, " is only valid within the handler")
			require.True(t, found, related.Message)
			name = name[strings.LastIndex(name, ".")+1:]
			require.Contains(t, strings.Split(string(source), "\n")[at.Line-1], name, "%s: the related position does not show %s", at, name)
			sources++
		}
	}
	require.Positive(t, sources)
}

func Test_Analyzer_Immutable(t *testing.T) {
	t.Parallel()
	analyzer := newAnalyzer()
	require.NoError(t, analyzer.Flags.Set("immutable", "true"))
	analysistest.Run(t, analysistest.TestData(), analyzer, "./immutable")
}

func Test_StandardLibrary(t *testing.T) {
	t.Parallel()
	pass := func(path string, module *analysis.Module) *analysis.Pass {
		return &analysis.Pass{Pkg: types.NewPackage(path, "p"), Module: module}
	}
	require.True(t, standardLibrary(pass("strings", nil)))
	require.True(t, standardLibrary(pass("net/http", &analysis.Module{})))
	// A driver that knows no modules still has the import path.
	require.False(t, standardLibrary(pass("example.com/app/handlers", nil)))
	require.False(t, standardLibrary(pass("handlers", &analysis.Module{Path: "handlers"})))
}

// Test_Analyzer_Fiber runs the analyzer on Fiber itself, which has to follow
// the rule that it asks of its users.
func Test_Analyzer_Fiber(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("loads every package of the module")
	}
	pkgs, err := packages.Load(&packages.Config{
		Mode: packages.LoadAllSyntax | packages.NeedModule,
		Dir:  filepath.Join("..", ".."),
	}, "./...")
	require.NoError(t, err)
	require.Zero(t, packages.PrintErrors(pkgs))

	graph, err := driver.Analyze([]*analysis.Analyzer{Analyzer}, pkgs, nil)
	require.NoError(t, err)
	var reports []string
	facts := 0
	for action := range graph.All() {
		require.NoError(t, action.Err)
		facts += len(action.AllObjectFacts())
		for _, diagnostic := range action.Diagnostics {
			reports = append(reports, action.Package.Fset.Position(diagnostic.Pos).String()+": "+diagnostic.Message)
		}
	}
	require.Empty(t, reports)
	require.Positive(t, facts, "the analyzer has read no package")
}
