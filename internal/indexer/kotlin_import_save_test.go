//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// An edit of the imports alone relinks the calls below them, also on the path
// of the watcher, which can carry the links of unchanged references.
func TestKotlinImportEditRelinksCalls(t *testing.T) {
	files := map[string]string{
		"context/Start.kt": "package lib.context\n\nfun start(a: Int) {}\n",
		"lazy/Start.kt":    "package lib.lazy\n\nfun start(a: Long) {}\n",
		"app/Start.kt":     "package app\n\nfun start(a: Int) {}\n",
	}
	main := func(imports string) string {
		return "package app\n\n" + imports + "\nfun main() {\n    start(1)\n}\n"
	}
	const context, lazy = "import lib.context.start\n", "import lib.lazy.start\n"
	for _, tc := range []struct{ name, before, after, from, to string }{
		{"added", "", context, "app/Start.kt::start", "context/Start.kt::start"},
		{"added on the same line", "\n", context, "app/Start.kt::start", "context/Start.kt::start"},
		{"switched", context, lazy, "context/Start.kt::start", "lazy/Start.kt::start"},
		{"removed", context, "\n", "context/Start.kt::start", "app/Start.kt::start"},
		{"second one added", context, context + lazy, "context/Start.kt::start", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			builderWriteTree(t, root, files)
			file := filepath.Join(root, "app", "Main.kt")
			writeFileMk(t, file, main(tc.before))
			index := func() (*graph.Graph, *Indexer) {
				g := graph.New()
				cfg := config.Default().Index
				cfg.Workers = 1
				reg := builderRegistry()
				reg.Register(languages.NewKotlinExtractor())
				idx := New(g, reg, cfg, zap.NewNop())
				idx.SetRepoPrefix(builderRepoPrefix)
				_, err := idx.Index(root)
				require.NoError(t, err)
				return g, idx
			}
			call := func(g *graph.Graph) string {
				for _, to := range callTargets(g, builderRepoPrefix+"/app/Main.kt::main") {
					if graph.IsUnresolvedTarget(to) {
						return ""
					}
					return to[len(builderRepoPrefix)+1:]
				}
				return "no call"
			}
			g, idx := index()
			require.Equal(t, tc.from, call(g))
			bumpMtime(t, file, main(tc.after))
			_, err := idx.IncrementalReindexPaths(root, []string{file})
			require.NoError(t, err)
			require.Equal(t, tc.to, call(g))
			fresh, _ := index()
			require.Equal(t, callRows(fresh), callRows(g))
		})
	}
}
