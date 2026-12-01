package scip

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// TestEnrichFromIndexCountsEachCoveredNodeOnce pins what coverage counts.
//
// Coverage is the share of the graph's symbols the index accounts for, so it is
// counted in graph nodes. An index names more things than the graph has nodes
// for — a method and each of its parameters, or one file listed under two
// projects of a solution — and several of those definitions land on the same
// node. Counting definitions instead of nodes reported coverage above 100%.
func TestEnrichFromIndexCountsEachCoveredNodeOnce(t *testing.T) {
	p := NewProvider("scip-dotnet", nil, []string{"csharp"}, 120, zap.NewNop())

	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "M.cs::M.Foo", Kind: graph.KindMethod, Name: "Foo", FilePath: "M.cs", StartLine: 1, EndLine: 5, Language: "csharp"},
		{ID: "M.cs::M.Bar", Kind: graph.KindMethod, Name: "Bar", FilePath: "M.cs", StartLine: 7, EndLine: 9, Language: "csharp"},
	}, nil)

	foo := SCIPDocument{
		RelativePath: "M.cs",
		Occurrences: []SCIPOccurrence{
			{Range: []int32{0, 16, 0, 19}, Symbol: "scip-dotnet nuget . . M#Foo().", SymbolRoles: 1},
			{Range: []int32{0, 24, 0, 25}, Symbol: "scip-dotnet nuget . . M#Foo().(x)", SymbolRoles: 1},
			{Range: []int32{0, 31, 0, 32}, Symbol: "scip-dotnet nuget . . M#Foo().(y)", SymbolRoles: 1},
		},
	}
	// The same file reached through a second project of the solution.
	index := &SCIPIndex{Documents: []SCIPDocument{foo, foo}}

	result := p.enrichFromIndexScoped(g, index, "", "/tmp/repo")

	assert.Equal(t, 2, result.SymbolsTotal)
	assert.Equal(t, 1, result.SymbolsCovered, "six definitions that land on one node cover one node")
	assert.InDelta(t, 50.0, result.CoveragePercent, 0.001)
}
