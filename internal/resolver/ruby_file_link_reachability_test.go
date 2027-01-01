package resolver

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestRubyRelativeFileLinkReachability(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite", "delta"} {
		t.Run(backend, func(t *testing.T) {
			var g graph.Store = graph.New()
			if backend != "memory" {
				store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "links.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { _ = store.Close() })
				g = store
			}
			const caller = "repo/lib/bin" // a shebang Ruby file, no extension
			relative := "repo/dep/helper.rb"
			ordinary := "repo/ordinary/pkg.rb"
			mixed := "repo/mixed/shared.rb"
			for _, file := range []string{caller, relative, ordinary, mixed} {
				g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, Name: file, FilePath: file, Language: "ruby", RepoPrefix: "repo"})
			}
			link := func(target string, line int, metadata map[string]any) *graph.Edge {
				return &graph.Edge{Kind: graph.EdgeImports, From: caller, To: target, Line: line, FilePath: caller, Meta: metadata}
			}
			g.AddBatch(nil, []*graph.Edge{
				link(relative, 1, map[string]any{graph.RelativeFileLinkMeta: "../dep/helper.rb"}),
				link(ordinary, 2, nil),
				link(mixed, 3, map[string]any{graph.RelativeFileLinkMeta: "../mixed/shared.rb"}),
				link(mixed, 4, nil),
			})
			if backend == "delta" {
				g = graph.NewDeltaWriter(g, nil)
			}
			r := New(g)
			want := map[string]struct{}{"repo/lib": {}, "repo/ordinary": {}, "repo/mixed": {}, exactFileReachabilityPrefix + relative: {}}
			r.buildReachabilityIndex()
			assert.Equal(t, want, r.reachableDirsByFile[caller], "full reachability")
			r.clearReachabilityIndex()
			pending := []*graph.Edge{{Kind: graph.EdgeCalls, From: caller, FilePath: caller, To: "unresolved::Work"}}
			cache := map[string]map[string]struct{}{}
			adj := map[string][]string{}
			for range 2 {
				complete, _ := r.buildReachabilityIndexForPendingCached(pending, nil, cache, adj)
				require.True(t, complete)
				assert.Equal(t, want, r.reachableDirsByFile[caller], "pending reachability")
			}
			assert.Equal(t, want, r.buildImportClosure()[caller], "full guard")
			assert.Equal(t, want, r.buildImportClosureForCallerFiles([]string{caller})[caller], "scoped guard")
			targets := map[string]bool{}
			for _, e := range g.GetOutEdges(caller) {
				if e.Kind == graph.EdgeImports {
					targets[e.To] = true
				}
			}
			assert.Equal(t, map[string]bool{relative: true, ordinary: true, mixed: true}, targets, "exact file navigation remains visible")
		})
	}
}

// The caller's language has already been read while scoping the pending page.
type rubyLinkReadCounter struct {
	*graph.Graph
	reads int
}

func (g *rubyLinkReadCounter) GetNodesByIDs(ids []string) map[string]*graph.Node {
	g.reads++
	return g.Graph.GetNodesByIDs(ids)
}

func TestFileLinkReachabilityReusesNonRubyCallerLanguage(t *testing.T) {
	g := &rubyLinkReadCounter{Graph: graph.New()}
	r := New(g)
	projected := map[string][]string{"repo/main.go": {"repo/dep/thing.go"}}
	sources := map[string]*graph.Node{"main": {ID: "main", FilePath: "repo/main.go", Language: "go"}}
	r.filterFileLinkReachability(projected, sources)
	assert.Equal(t, 0, g.reads)
	assert.Equal(t, []string{"repo/dep/thing.go"}, projected["repo/main.go"])
}

func TestRubyRequiredReceiverUsesOnlyExactImportedClass(t *testing.T) {
	g := graph.New()
	const caller = "test/cases/example_test.rb"
	const target = "test/models/post.rb"
	const decoy = "test/cases/decoy.rb"
	for _, file := range []string{caller, target, decoy} {
		seedFile(g, file, "ruby")
	}
	for _, file := range []string{target, decoy} {
		g.AddNode(&graph.Node{ID: file + "::Post", Kind: graph.KindType, Name: "Post", FilePath: file, Language: "ruby"})
		g.AddNode(&graph.Node{ID: file + "::Post.all", Kind: graph.KindMethod, Name: "all", FilePath: file, Language: "ruby", Meta: map[string]any{"receiver": "Post"}})
	}
	g.AddEdge(&graph.Edge{From: caller, To: target, Kind: graph.EdgeImports, FilePath: caller, Meta: map[string]any{graph.RelativeFileLinkMeta: "../models/post.rb"}})
	r := New(g)
	r.buildReachabilityIndex()
	e := &graph.Edge{From: caller, FilePath: caller, Kind: graph.EdgeCalls, Meta: map[string]any{"recv_const": "Post"}}
	matched := r.rubyRequiredReceiver(e, "all")
	require.NotNil(t, matched)
	require.Equal(t, target+"::Post.all", matched.ID)
	// An inherited method still refers to the imported receiver class.
	matched = r.rubyRequiredReceiver(e, "inherited")
	require.NotNil(t, matched)
	require.Equal(t, target+"::Post", matched.ID)
	e.Meta["recv_const_qualified"] = true
	assert.Nil(t, r.rubyRequiredReceiver(e, "all"), "a qualified receiver is not proved by a bare name")
	delete(e.Meta, "recv_const_qualified")
	r.reachableDirsByFile[caller][exactFileReachabilityPrefix+decoy] = struct{}{}
	assert.Nil(t, r.rubyRequiredReceiver(e, "all"), "two exact imports declaring the same class remain ambiguous")
	delete(r.reachableDirsByFile[caller], exactFileReachabilityPrefix+decoy)
	delete(r.reachableDirsByFile[caller], exactFileReachabilityPrefix+target)
	assert.Nil(t, r.rubyRequiredReceiver(e, "all"), "ordinary directory reachability does not activate the exact receiver rule")
}

func TestOrdinaryRubyLoadPathEvidence(t *testing.T) {
	g := graph.New()
	const caller = "test/cases/example.rb"
	const model = "test/models/post.rb"
	seedFile(g, caller, "ruby")
	seedFile(g, model, "ruby")
	r := New(g)
	e := &graph.Edge{From: caller, FilePath: caller, Kind: graph.EdgeImports, Meta: map[string]any{graph.RubyRequirePathMeta: "models/post.rb"}}
	assert.Equal(t, exactFileReachabilityPrefix+model, r.ordinaryRubyFileReachability(e, caller))
	seedFile(g, "models/post.rb", "ruby")
	assert.Empty(t, r.ordinaryRubyFileReachability(e, caller), "two ancestor load roots are ambiguous")
	e.Meta[graph.RubyRequirePathMeta] = "../models/post.rb"
	assert.Empty(t, r.ordinaryRubyFileReachability(e, caller))
	e.Meta[graph.RubyRequirePathMeta] = "post.rb"
	assert.Empty(t, r.ordinaryRubyFileReachability(e, caller))
}
