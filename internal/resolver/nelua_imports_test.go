package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zzet/gortex/internal/graph"
)

func TestResolveNeluaRequires(t *testing.T) {
	g := graph.New()
	for _, file := range []string{"mod/tools/main.nelua", "mod/core/state.nelua", "mod/lib/math/init.nelua",
		"mod/tools/peer.nelua", "mod/core/widget/init.nelua", "mod/src/codec.nelua",
		"mod/a/widget.nelua", "mod/b/widget/init.nelua", "mod/lib/unique.nelua",
		"mod/lib/unique/init.nelua", "mod/tools/sub/thing.nelua", "mod/lib/shadow.nelua",
		"mod/shadow/init.nelua",
		"mod/a/ambiguous.nelua", "mod/b/ambiguous.nelua", "other/foreign.nelua", "other/src/codec.nelua"} {
		repo := "mod"
		if file[:4] != "mod/" {
			repo = "other"
		}
		g.AddNode(&graph.Node{Kind: graph.KindFile, ID: file, FilePath: file, Name: file, Language: "nelua", RepoPrefix: repo})
	}
	seedFile(g, "mod/core/state.lua", "lua")
	seedFile(g, "mod/luau_only.luau", "luau")
	const from = "mod/tools/main.nelua"
	wants := map[string]string{
		"core.state": "mod/core/state.nelua",
		".peer":      "mod/tools/peer.nelua", ".sub.thing": "mod/tools/sub/thing.nelua",
		"..core.state": "mod/core/state.nelua", "...other.foreign": "",
		".codec": "", "widget": "", "unique": "mod/lib/unique.nelua",
		"shadow":              "mod/shadow/init.nelua",
		"core/widget":         "mod/core/widget/init.nelua",
		"math":                "mod/lib/math/init.nelua",
		"./peer":              "mod/tools/peer.nelua",
		"../core/state.nelua": "mod/core/state.nelua",
		"codec":               "mod/src/codec.nelua",
		"foreign":             "", "ambiguous": "", "./codec": "", "../../other/foreign": "", "luau_only": "",
	}
	edges := make(map[string]*graph.Edge)
	for spec := range wants {
		e := &graph.Edge{From: from, To: "unresolved::import::" + spec, Kind: graph.EdgeImports, FilePath: from}
		assert.True(t, isNeluaRequire(e))
		g.AddEdge(e)
		edges[spec] = e
	}
	New(g).ResolveAll()
	for spec, want := range wants {
		if want == "" {
			want = "unresolved::import::" + spec
		} else {
			assert.Equal(t, graph.OriginASTResolved, edges[spec].Origin)
		}
		assert.Equal(t, want, edges[spec].To, spec)
	}
}
