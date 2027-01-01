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
	g.AddNode(&graph.Node{ID: target + "::Post", Kind: graph.KindType, Name: "Post", FilePath: target, Language: "ruby"})
	g.AddNode(&graph.Node{ID: target + "::Post.all", Kind: graph.KindMethod, Name: "all", FilePath: target, Language: "ruby", Meta: map[string]any{"receiver": "Post"}})
	g.AddNode(&graph.Node{ID: decoy + "::Post", Kind: graph.KindType, Name: "Post", FilePath: decoy, Language: "ruby", Meta: map[string]any{"ruby_nested_constant": true}})
	g.AddNode(&graph.Node{ID: decoy + "::Post.all", Kind: graph.KindMethod, Name: "all", FilePath: decoy, Language: "ruby", Meta: map[string]any{"receiver": "Post"}})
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
	require.NotNil(t, r.rubyRequiredReceiver(e, "all"), "a nested class of an exact import is not a rival")
	assert.Equal(t, target+"::Post.all", r.rubyRequiredReceiver(e, "all").ID)
	delete(r.reachableDirsByFile[caller], exactFileReachabilityPrefix+decoy)
	delete(r.reachableDirsByFile[caller], exactFileReachabilityPrefix+target)
	assert.Nil(t, r.rubyRequiredReceiver(e, "all"), "ordinary directory reachability does not activate the exact receiver rule")
}

func TestRubyRequiredReceiverAllowsReopenedTopLevelClass(t *testing.T) {
	g := graph.New()
	const caller = "test/cases/has_many_associations_test.rb"
	const model = "test/models/post.rb"
	const reopen = "test/models/comment.rb"
	const nested = "test/cases/eager_load_includes_full_sti_class_test.rb"
	for _, file := range []string{caller, model, reopen, nested} {
		seedFile(g, file, "ruby")
	}
	g.AddNode(&graph.Node{ID: model + "::Post", Kind: graph.KindType, Name: "Post", FilePath: model, Language: "ruby"})
	g.AddNode(&graph.Node{ID: reopen + "::Post", Kind: graph.KindType, Name: "Post", FilePath: reopen, Language: "ruby"})
	g.AddNode(&graph.Node{ID: nested + "::Post", Kind: graph.KindType, Name: "Post", FilePath: nested, Language: "ruby", Meta: map[string]any{"ruby_nested_constant": true}})
	g.AddEdge(&graph.Edge{From: caller, To: model, Kind: graph.EdgeImports, FilePath: caller, Meta: map[string]any{graph.RelativeFileLinkMeta: "../models/post.rb"}})
	g.AddEdge(&graph.Edge{From: caller, To: reopen, Kind: graph.EdgeImports, FilePath: caller, Meta: map[string]any{graph.RelativeFileLinkMeta: "../models/comment.rb"}})
	r := New(g)
	r.buildReachabilityIndex()
	r.reachableDirsByFile[caller][exactFileReachabilityPrefix+nested] = struct{}{}
	e := &graph.Edge{From: caller, FilePath: caller, Kind: graph.EdgeCalls, Meta: map[string]any{"recv_const": "Post"}}
	matched := r.rubyRequiredReceiver(e, "all")
	require.NotNil(t, matched)
	require.Equal(t, reopen+"::Post", matched.ID)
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
