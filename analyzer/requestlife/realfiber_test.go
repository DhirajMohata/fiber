//go:build !race

package requestlife

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/analysis"
	analysischecker "golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"
)

// Test_Analyzer_RealFiber runs the analyzer on a package built against the
// real Fiber module, so the getter tables and the names it matches are tested
// against Fiber itself and not only against the stubs. It builds SSA for every
// dependency, which takes several GB under -race, so it is left out of the
// race runs and the fiberlint CI job runs it without.
func Test_Analyzer_RealFiber(t *testing.T) {
	t.Parallel()
	pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadAllSyntax}, "./testdata/realfiber")
	require.NoError(t, err)
	require.Zero(t, packages.PrintErrors(pkgs))
	graph, err := analysischecker.Analyze([]*analysis.Analyzer{Analyzer}, pkgs, nil)
	require.NoError(t, err)
	var got []string
	for act := range graph.All() {
		if !act.IsRoot {
			continue
		}
		require.NoError(t, act.Err)
		for _, d := range act.Diagnostics {
			pos := act.Package.Fset.Position(d.Pos)
			got = append(got, fmt.Sprintf("%s:%d: %s", filepath.Base(pos.Filename), pos.Line, d.Message))
		}
	}
	require.ElementsMatch(t, []string{
		"realfiber.go:30: c.Params result outlives the request: stored in receiver h, which every request shares",
		"realfiber.go:36: c.Get result outlives the request: stored in package-level variable lastAgent",
		"realfiber.go:40: data bound by c.Bind().Query outlives the request: stored in package-level variable lastQuery",
		"realfiber.go:43: context c outlives the request: read by a goroutine that is never waited for",
		"realfiber.go:57: context c outlives the request: read by the RequestCtx.SetBodyStreamWriter callback, which runs after the handler returns",
		"realfiber.go:68: c.FormFile result outlives the request: stored in package-level variable lastFile",
		"realfiber.go:89: c.Get result outlives the request: stored in the app's State, which every request shares",
		"realfiber.go:90: c.Queries result outlives the request: stored in package-level variable lastQueries",
	}, got)
}
