package requestlife_test

import (
	"os"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3/analyzer/requestlife"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/analysis/analysistest"
)

// The fixtures are a module whose go.mod replaces Fiber with this checkout, so they are type-checked against
// the real API rather than a stub of it.
func Test_Analyzer(t *testing.T) {
	t.Parallel()
	for _, pkg := range []string{"escapes", "silent", "timeout", "crossfunc/...", "suppress"} {
		t.Run(pkg, func(t *testing.T) {
			t.Parallel()
			analysistest.Run(t, analysistest.TestData(), requestlife.Analyzer, "fixtures/"+pkg)
		})
	}
}

// Every escape names its source in the message and points at it in the related information: the span is the
// call that read the data, or the parameter the request context entered through.
func Test_Analyzer_RelatedSource(t *testing.T) {
	t.Parallel()
	results := analysistest.Run(t, analysistest.TestData(), requestlife.Analyzer, "fixtures/escapes")
	require.Len(t, results, 1)
	fset := results[0].Action.Package.Fset
	diagnostics := results[0].Action.Diagnostics
	require.NotEmpty(t, diagnostics)
	for _, d := range diagnostics {
		require.NotEmpty(t, d.Related, d.Message)
		related := d.Related[0]
		file := fset.File(related.Pos)
		require.NotNil(t, file, d.Message)
		src, err := os.ReadFile(file.Name())
		require.NoError(t, err)
		span := string(src[file.Offset(related.Pos):file.Offset(related.End)])
		if what, ok := strings.CutPrefix(d.Message, "request data from "); ok {
			call, _, _ := strings.Cut(what, " escapes")
			require.Equal(t, "request data obtained here", related.Message)
			require.True(t, strings.HasPrefix(span, call+"("), "%s: related span %q", d.Message, span)
			continue
		}
		param, ok := strings.CutPrefix(d.Message, "the request context ")
		require.True(t, ok, d.Message)
		param, _, _ = strings.Cut(param, " ")
		require.Equal(t, "the request context enters the handler here", related.Message)
		require.Equal(t, param, span, d.Message)
	}
}
