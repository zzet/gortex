package scip

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// TestEnrichFromIndexIgnoresDocumentLocalSymbols pins the scope of SCIP local
// symbols. A symbol spelled "local <id>" names something inside one document
// only — a local variable, a lambda parameter — and indexers restart the
// numbering in every document. Two files that each have a "local 0" share
// nothing, so no edge may be drawn through that name, within a file or across
// files. Locals are not graph nodes either, so they have nothing to confirm.
func TestEnrichFromIndexIgnoresDocumentLocalSymbols(t *testing.T) {
	p := NewProvider("scip-dotnet", nil, []string{"csharp"}, 120, zap.NewNop())

	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "A.cs::A.Foo", Kind: graph.KindMethod, Name: "Foo", FilePath: "A.cs", StartLine: 1, EndLine: 5, Language: "csharp"},
		{ID: "B.cs::B.Bar", Kind: graph.KindMethod, Name: "Bar", FilePath: "B.cs", StartLine: 1, EndLine: 5, Language: "csharp"},
	}, nil)

	// Each file declares its own "local 0" on line 2 and reads it on line 3.
	localUse := []SCIPOccurrence{
		{Range: []int32{1, 8, 1, 9}, Symbol: "local 0", SymbolRoles: 1},
		{Range: []int32{2, 8, 2, 9}, Symbol: "local 0"},
	}
	index := &SCIPIndex{Documents: []SCIPDocument{
		{RelativePath: "A.cs", Occurrences: localUse},
		{RelativePath: "B.cs", Occurrences: localUse},
	}}

	result := p.enrichFromIndexScoped(g, index, "", "/tmp/repo")

	assert.Zero(t, result.EdgesAdded, "a document-local symbol must not produce an edge")
	assert.Zero(t, result.EdgesConfirmed)
	assert.Zero(t, result.SymbolsCovered, "a local is not a graph symbol and must not count as coverage")
	assert.Empty(t, g.GetOutEdges("A.cs::A.Foo"))
	assert.Empty(t, g.GetOutEdges("B.cs::B.Bar"))
}
