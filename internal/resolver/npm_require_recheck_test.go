package resolver

import (
	"context"
	"errors"
	"iter"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// The whole-graph require re-check hydrates only calls into the repositories
// its scope names, reports completion, and with no scope checks every JS/TS
// cross-repo call. A cancelled re-check is never reported complete.
func TestNpmRequireRecheckScopesHydration(t *testing.T) {
	build := func() graph.Store {
		g := graph.New()
		node := func(id, file, repo string, kind graph.NodeKind) *graph.Node {
			return &graph.Node{ID: id, Kind: kind, Name: id, FilePath: file, Language: "typescript", RepoPrefix: repo, WorkspaceID: "shared"}
		}
		nodes := []*graph.Node{
			node("app/main.ts", "app/main.ts", "app", graph.KindFile),
			node("app/main.ts::run", "app/main.ts", "app", graph.KindFunction),
			node("prov/index.ts::work", "prov/index.ts", "prov", graph.KindFunction),
			node("lib/util.ts::helper", "lib/util.ts", "lib", graph.KindFunction),
		}
		var edges []*graph.Edge
		add := func(to string, line int, origin string, meta map[string]any) {
			call := &graph.Edge{From: "app/main.ts::run", To: to, Kind: graph.EdgeCalls, FilePath: "app/main.ts", Line: line, CrossRepo: true, Origin: origin, Meta: meta}
			x := *call
			x.Kind = graph.EdgeCrossRepoCalls
			edges = append(edges, call, &x)
		}
		add("prov/index.ts::work", 1, graph.OriginASTResolved, map[string]any{
			graph.JSLexicalBindingMeta: graph.JSLexicalRequire, graph.JSLexicalRequireSpecMeta: "p", NpmImportSpecifierMeta: "p",
		})
		for line := 10; line < 20; line++ {
			add("lib/util.ts::helper", line, "", nil) // ES-import cross-repo calls
		}
		g.AddBatch(nodes, edges)
		return g
	}
	run := func(ctx context.Context, recheck NpmRequireRecheck) (*cancelAfterPagesStore, error) {
		wrapped := &cancelAfterPagesStore{Store: build()}
		cr := NewCrossRepo(wrapped)
		cr.SetNpmPackageLookup(func(string) map[string]NpmPackageTarget { return nil })
		cr.SetNpmRequireRecheck(recheck)
		memo := &npmImportMemo{probes: map[npmProbeKey]*graph.Node{}, nodes: map[string]*graph.Node{}}
		_, err := cr.restubStaleTrackedNpmRequireCallsAll(ctx, memo)
		return wrapped, err
	}

	completed := 0
	scoped, err := run(context.Background(), func() ([]string, func()) {
		return []string{"prov"}, func() { completed++ }
	})
	require.NoError(t, err)
	require.Equal(t, 1, scoped.sitesHydrated, "only the call into the package provider is hydrated")
	require.Equal(t, 1, completed)

	full, err := run(context.Background(), func() ([]string, func()) {
		return nil, func() { completed++ }
	})
	require.NoError(t, err)
	require.Equal(t, 1, full.sitesHydrated, "an unscoped re-check skips unstamped ES-import cross-repo calls and hydrates only ast/lsp-resolved candidates")
	require.Equal(t, 2, completed)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = run(cancelled, func() ([]string, func()) { return nil, func() { completed++ } })
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 2, completed, "a cancelled re-check is not complete")
}

type failingCheckedRecheckStore struct {
	graph.Store
	seqErr   error
	candErr  error
	seqCalls int
}

func (s *failingCheckedRecheckStore) EdgesLightSeqErr(ctx context.Context, kinds ...graph.EdgeKind) (iter.Seq[*graph.Edge], func() error) {
	s.seqCalls++
	if s.seqErr != nil {
		return func(func(*graph.Edge) bool) {}, func() error { return s.seqErr }
	}
	if checked, ok := s.Store.(graph.CheckedLightEdgeSequencer); ok {
		return checked.EdgesLightSeqErr(ctx, kinds...)
	}
	return graph.EdgesLightSeq(s.Store, kinds...), func() error { return nil }
}

