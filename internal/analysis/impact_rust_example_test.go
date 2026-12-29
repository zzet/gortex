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
		"src/lib.rs":       "pub fn start() {}\npub fn caller() { helper(); Demo::run(); }",
		"examples/demo.rs": "use app::start;\nfn helper() {}\nstruct Demo;\nimpl Demo { fn run() {} }\nfn main() { helper(); Demo::run(); start(); }",
		"tests/check.rs":   "fn check() { helper(); Demo::run(); }",
	})

	// A bare helper may already be unresolved. The qualified call used
	// to select the only Demo::run in the repository across targets.
	for _, seed := range []string{"examples/demo.rs::helper", "examples/demo.rs::Demo.run"} {
		require.NotNil(t, g.GetNode(seed), seed)
		result := AnalyzeImpact(g, []string{seed}, nil, nil)
		var direct []string
		for _, e := range result.ByDepth[1] {
			direct = append(direct, e.ID)
		}
		require.ElementsMatch(t, []string{"examples/demo.rs::main"}, direct, seed)
		for depth, entries := range result.ByDepth {
			for _, e := range entries {
				require.NotEqual(t, "src/lib.rs", e.FilePath, "%s, depth %d", seed, depth)
				require.NotEqual(t, "tests/check.rs", e.FilePath, "%s, depth %d", seed, depth)
			}
		}
	}
}
