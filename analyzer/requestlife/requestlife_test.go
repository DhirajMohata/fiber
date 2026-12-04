package requestlife

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/analysis/analysistest"
)

func Test_Analyzer(t *testing.T) {
	t.Parallel()
	analysistest.Run(t, analysistest.TestData(), Analyzer, "leaks", "safe", "helpers")
}

func Test_Analyzer_Immutable(t *testing.T) {
	t.Parallel()
	a := newAnalyzer(maxWork)
	require.NoError(t, a.Flags.Set("immutable", "true"))
	analysistest.Run(t, analysistest.TestData(), a, "immutable")
}

func Test_Analyzer_TooLarge(t *testing.T) {
	t.Parallel()
	analysistest.Run(t, analysistest.TestData(), newAnalyzer(0), "toolarge")
}

// Test_Related checks the related information of each diagnostic, which
// points at the source of the data that escapes.
func Test_Related(t *testing.T) {
	t.Parallel()
	got := map[int]string{}
	for _, res := range analysistest.Run(t, analysistest.TestData(), Analyzer, "related") {
		for _, d := range res.Diagnostics {
			require.Len(t, d.Related, 1, d.Message)
			src := res.Pass.Fset.Position(d.Related[0].Pos)
			got[res.Pass.Fset.Position(d.Pos).Line] = fmt.Sprintf("%s:%d:%d: %s", filepath.Base(src.Filename), src.Line, src.Column, d.Related[0].Message)
		}
	}
	require.Equal(t, map[int]string{
		19: "related.go:19:10: c.Get returns memory Fiber reuses after the handler",
		23: "related.go:22:27: c is reused for another request once the handler returns",
		27: "related.go:27:10: c.Bind().Query binds strings that point into the request",
		30: "related.go:30:10: helpers.Agent returns request data",
		34: "related.go:33:23: c is reused for another request once the handler returns",
		38: "helpers.go:29:22: helpers.Controller.Show stores data from its context in its receiver",
	}, got)
}