func (s *failingCheckedRecheckStore) GetEdgeCandidatesErr(ctx context.Context, endpoints []graph.EdgeEndpoint, sites []graph.EdgeSite) (graph.EdgeCandidateSet, error) {
	if s.candErr != nil {
		return graph.EdgeCandidateSet{}, s.candErr
	}
	if checked, ok := s.Store.(graph.CheckedEdgeCandidateLookup); ok {
		return checked.GetEdgeCandidatesErr(ctx, endpoints, sites)
	}
	return s.GetEdgeCandidates(endpoints, sites), nil
}

func TestNpmRequireRecheckSkipsPlainESCrossRepoCalls(t *testing.T) {
	g := graph.New()
	nodes := []*graph.Node{
		{ID: "app/main.ts", Kind: graph.KindFile, Name: "main.ts", FilePath: "app/main.ts", Language: "typescript", RepoPrefix: "app", WorkspaceID: "shared"},
		{ID: "app/main.ts::run", Kind: graph.KindFunction, Name: "run", FilePath: "app/main.ts", Language: "typescript", RepoPrefix: "app", WorkspaceID: "shared"},
		{ID: "prov/index.ts::work", Kind: graph.KindFunction, Name: "work", FilePath: "prov/index.ts", Language: "typescript", RepoPrefix: "prov", WorkspaceID: "shared"},
		{ID: "lib/util.ts::helper", Kind: graph.KindFunction, Name: "helper", FilePath: "lib/util.ts", Language: "typescript", RepoPrefix: "lib", WorkspaceID: "shared"},
	}
	var edges []*graph.Edge
	for line := 1; line <= 25; line++ {
		call := &graph.Edge{From: "app/main.ts::run", To: "prov/index.ts::work", Kind: graph.EdgeCalls, FilePath: "app/main.ts", Line: line, CrossRepo: true}
		x := *call
		x.Kind = graph.EdgeCrossRepoCalls
		edges = append(edges, call, &x)
	}
	g.AddBatch(nodes, edges)

	// 1. Plain ES-import cross-repo calls (Origin == "") incur zero hydrations.
	wrapped := &cancelAfterPagesStore{Store: g}
	cr := NewCrossRepo(wrapped)
	cr.SetNpmPackageLookup(func(string) map[string]NpmPackageTarget { return nil })
	doneCalls := 0
	cr.SetNpmRequireRecheck(func() ([]string, func()) { return nil, func() { doneCalls++ } })
	memo := &npmImportMemo{probes: map[npmProbeKey]*graph.Node{}, nodes: map[string]*graph.Node{}}
	mutated, err := cr.restubStaleTrackedNpmRequireCallsAll(t.Context(), memo)
	require.NoError(t, err)
	require.False(t, mutated)
	require.Zero(t, wrapped.sitesHydrated, "unstamped ES-import cross-repo calls must not be hydrated")
	require.Equal(t, 1, doneCalls)

	// 2. Empty non-nil targetRepos skips EdgesLightSeq completely and still marks done.
	counted := &failingCheckedRecheckStore{Store: g}
	cr2 := NewCrossRepo(counted)
	cr2.SetNpmPackageLookup(func(string) map[string]NpmPackageTarget { return nil })
	cr2.SetNpmRequireRecheck(func() ([]string, func()) { return []string{}, func() { doneCalls++ } })
	mutated, err = cr2.restubStaleTrackedNpmRequireCallsAll(t.Context(), memo)
	require.NoError(t, err)
	require.False(t, mutated)
	require.Zero(t, counted.seqCalls, "empty targetRepos must short-circuit before scanning EdgeCrossRepoCalls")
	require.Equal(t, 2, doneCalls)
}

