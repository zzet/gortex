package indexer

import (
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
func TestIndexImba(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "profile.imba"), "export def validProfiles(value)\n\treturn value\n")
	writeFile(t, filepath.Join(dir, "profile.js"), "// Generated from native Imba; edit profile.imba.\nexport function validProfiles(value) { return value }\n")
	viewer := filepath.Join(dir, "viewer.imba")
	writeFile(t, viewer, "import {validProfiles} from './profile.js'\ndef render(value)\n\treturn validProfiles(value)\n")

	reg := parser.NewRegistry()
	reg.Register(languages.NewImbaExtractor())
	reg.Register(languages.NewJavaScriptExtractor())
	g := newFTSStore(t)
	cfg := config.Default().Index
	cfg.Workers = 2
	idx := New(g, reg, cfg, zap.NewNop())
	idx.SetRepoPrefix("app")
	result, err := idx.Index(dir)
	require.NoError(t, err)
	require.Equal(t, 3, result.FileCount)
	bundle := g.GetNode("app/profile.js")
	require.NotNil(t, bundle)
	require.Equal(t, "imba", bundle.Meta["generated_by"])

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
	expectEdge("viewer.imba", graph.EdgeImports, "profile.imba")
	expectEdge("viewer.imba::render", graph.EdgeCalls, "profile.imba::validProfiles")

	writeFile(t, viewer, "import {validProfiles} from './profile.js'\ndef refresh(value)\n\treturn validProfiles(value)\n")
	require.NoError(t, idx.IndexFile(viewer))
	require.Nil(t, g.GetNode("app/viewer.imba::render"))
	expectEdge("viewer.imba::refresh", graph.EdgeCalls, "profile.imba::validProfiles")
}
