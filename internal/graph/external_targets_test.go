package graph

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A layer base may only expose Reader; it must still return every external
// import target, without treating external calls as importers.
func TestExternalImportTargetsReaderFallback(t *testing.T) {
	g := New()
	g.AddBatch(nil, []*Edge{
		{From: "a", To: "external::foo.rb", Kind: EdgeImports, Line: 1},
		{From: "b", To: "external::foo.rb", Kind: EdgeImports, Line: 2},
		{From: "c", To: "external::bar", Kind: EdgeReExports, Line: 3},
		{From: "a", To: "external::call", Kind: EdgeCalls, Line: 4},
		{From: "b", To: "local.rb", Kind: EdgeImports, Line: 5},
	})
	reader := struct{ Reader }{g}
	require.ElementsMatch(t, []string{"external::foo.rb", "external::bar"}, ExternalImportTargets(reader))
}
