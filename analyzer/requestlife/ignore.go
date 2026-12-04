package requestlife

import (
	"strings"

	"golang.org/x/tools/go/analysis"
)

// ignoreDirective starts a comment that silences the escapes reported on its line and the line below it:
//
//	//fiberlint:ignore requestlife: the goroutine is joined before the handler returns
//
// The reason after the colon is required, as it is for the conventions:ignore markers of the test suite.
const ignoreDirective = "//fiberlint:ignore "

// collectIgnores returns, for each file, the lines of the markers that silence this analyzer. It reports a
// marker that gives no reason, which then silences nothing.
func collectIgnores(pass *analysis.Pass) map[string]map[int]bool {
	ignored := make(map[string]map[int]bool)
	for _, file := range pass.Files {
		for _, group := range file.Comments {
			for _, comment := range group.List {
				rest, ok := strings.CutPrefix(comment.Text, ignoreDirective)
				if !ok {
					continue
				}
				rest = strings.TrimSpace(rest)
				head, _, _ := strings.Cut(rest, " ")
				target, reason, hasColon := strings.Cut(head, ":")
				if target != name {
					continue // a marker for another analyzer
				}
				reason += strings.TrimPrefix(rest, head)
				if !hasColon || strings.TrimSpace(reason) == "" {
					pass.Reportf(comment.Pos(), "fiberlint:ignore %s needs a reason: write //fiberlint:ignore %s: "+
						"<why the value does not outlive the request>", name, name)
					continue
				}
				pos := pass.Fset.Position(comment.Pos())
				if ignored[pos.Filename] == nil {
					ignored[pos.Filename] = make(map[int]bool)
				}
				ignored[pos.Filename][pos.Line] = true
			}
		}
	}
	return ignored
}
