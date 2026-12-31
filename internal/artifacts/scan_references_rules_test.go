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
	// A short ordinary word in bare backticks is not evidence enough on its
	// own (see TestScanSymbolRefs_ShortBacktickedNameNeedsEvidence).
	require.Empty(t, scanRulesRefs(t, g, "read `from` the queue"),
		"backticks alone must not link a short ordinary word")
	require.Equal(t, []string{"a.go::from"}, scanRulesRefs(t, g, "Escrow.from moves funds"))
	require.Equal(t, []string{"a.go::from"}, scanRulesRefs(t, g, "dispatch from() now"))
	require.Equal(t, []string{"a.go::from"}, scanRulesRefs(t, g, "read `from` in a.go"))
}

// TestScanSymbolRefs_ShortBacktickedNameNeedsEvidence covers a document
// discussing a C option field named `value` while the only `value` symbol in
// the index is an unrelated Perl method: bare backticks must not link them,
// but qualification, a call, the owner type, or the declaring file does.
func TestScanSymbolRefs_ShortBacktickedNameNeedsEvidence(t *testing.T) {
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "perl/FromCPAN/Error.pm::Error.value", Kind: graph.KindMethod, Name: "value",
			QualName: "Error.value", FilePath: "perl/FromCPAN/Error.pm"},
		{ID: "parse.go::parser", Kind: graph.KindFunction, Name: "parser", FilePath: "parse.go"},
	}, nil)

	const perlValue = "perl/FromCPAN/Error.pm::Error.value"

	require.Empty(t, scanRulesRefs(t, g,
		"For subcommands the option field `value` selects the parse behaviour"),
		"a short backticked ordinary word must not link without evidence tying it to the candidate")

	require.Equal(t, []string{perlValue}, scanRulesRefs(t, g,
		"Error.value returns the configured option"),
		"a qualified Type.name mention is evidence")
	require.Equal(t, []string{perlValue}, scanRulesRefs(t, g,
		"call value() for the configured option"),
		"a call mention is evidence")
	require.Equal(t, []string{perlValue}, scanRulesRefs(t, g,
		"the `Error` type stores its `value` field"),
		"naming the owner type is evidence")
	require.Equal(t, []string{perlValue}, scanRulesRefs(t, g,
		"`value` is defined in perl/FromCPAN/Error.pm"),
		"naming the declaring file is evidence")

	// A longer backticked ordinary word is distinctive enough to link its
	// sole candidate on backticks alone.
	require.Equal(t, []string{"parse.go::parser"}, scanRulesRefs(t, g,
		"the `parser` reads the options"))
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
