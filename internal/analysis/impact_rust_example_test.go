package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// An example-only helper's impact is its own target: the example's main is
// a direct dependent, the library and an integration test that merely call
// the same name are not.
func TestAnalyzeImpactRustExampleTargetIsolation(t *testing.T) {
	reg := parser.NewRegistry()
	reg.Register(languages.NewRustExtractor())
	reg.Register(languages.NewTOMLExtractor())
	g := indexImpactFiles(t, reg, map[string]string{
		"Cargo.toml":       "[package]\nname = \"app\"\nversion = \"0.1.0\"\n",
		"src/lib.rs":       "pub fn start() {}\npub fn caller() { helper(); }",
		"examples/demo.rs": "use app::start;\nfn helper() {}\nfn main() { helper(); start(); }",
		"tests/check.rs":   "fn check() { helper(); }",
	})

	seed := "examples/demo.rs::helper"
	require.NotNil(t, g.GetNode(seed), "example helper must be indexed")

	result := AnalyzeImpact(g, []string{seed}, nil, nil)
	var direct []string
	for _, e := range result.ByDepth[1] {
		direct = append(direct, e.ID)
	}
	require.Contains(t, direct, "examples/demo.rs::main")
	require.NotContains(t, direct, "src/lib.rs::caller")
	require.NotContains(t, direct, "tests/check.rs::check")

	for depth, entries := range result.ByDepth {
		for _, e := range entries {
			require.NotEqual(t, "src/lib.rs", e.FilePath, "depth %d", depth)
			require.NotEqual(t, "tests/check.rs", e.FilePath, "depth %d", depth)
		}
	}
}