func TestNpmRequireRecheckReadErrorDoesNotMarkDone(t *testing.T) {
	seed := func(store graph.Store) {
		call := &graph.Edge{
			From: "app/main.ts::run", To: "prov/index.ts::work", Kind: graph.EdgeCalls,
			FilePath: "app/main.ts", Line: 1, CrossRepo: true, Origin: graph.OriginASTResolved,
			Meta: map[string]any{
				graph.JSLexicalBindingMeta:     graph.JSLexicalRequire,
				graph.JSLexicalRequireSpecMeta: "p",
				NpmImportSpecifierMeta:         "p",
			},
		}
		x := *call
		x.Kind = graph.EdgeCrossRepoCalls
		store.AddBatch([]*graph.Node{
			{ID: "app/main.ts::run", Kind: graph.KindFunction, Name: "run", FilePath: "app/main.ts", Language: "typescript", RepoPrefix: "app"},
			{ID: "prov/index.ts::work", Kind: graph.KindFunction, Name: "work", FilePath: "prov/index.ts", Language: "typescript", RepoPrefix: "prov"},
		}, []*graph.Edge{call, &x})
	}

	t.Run("EdgesLightSeqErr failure logs debug and never marks done", func(t *testing.T) {
		g := graph.New()
		seed(g)
		boom := errors.New("seq read failed")
		core, logs := observer.New(zap.DebugLevel)
		cr := NewCrossRepo(&failingCheckedRecheckStore{Store: g, seqErr: boom})
		cr.SetLogger(zap.New(core))
		cr.SetNpmPackageLookup(func(string) map[string]NpmPackageTarget { return nil })
		doneCalls := 0
		cr.SetNpmRequireRecheck(func() ([]string, func()) { return nil, func() { doneCalls++ } })
		memo := &npmImportMemo{probes: map[npmProbeKey]*graph.Node{}, nodes: map[string]*graph.Node{}}
		mutated, err := cr.restubStaleTrackedNpmRequireCallsAll(t.Context(), memo)
		require.NoError(t, err)
		require.False(t, mutated)
		require.Zero(t, doneCalls)
		require.NotEmpty(t, logs.All())
	})

	t.Run("GetEdgeCandidatesErr failure with nil logger never panics or marks done", func(t *testing.T) {
		g := graph.New()
		seed(g)
		boom := errors.New("cand read failed")
		cr := NewCrossRepo(&failingCheckedRecheckStore{Store: g, candErr: boom})
		cr.SetLogger(nil)
		cr.SetNpmPackageLookup(func(string) map[string]NpmPackageTarget { return nil })
		doneCalls := 0
		cr.SetNpmRequireRecheck(func() ([]string, func()) { return nil, func() { doneCalls++ } })
		memo := &npmImportMemo{probes: map[npmProbeKey]*graph.Node{}, nodes: map[string]*graph.Node{}}
		mutated, err := cr.restubStaleTrackedNpmRequireCallsAll(t.Context(), memo)
		require.NoError(t, err)
		require.False(t, mutated)
		require.Zero(t, doneCalls)
	})

	t.Run("SQLite BindAnalysisPages cancelled scan never marks done", func(t *testing.T) {
		sq, err := store_sqlite.Open(filepath.Join(t.TempDir(), "recheck-paged.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = sq.Close() })
		seed(sq)
		paged := sq.BindAnalysisPages()
		cr := NewCrossRepo(paged)
		cr.SetNpmPackageLookup(func(string) map[string]NpmPackageTarget { return nil })
		doneCalls := 0
		cr.SetNpmRequireRecheck(func() ([]string, func()) { return nil, func() { doneCalls++ } })
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		memo := &npmImportMemo{probes: map[npmProbeKey]*graph.Node{}, nodes: map[string]*graph.Node{}}
		mutated, err := cr.restubStaleTrackedNpmRequireCallsAll(ctx, memo)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, mutated)
		require.Zero(t, doneCalls)
	})
}

type npmBatchWarmCountingStore struct {
	graph.Store
	mu                 sync.Mutex
	pointGetNodeIDs    []string
	pointGetOutEdgeIDs []string
	batchGetNodeCalls  int
	batchGetOutCalls   int
}

func (s *npmBatchWarmCountingStore) GetNode(id string) *graph.Node {
	s.mu.Lock()
	s.pointGetNodeIDs = append(s.pointGetNodeIDs, id)
	s.mu.Unlock()
	return s.Store.GetNode(id)
}

func (s *npmBatchWarmCountingStore) GetNodesByIDs(ids []string) map[string]*graph.Node {
	s.mu.Lock()
	s.batchGetNodeCalls++
	s.mu.Unlock()
	return s.Store.GetNodesByIDs(ids)
}

func (s *npmBatchWarmCountingStore) GetOutEdges(id string) []*graph.Edge {
	s.mu.Lock()
	s.pointGetOutEdgeIDs = append(s.pointGetOutEdgeIDs, id)
	s.mu.Unlock()
	return s.Store.GetOutEdges(id)
}

func (s *npmBatchWarmCountingStore) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.mu.Lock()
	s.batchGetOutCalls++
	s.mu.Unlock()
	return s.Store.GetOutEdgesByNodeIDs(ids)
}

