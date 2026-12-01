package scip

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// TestSCIPGraphPathAlwaysPrefixesRepoRelativePaths pins how an index path
// becomes a graph path. A SCIP document's relative_path is relative to the
// root the indexer ran in, which is the repository root (the provider sets the
// indexer's working directory to it), so the graph path is always the repo
// prefix joined to it. A repository may hold a top-level folder with the
// repository's own name — a solution folder named after the product is the
// common case — and a path into that folder is still repository-relative: it
// must not be taken for one that already carries the prefix.
func TestSCIPGraphPathAlwaysPrefixesRepoRelativePaths(t *testing.T) {
	cases := []struct {
		name, prefix, relative, want string
	}{
		{"no prefix", "", "src/main.cs", "src/main.cs"},
		{"plain file", "Product", "src/main.cs", "Product/src/main.cs"},
		{"windows separators", "Product", `src\app\main.cs`, "Product/src/app/main.cs"},
		{"folder named after the repo", "Product", `Product\App\Program.cs`, "Product/Product/App/Program.cs"},
		{"file named after the repo", "Product", "Product", "Product/Product"},
		{"empty", "Product", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, scipGraphPath(tc.prefix, tc.relative))
		})
	}
}

// TestEnrichFromIndexMatchesFilesInAFolderNamedAfterTheRepo is the same rule
// seen from the import: a definition in <repo>/<repo>/… must find its node.
func TestEnrichFromIndexMatchesFilesInAFolderNamedAfterTheRepo(t *testing.T) {
	p := NewProvider("scip-dotnet", nil, []string{"csharp"}, 120, zap.NewNop())

	g := graph.New()
	g.AddBatch([]*graph.Node{{
		ID: "Product/Product/App/Program.cs::Program.Main", Kind: graph.KindMethod, Name: "Main",
		FilePath: "Product/Product/App/Program.cs", StartLine: 10, EndLine: 20, Language: "csharp", RepoPrefix: "Product",
	}}, nil)

	index := &SCIPIndex{Documents: []SCIPDocument{{
		RelativePath: `Product\App\Program.cs`,
		Occurrences: []SCIPOccurrence{
			{Range: []int32{9, 5, 9, 9}, Symbol: "scip-dotnet nuget . . App/Program#Main().", SymbolRoles: 1},
		},
	}}}

	result := p.enrichFromIndexScoped(g, index, "Product", "/tmp/Product")

	assert.Equal(t, 1, result.SymbolsCovered)
}
