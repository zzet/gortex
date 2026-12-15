package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// Exercise the path used by the daemon, including repository prefixes,
// SQLite persistence, cross-file resolution and a subsequent file save.
func TestIndexNelua(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "core"), 0o755))
	writeFile(t, filepath.Join(dir, "core", "state.nelua"), "global function state_init() end\n")
	host := filepath.Join(dir, "host.nelua")
	writeFile(t, host, "require 'core.state'\nglobal function gu_init() state_init() end\n")

	reg := parser.NewRegistry()
	reg.Register(languages.NewNeluaExtractor())
	g := newFTSStore(t)
	cfg := config.Default().Index
	cfg.Workers = 2
	idx := New(g, reg, cfg, zap.NewNop())
	idx.SetRepoPrefix("app")
	result, err := idx.Index(dir)
	require.NoError(t, err)
	require.Equal(t, 2, result.FileCount)

	expectEdge := func(from string, kind graph.EdgeKind, to string) {
		t.Helper()
		var targets []string
		for _, edge := range g.GetOutEdges("app/" + from) {
			if edge.Kind == kind {
				targets = append(targets, edge.To)
			}
		}
		require.Contains(t, targets, "app/"+to, "%s from %s", kind, from)
	}
	expectEdge("host.nelua", graph.EdgeImports, "core/state.nelua")
	expectEdge("host.nelua::gu_init", graph.EdgeCalls, "core/state.nelua::state_init")

	// A saved, escaped relative require must retain both the import and the call.
	writeFile(t, host, "require '.core\\x2estate'\nglobal function gu_reload() state_init() end\n")
	require.NoError(t, idx.IndexFile(host))
	require.Nil(t, g.GetNode("app/host.nelua::gu_init"))
	expectEdge("host.nelua", graph.EdgeImports, "core/state.nelua")
	expectEdge("host.nelua::gu_reload", graph.EdgeCalls, "core/state.nelua::state_init")
}
