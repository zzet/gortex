package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestMakefileExtractorKeepsSameCallEightLinesApart(t *testing.T) {
	src := "all:\n\t$(MAKE) lib\n\techo 1\n\techo 2\n\techo 3\n\techo 4\n\techo 5\n\techo 6\n\techo 7\n\t$(MAKE) lib\n\nlib:\n\techo lib\n"
	result, err := NewMakefileExtractor().Extract("Makefile", []byte(src))
	require.NoError(t, err)

	var lines []int
	for _, e := range edgesOfKind(result.Edges, graph.EdgeCalls) {
		lines = append(lines, e.Line)
	}
	assert.Equal(t, []int{2, 10}, lines)
}