func (s *npmBatchWarmCountingStore) resetCounts() {
	s.mu.Lock()
	s.pointGetNodeIDs = nil
	s.pointGetOutEdgeIDs = nil
	s.batchGetNodeCalls = 0
	s.batchGetOutCalls = 0
	s.mu.Unlock()
}

func (s *npmBatchWarmCountingStore) snapshot() (pointNodes, pointOutEdges []string, batchNodes, batchOut int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.pointGetNodeIDs...), append([]string(nil), s.pointGetOutEdgeIDs...), s.batchGetNodeCalls, s.batchGetOutCalls
}

func TestTrackedNpmBatchWarmZeroPointReads(t *testing.T) {
	openStore := func(t *testing.T, backend string) graph.Store {
		t.Helper()
		if backend == "sqlite" {
			sq, err := store_sqlite.Open(filepath.Join(t.TempDir(), "warm.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sq.Close()) })
			return sq
		}
		return graph.New()
	}

	t.Run("cold and steady-state EdgeImports with extensionless Entries", func(t *testing.T) {
		for _, backend := range []string{"memory", "sqlite"} {
			t.Run(backend, func(t *testing.T) {
				base := openStore(t, backend)
				base.AddBatch([]*graph.Node{
					{ID: "app/main.ts", Kind: graph.KindFile, Name: "main.ts", FilePath: "app/main.ts", Language: "typescript", RepoPrefix: "app", WorkspaceID: "ws"},
					{ID: "prov/index.js", Kind: graph.KindFile, Name: "index.js", FilePath: "prov/index.js", Language: "javascript", RepoPrefix: "prov", WorkspaceID: "ws"},
					{ID: "prov/index.js::f", Kind: graph.KindFunction, Name: "f", FilePath: "prov/index.js", Language: "javascript", RepoPrefix: "prov", WorkspaceID: "ws", Meta: map[string]any{"visibility": "public"}},
					{ID: "other/index.ts", Kind: graph.KindFile, Name: "index.ts", FilePath: "other/index.ts", Language: "typescript", RepoPrefix: "other", WorkspaceID: "foreign"},
					{ID: "other/index.ts::f", Kind: graph.KindFunction, Name: "f", FilePath: "other/index.ts", Language: "typescript", RepoPrefix: "other", WorkspaceID: "foreign", Meta: map[string]any{"visibility": "public"}},
				}, []*graph.Edge{
					{From: "app/main.ts", To: "external::p", Kind: graph.EdgeImports, FilePath: "app/main.ts", Line: 1},
					{From: "app/main.ts", To: "external::p::f", Kind: graph.EdgeImports, FilePath: "app/main.ts", Line: 2},
				})

				counted := &npmBatchWarmCountingStore{Store: base}
				cr := NewCrossRepo(counted)
				cr.SetNpmDependencyLookup(func(_, spec string) bool { return spec == "p" })
				cr.SetNpmPackageLookup(func(spec string) map[string]NpmPackageTarget {
					if spec != "p" {
						return nil
					}
					return map[string]NpmPackageTarget{
						"prov":  {WorkspaceID: "ws", Entries: []string{"prov/index"}},
						"other": {WorkspaceID: "foreign", Entries: []string{"other/index"}},
					}
				})

				// Cold pass resolves stub EdgeImports using Batch 1 + Batch 2 with 0 point GetNode calls.
				stats := &CrossRepoStats{ByRepo: map[string]int{}}
				require.NoError(t, cr.resolveTrackedNpmImports(t.Context(), graph.EdgesLightSeq(base, graph.EdgeImports), stats))
				require.Equal(t, 2, stats.Resolved)
				pointNodes, pointOutEdges, batchNodes, _ := counted.snapshot()
				require.Empty(t, pointNodes, "cold EdgeImports pass must make 0 point GetNode calls")
				require.Empty(t, pointOutEdges, "cold EdgeImports pass must make 0 point GetOutEdges calls")
				require.Equal(t, 2, batchNodes, "cold stub symbol EdgeImports must run Batch 1 + Batch 2")

				// Steady-state pass (already-resolved e.To) must run only Batch 1 (0 Batch 2, 0 point GetNode).
				counted.resetCounts()
				stats2 := &CrossRepoStats{ByRepo: map[string]int{}}
				require.NoError(t, cr.resolveTrackedNpmImports(t.Context(), graph.EdgesLightSeq(base, graph.EdgeImports), stats2))
				require.Zero(t, stats2.Resolved)
				pointNodes, _, batchNodes, _ = counted.snapshot()
				require.Empty(t, pointNodes, "steady-state EdgeImports pass must make 0 point GetNode calls")
				require.Equal(t, 1, batchNodes, "steady-state resolved EdgeImports must skip Batch 2")
			})
		}
	})

	t.Run("restubStaleTrackedNpmRequireCallsAll indirect, aliased, chained, forwarder, provider-barrel, 0-edge leaf, and restub", func(t *testing.T) {
		for _, backend := range []string{"memory", "sqlite"} {
			t.Run(backend, func(t *testing.T) {
				base := openStore(t, backend)
				pubMeta := map[string]any{"visibility": "public", "js_named_export": true}
				cjsMeta := map[string]any{"visibility": "public"}
				fwdMeta := map[string]any{"visibility": "public", "reexport": true, "reexport_original": "foo"}

				nodes := []*graph.Node{
					// Consumer repo: app
					{ID: "app/main.js", Kind: graph.KindFile, Name: "main.js", FilePath: "app/main.js", Language: "javascript", RepoPrefix: "app", WorkspaceID: "ws"},
					{ID: "app/main.js::run", Kind: graph.KindFunction, Name: "run", FilePath: "app/main.js", Language: "javascript", RepoPrefix: "app", WorkspaceID: "ws"},
					{ID: "app/local_barrel.js", Kind: graph.KindFile, Name: "local_barrel.js", FilePath: "app/local_barrel.js", Language: "javascript", RepoPrefix: "app", WorkspaceID: "ws"},
					{ID: "app/barrels/alias_barrel.ts", Kind: graph.KindFile, Name: "alias_barrel.ts", FilePath: "app/barrels/alias_barrel.ts", Language: "typescript", RepoPrefix: "app", WorkspaceID: "ws"},
					{ID: "app/npm_barrel.js", Kind: graph.KindFile, Name: "npm_barrel.js", FilePath: "app/npm_barrel.js", Language: "javascript", RepoPrefix: "app", WorkspaceID: "ws"},

					// Provider A (pkgA): extensionless entry provA/index -> provA/index.js with ES named re-export forwarder -> provA/impl.js::foo
					{ID: "provA/index.js", Kind: graph.KindFile, Name: "index.js", FilePath: "provA/index.js", Language: "javascript", RepoPrefix: "provA", WorkspaceID: "ws"},
					{ID: "provA/index.js::foo", Kind: graph.KindFunction, Name: "foo", FilePath: "provA/index.js", Language: "javascript", RepoPrefix: "provA", WorkspaceID: "ws", Meta: fwdMeta},
					{ID: "provA/impl.js", Kind: graph.KindFile, Name: "impl.js", FilePath: "provA/impl.js", Language: "javascript", RepoPrefix: "provA", WorkspaceID: "ws"},
					{ID: "provA/impl.js::foo", Kind: graph.KindFunction, Name: "foo", FilePath: "provA/impl.js", Language: "javascript", RepoPrefix: "provA", WorkspaceID: "ws", Meta: pubMeta},
					// Competing provider for pkgA (used in phase 2 ambiguity check)
					{ID: "provA2/index.js", Kind: graph.KindFile, Name: "index.js", FilePath: "provA2/index.js", Language: "javascript", RepoPrefix: "provA2", WorkspaceID: "ws"},
					{ID: "provA2/index.js::foo", Kind: graph.KindFunction, Name: "foo", FilePath: "provA2/index.js", Language: "javascript", RepoPrefix: "provA2", WorkspaceID: "ws", Meta: pubMeta},

					// Chained tracked-npm barrel mid (mid-pkg) -> provB (pkgB, 0-edge leaf provider file)
					{ID: "mid/index.js", Kind: graph.KindFile, Name: "index.js", FilePath: "mid/index.js", Language: "javascript", RepoPrefix: "mid", WorkspaceID: "ws"},
					{ID: "provB/index.ts", Kind: graph.KindFile, Name: "index.ts", FilePath: "provB/index.ts", Language: "typescript", RepoPrefix: "provB", WorkspaceID: "ws"},
					{ID: "provB/index.ts::bar", Kind: graph.KindFunction, Name: "bar", FilePath: "provB/index.ts", Language: "typescript", RepoPrefix: "provB", WorkspaceID: "ws", Meta: cjsMeta},
					// Retarget provider for pkgB (phase 2, missing bar)
					{ID: "provB2/index.ts", Kind: graph.KindFile, Name: "index.ts", FilePath: "provB2/index.ts", Language: "typescript", RepoPrefix: "provB2", WorkspaceID: "ws"},

					// Provider C (pkgC): same-file aliased provider re-export (aliased -> orig)
					{ID: "provC/index.ts", Kind: graph.KindFile, Name: "index.ts", FilePath: "provC/index.ts", Language: "typescript", RepoPrefix: "provC", WorkspaceID: "ws"},
					{ID: "provC/index.ts::orig", Kind: graph.KindFunction, Name: "orig", FilePath: "provC/index.ts", Language: "typescript", RepoPrefix: "provC", WorkspaceID: "ws", Meta: pubMeta},
				}

				reExports := []*graph.Edge{
					{From: "app/local_barrel.js", To: "external::pkgA", Kind: graph.EdgeReExports, FilePath: "app/local_barrel.js", Line: 1},
					{From: "app/barrels/alias_barrel.ts", To: "external::pkgA", Kind: graph.EdgeReExports, FilePath: "app/barrels/alias_barrel.ts", Line: 1},
					{From: "app/npm_barrel.js", To: "external::pkgA", Kind: graph.EdgeReExports, FilePath: "app/npm_barrel.js", Line: 1},
					{From: "provA/index.js::foo", To: "provA/impl.js::foo", Kind: graph.EdgeReExports, FilePath: "provA/index.js", Line: 1, Meta: map[string]any{"reexport_original": "foo"}},
					{From: "mid/index.js", To: "external::pkgB", Kind: graph.EdgeReExports, FilePath: "mid/index.js", Line: 1},
					{From: "provC/index.ts", To: "provC/index.ts::orig", Kind: graph.EdgeReExports, FilePath: "provC/index.ts", Line: 1, Alias: "aliased", Meta: map[string]any{"reexport_original": "orig", "import_alias": "aliased"}},
				}

				var callEdges []*graph.Edge
				addReqCall := func(to string, line int, reqSpec, marked, localName, symName string) {
					meta := map[string]any{
						graph.JSLexicalBindingMeta:      graph.JSLexicalRequire,
						graph.JSLexicalRequireSpecMeta:  reqSpec,
						graph.JSLexicalRequireLocalMeta: localName,
						NpmImportSpecifierMeta:          marked,
					}
					if symName != "" {
						meta[graph.JSLexicalRequireSymbolMeta] = symName
					}
					call := &graph.Edge{
						From: "app/main.js::run", To: to, Kind: graph.EdgeCalls,
						FilePath: "app/main.js", Line: line, CrossRepo: true, Origin: graph.OriginASTResolved,
						Meta: meta,
					}
					x := *call
					x.Kind = graph.EdgeCrossRepoCalls
					callEdges = append(callEdges, call, &x)
				}
				// 1a & 1b. Duplicate local-barrel indirect calls (exercises memo.resolved dedup + ES forwarder).
				addReqCall("provA/impl.js::foo", 1, "./local_barrel", "pkgA", "foo", "foo")
				addReqCall("provA/impl.js::foo", 2, "./local_barrel", "pkgA", "foo", "foo")
				// 2. Path-aliased indirect barrel.
				addReqCall("provA/impl.js::foo", 3, "@barrels/alias_barrel", "pkgA", "foo", "foo")
				// 3. Npm-aliased indirect barrel.
				addReqCall("provA/impl.js::foo", 4, "alias-barrel", "pkgA", "foo", "foo")
				// 4. Chained tracked-npm barrel -> 0-edge leaf provB/index.ts.
				addReqCall("provB/index.ts::bar", 5, "mid-pkg", "pkgB", "bar", "bar")
				// 5a & 5b. Direct CJS require into 0-edge leaf provB/index.ts (no js_named_export).
				addReqCall("provB/index.ts::bar", 6, "pkgB", "pkgB", "bar", "bar")
				addReqCall("provB/index.ts::bar", 7, "pkgB", "pkgB", "bar", "bar")
				// 6. Direct require into provider-side barrel (provA/index.js::foo forwarder -> provA/impl.js::foo).
				addReqCall("provA/impl.js::foo", 8, "pkgA", "pkgA", "foo", "foo")
				// 7. Direct require into same-file aliased provider re-export (provC/index.ts::aliased -> orig).
				addReqCall("provC/index.ts::orig", 9, "pkgC", "pkgC", "aliased", "aliased")

				edges := append(reExports, callEdges...)
				base.AddBatch(nodes, edges)

				pkgAAmbiguous := false
				pkgBRetargeted := false
				makeResolver := func(store graph.Store) *CrossRepoResolver {
					cr := NewCrossRepo(store)
					cr.SetPathAliasResolver(func(callerFile, spec string) string {
						if callerFile == "app/main.js" && spec == "@barrels/alias_barrel" {
							return "app/barrels/alias_barrel"
						}
						return ""
					})
					cr.SetNpmAliasResolver(func(callerFile, spec string) string {
						if callerFile == "app/main.js" && spec == "alias-barrel" {
							return "./npm_barrel"
						}
						return ""
					})
					cr.SetNpmDependencyLookup(func(_, spec string) bool {
						return spec == "pkgA" || spec == "pkgB" || spec == "pkgC" || spec == "mid-pkg"
					})
					cr.SetNpmPackageLookup(func(spec string) map[string]NpmPackageTarget {
						switch spec {
						case "pkgA":
							targets := map[string]NpmPackageTarget{
								"provA": {WorkspaceID: "ws", Entries: []string{"provA/index"}},
							}
							if pkgAAmbiguous {
								targets["provA2"] = NpmPackageTarget{WorkspaceID: "ws", Entries: []string{"provA2/index"}}
							}
							return targets
						case "mid-pkg":
							return map[string]NpmPackageTarget{
								"mid": {WorkspaceID: "ws", Entries: []string{"mid/index"}},
							}
						case "pkgB":
							if pkgBRetargeted {
								return map[string]NpmPackageTarget{
									"provB2": {WorkspaceID: "ws", Entries: []string{"provB2/index"}},
								}
							}
							return map[string]NpmPackageTarget{
								"provB": {WorkspaceID: "ws", Entries: []string{"provB/index"}},
							}
						case "pkgC":
							return map[string]NpmPackageTarget{
								"provC": {WorkspaceID: "ws", Entries: []string{"provC/index"}},
							}
						default:
							return nil
						}
					})
					return cr
				}

				// Phase 1: All calls are valid; fresh resolver + memo must incur 0 point GetNode and 0 point GetOutEdges.
				counted := &npmBatchWarmCountingStore{Store: base}
				cr1 := makeResolver(counted)
				memo1 := &npmImportMemo{probes: map[npmProbeKey]*graph.Node{}, nodes: map[string]*graph.Node{}}
				mutated, err := cr1.restubStaleTrackedNpmRequireCallsAll(t.Context(), memo1)
				require.NoError(t, err)
				require.False(t, mutated, "all valid require calls must stay resolved")
				pointNodes, pointOutEdges, _, _ := counted.snapshot()
				require.Empty(t, pointNodes, "phase 1 must issue 0 point GetNode calls")
				require.Empty(t, pointOutEdges, "phase 1 must issue 0 point GetOutEdges calls")
				require.NotEmpty(t, memo1.resolved, "memo.resolved must cache target resolutions")
				// Verify 0-edge leaf file provB/index.ts was cached as present nil slice.
				cr1.requireCacheMu.RLock()
				_, leafCached := cr1.outEdgesByFile["provB/index.ts"]
				cr1.requireCacheMu.RUnlock()
				require.True(t, leafCached, "0-edge leaf provider file must be cached in outEdgesByFile")

				// Phase 2: Make pkgA ambiguous and retarget pkgB -> affected calls restub while pkgC stays resolved, still with 0 point reads.
				pkgAAmbiguous = true
				pkgBRetargeted = true
				counted.resetCounts()
				cr2 := makeResolver(counted)
				memo2 := &npmImportMemo{probes: map[npmProbeKey]*graph.Node{}, nodes: map[string]*graph.Node{}}
				mutated, err = cr2.restubStaleTrackedNpmRequireCallsAll(t.Context(), memo2)
				require.NoError(t, err)
				require.True(t, mutated, "ambiguous/retargeted barrel calls must be restubbed")
				pointNodes, pointOutEdges, _, _ = counted.snapshot()
				require.Empty(t, pointNodes, "phase 2 restub must issue 0 point GetNode calls")
				require.Empty(t, pointOutEdges, "phase 2 restub must issue 0 point GetOutEdges calls")

				byLine := make(map[int]*graph.Edge)
				for _, e := range base.GetOutEdges("app/main.js::run") {
					if e != nil && e.Kind == graph.EdgeCalls {
						byLine[e.Line] = e
					}
				}
				require.Len(t, byLine, 9)
				for _, line := range []int{1, 2, 3, 4, 8} {
					require.Equal(t, graph.UnresolvedMarker+"foo", byLine[line].To, "line %d must restub on pkgA ambiguity", line)
					require.False(t, byLine[line].CrossRepo)
				}
				for _, line := range []int{5, 6, 7} {
					require.Equal(t, graph.UnresolvedMarker+"bar", byLine[line].To, "line %d must restub on pkgB retarget", line)
					require.False(t, byLine[line].CrossRepo)
				}
				require.Equal(t, "provC/index.ts::orig", byLine[9].To, "unaffected pkgC call must stay resolved")
				require.True(t, byLine[9].CrossRepo)
			})
		}
	})
}
