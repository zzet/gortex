package goanalysis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestGoPackageVarSameLineSemanticOwnership(t *testing.T) {
	const src = `package fn

func target() int { return 1 }

var firstCall = target(); func afterCall() {}
func beforeCall() {}; var secondCall = target()
var firstVal = target; func afterVal() {}
func beforeVal() {}; var secondVal = target
`
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/pkgvar")
	writeFile(t, root, "sample.go", src)

	const file = "sample.go"
	targetID := file + "::target"
	neighbors := []string{
		file + "::afterCall",
		file + "::beforeCall",
		file + "::afterVal",
		file + "::beforeVal",
	}

	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: file, Kind: graph.KindFile, Name: "sample.go", FilePath: file, Language: "go"},
		{ID: targetID, Kind: graph.KindFunction, Name: "target", FilePath: file, StartLine: 3, EndLine: 3, Language: "go"},
		{ID: file + "::afterCall", Kind: graph.KindFunction, Name: "afterCall", FilePath: file, StartLine: 5, EndLine: 5, Language: "go"},
		{ID: file + "::beforeCall", Kind: graph.KindFunction, Name: "beforeCall", FilePath: file, StartLine: 6, EndLine: 6, Language: "go"},
		{ID: file + "::afterVal", Kind: graph.KindFunction, Name: "afterVal", FilePath: file, StartLine: 7, EndLine: 7, Language: "go"},
		{ID: file + "::beforeVal", Kind: graph.KindFunction, Name: "beforeVal", FilePath: file, StartLine: 8, EndLine: 8, Language: "go"},
	}, nil)

	_, err := newTestProvider(t).Enrich(g, root)
	require.NoError(t, err)

	callLines := map[int]bool{}
	readLines := map[int]bool{}
	for _, e := range g.GetOutEdges(file) {
		if e.To != targetID {
			continue
		}
		switch e.Kind {
		case graph.EdgeCalls:
			assert.Equal(t, graph.OriginLSPResolved, e.Origin, "line %d call origin", e.Line)
			callLines[e.Line] = true
		case graph.EdgeReads:
			assert.Equal(t, graph.OriginLSPResolved, e.Origin, "line %d read origin", e.Line)
			readLines[e.Line] = true
		}
	}
	assert.Equal(t, map[int]bool{5: true, 6: true}, callLines, "file owns same-line initializer calls")
	assert.Equal(t, map[int]bool{7: true, 8: true}, readLines, "file owns same-line function-value reads")

	for _, neighbor := range neighbors {
		for _, e := range g.GetOutEdges(neighbor) {
			assert.NotEqual(t, targetID, e.To, "neighbor %s must not own edge %+v to target", neighbor, e)
		}
	}
}
