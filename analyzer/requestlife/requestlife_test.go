package requestlife

import (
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
	a := newAnalyzer()
	require.NoError(t, a.Flags.Set("immutable", "true"))
	analysistest.Run(t, analysistest.TestData(), a, "immutable")
}
