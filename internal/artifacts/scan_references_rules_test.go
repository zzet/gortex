package artifacts

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func scanRulesFixture() *graph.Graph {
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "a.go::from", Kind: graph.KindFunction, Name: "from", FilePath: "a.go"},
		{ID: "a.go::each", Kind: graph.KindFunction, Name: "each", FilePath: "a.go"},
		{ID: "a.go::state", Kind: graph.KindType, Name: "state", FilePath: "a.go"},
		{ID: "a.go::contract", Kind: graph.KindType, Name: "contract", FilePath: "a.go"},
		{ID: "money.go::transferFrom", Kind: graph.KindFunction, Name: "transferFrom", FilePath: "money.go"},
		{ID: "pkg/a.go::Process", Kind: graph.KindFunction, Name: "Process", FilePath: "pkg/a.go"},
		{ID: "pkg/b.go::Worker.Process", Kind: graph.KindMethod, Name: "Process", QualName: "Worker.Process", FilePath: "pkg/b.go"},
	}, nil)
	return g
}

func scanRulesRefs(t *testing.T, g graph.Store, text string) []string {
	t.Helper()
	return ScanSymbolRefs([]byte(text), SymbolNameIndex(g, ""))
}

func TestScanSymbolRefs_OrdinaryLowercaseWordsDoNotLink(t *testing.T) {
	g := scanRulesFixture()
	require.Empty(t, scanRulesRefs(t, g, "from each state the contract applies"),
		"plain lowercase prose words must not mint references")
}

func TestScanSymbolRefs_LowercaseCountsWhenMarkedAsCode(t *testing.T) {
	g := scanRulesFixture()
	require.Equal(t, []string{"a.go::from"}, scanRulesRefs(t, g, "read `from` the queue"))
	require.Equal(t, []string{"a.go::from"}, scanRulesRefs(t, g, "Escrow.from moves funds"))
	require.Equal(t, []string{"a.go::from"}, scanRulesRefs(t, g, "dispatch from() now"))
}

func TestScanSymbolRefs_CamelCaseCountsAsPlainToken(t *testing.T) {
	g := scanRulesFixture()
	require.Equal(t, []string{"money.go::transferFrom"}, scanRulesRefs(t, g, "call transferFrom(order)"))
	require.Equal(t, []string{"money.go::transferFrom"}, scanRulesRefs(t, g, "transferFrom moves funds"))
}

func TestScanSymbolRefs_SharedNameNeedsOwnerOrFile(t *testing.T) {
	g := scanRulesFixture()
	require.Empty(t, scanRulesRefs(t, g, "Process validates inventory before charging"),
		"a name shared by several symbols must not link without owner or file context")
	require.Equal(t, []string{"pkg/b.go::Worker.Process"},
		scanRulesRefs(t, g, "Worker.Process validates inventory before charging"))
	require.Equal(t, []string{"pkg/a.go::Process"},
		scanRulesRefs(t, g, "Process validates inventory (see pkg/a.go)"))
}
