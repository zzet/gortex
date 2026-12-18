package store_sqlite

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func openWithdrawnTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "withdrawn.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestWithdrawnRepoPrefixBoundariesAndSingleRepoSafety(t *testing.T) {
	store := openWithdrawnTestStore(t)
	ctx := context.Background()

	nodes := []*graph.Node{
		// Withdrawn repo "app"
		{
			ID: "app/main.go::Run", Name: "Run", QualName: "pkg.Run",
			Kind: graph.KindFunction, FilePath: "app/main.go", RepoPrefix: "app", Language: "go",
		},
		// Contract node belonging to "app" whose ID does not start with "app/".
		{
			ID: "contract::http::GET /orders", Name: "GET /orders", QualName: "http.GET./orders",
			Kind: graph.KindFunction, FilePath: "app/routes.go", RepoPrefix: "app", Language: "go",
		},
		// Single-repo unprefixed node whose file/ID happens to start with "app/".
		{
			ID: "app/solo.go::UnprefixedRun", Name: "UnprefixedRun", QualName: "solo.UnprefixedRun",
			Kind: graph.KindFunction, FilePath: "app/solo.go", RepoPrefix: "", Language: "go",
		},
		// Prefix-collision siblings that must stay visible when "app" is withdrawn.
		{
			ID: "app-v2/main.go::Run", Name: "Run", QualName: "pkg.Run",
			Kind: graph.KindFunction, FilePath: "app-v2/main.go", RepoPrefix: "app-v2", Language: "go",
		},
		{
			ID: "app2/main.go::Run", Name: "Run", QualName: "pkg.Run",
			Kind: graph.KindFunction, FilePath: "app2/main.go", RepoPrefix: "app2", Language: "go",
		},
		// Slash-separated nested prefix collision: "org/app" vs "org/app-v2".
		{
			ID: "org/app/svc.go::Serve", Name: "Serve", QualName: "org.Serve",
			Kind: graph.KindFunction, FilePath: "org/app/svc.go", RepoPrefix: "org/app", Language: "rust",
		},
		{
			ID: "org/app-v2/svc.go::Serve", Name: "Serve", QualName: "org.Serve",
			Kind: graph.KindFunction, FilePath: "org/app-v2/svc.go", RepoPrefix: "org/app-v2", Language: "go",
		},
	}

	edges := []*graph.Edge{
		// Live -> withdrawn node
		{From: "app-v2/main.go::Run", To: "app/main.go::Run", Kind: graph.EdgeCalls, FilePath: "app-v2/main.go", Line: 10, CrossRepo: true},
		// Withdrawn -> live node
		{From: "app/main.go::Run", To: "app-v2/main.go::Run", Kind: graph.EdgeCalls, FilePath: "app/main.go", Line: 11, CrossRepo: true},
		// Live -> contract node owned by withdrawn "app"
		{From: "app-v2/main.go::Run", To: "contract::http::GET /orders", Kind: graph.EdgeCalls, FilePath: "app-v2/main.go", Line: 12, CrossRepo: true},
		// Live -> unprefixed node whose ID starts with "app/" (must survive!)
		{From: "app-v2/main.go::Run", To: "app/solo.go::UnprefixedRun", Kind: graph.EdgeCalls, FilePath: "app-v2/main.go", Line: 13},
		// Live -> live sibling collision
		{From: "app-v2/main.go::Run", To: "app2/main.go::Run", Kind: graph.EdgeCalls, FilePath: "app-v2/main.go", Line: 14, CrossRepo: true},
		// Phantom/drained withdrawn endpoints (no row in nodes table)
		{From: "app-v2/main.go::Run", To: "app/drained.go::Removed", Kind: graph.EdgeCalls, FilePath: "app-v2/main.go", Line: 15, CrossRepo: true},
		{From: "app-v2/main.go::Run", To: "app::unresolved::Sym", Kind: graph.EdgeCalls, FilePath: "app-v2/main.go", Line: 16},
		// Phantom/unresolved live endpoints (must survive!)
		{From: "app-v2/main.go::Run", To: "app-v2/drained.go::Pending", Kind: graph.EdgeCalls, FilePath: "app-v2/main.go", Line: 17},
		{From: "app-v2/main.go::Run", To: "app-v2::unresolved::Sym", Kind: graph.EdgeCalls, FilePath: "app-v2/main.go", Line: 18},
		{From: "app-v2/main.go::Run", To: "external-call::dep::example.org/library", Kind: graph.EdgeCalls, FilePath: "app-v2/main.go", Line: 19},
	}

	require.NoError(t, store.AddBatchChecked(nodes, edges))
	byRepoFTS := make(map[string][]graph.SymbolFTSItem)
	for _, n := range nodes {
		byRepoFTS[n.RepoPrefix] = append(byRepoFTS[n.RepoPrefix], graph.SymbolFTSItem{
			NodeID: n.ID,
			Tokens: n.Name + " " + n.QualName + " " + n.FilePath,
		})
	}
	for repo, items := range byRepoFTS {
		require.NoError(t, store.BulkUpsertSymbolFTS(repo, items))
	}
	require.NoError(t, store.AppendContent("app", []graph.ContentFTSItem{{NodeID: "app/main.go::Run", FilePath: "app/main.go", Body: "unique content needle"}}))
	require.NoError(t, store.AppendContent("app-v2", []graph.ContentFTSItem{{NodeID: "app-v2/main.go::Run", FilePath: "app-v2/main.go", Body: "unique content needle"}}))
	require.NoError(t, store.AppendContent("", []graph.ContentFTSItem{{NodeID: "app/solo.go::UnprefixedRun", FilePath: "app/solo.go", Body: "unique content needle"}}))

	releaseApp := store.WithdrawRepoPrefix("app")
	releaseOrgApp := store.WithdrawRepoPrefix("org/app")
	defer releaseApp()
	defer releaseOrgApp()

	// Raw store handle stays unfiltered by construction (write-planning/teardown);
	// serving handles opt in via WithWithdrawnFilter.
	assert.NotNil(t, store.GetNode("app/main.go::Run"))
	assert.NotNil(t, store.GetNode("contract::http::GET /orders"))
	assert.True(t, store.HasLanguage("rust"))

	serving := store.WithWithdrawnFilter()

	// Node lookups: withdrawn "app", its contract node, and "org/app" are hidden.
	assert.Nil(t, serving.GetNode("app/main.go::Run"))
	assert.Nil(t, serving.GetNode("contract::http::GET /orders"))
	assert.Nil(t, serving.GetNode("org/app/svc.go::Serve"))

	// Unprefixed node with "app/" path + prefix-collision siblings stay visible.
	assert.NotNil(t, serving.GetNode("app/solo.go::UnprefixedRun"))
	assert.NotNil(t, serving.GetNode("app-v2/main.go::Run"))
	assert.NotNil(t, serving.GetNode("app2/main.go::Run"))
	assert.NotNil(t, serving.GetNode("org/app-v2/svc.go::Serve"))

	// QualName batch lookup excludes withdrawn repos without harming siblings.
	byQual := serving.GetNodesByQualNames([]string{"pkg.Run", "org.Serve", "solo.UnprefixedRun"})
	assert.Equal(t, []string{"app-v2/main.go::Run", "app2/main.go::Run"}, withdrawnNodeIDs(byQual["pkg.Run"]))
	assert.Equal(t, []string{"org/app-v2/svc.go::Serve"}, withdrawnNodeIDs(byQual["org.Serve"]))
	assert.Equal(t, []string{"app/solo.go::UnprefixedRun"}, withdrawnNodeIDs(byQual["solo.UnprefixedRun"]))

	// Batch file lookups exclude withdrawn repos but keep unprefixed and sibling files.
	byFiles := serving.GetFileNodesByPaths([]string{"app/main.go", "app/solo.go", "app-v2/main.go"})
	assert.Empty(t, byFiles["app/main.go"])
	assert.Len(t, byFiles["app/solo.go"], 1)
	assert.Len(t, byFiles["app-v2/main.go"], 1)

	// Outgoing edges from live app-v2/main.go::Run exclude every withdrawn endpoint
	// (materialized, contract, drained, and unresolved) while preserving live,
	// unprefixed, sibling-prefix, and external endpoints.
	outEdges := serving.GetOutEdges("app-v2/main.go::Run")
	var gotTargets []string
	for _, e := range outEdges {
		gotTargets = append(gotTargets, e.To)
	}
	slices.Sort(gotTargets)
	assert.Equal(t, []string{
		"app-v2/drained.go::Pending",
		"app-v2::unresolved::Sym",
		"app/solo.go::UnprefixedRun",
		"app2/main.go::Run",
		"external-call::dep::example.org/library",
	}, gotTargets)

	// Incoming edges to live app-v2/main.go::Run exclude withdrawn caller.
	assert.Empty(t, serving.GetInEdges("app-v2/main.go::Run"))
	// Incoming edges to withdrawn node return empty.
	assert.Empty(t, serving.GetInEdges("app/main.go::Run"))
	assert.Empty(t, serving.GetInEdges("contract::http::GET /orders"))
	// Incoming edges to unprefixed node survive.
	assert.Len(t, serving.GetInEdges("app/solo.go::UnprefixedRun"), 1)

	// Language gates & queries reflect only live repos ("rust" only lived in org/app).
	assert.False(t, serving.HasLanguage("rust"))
	assert.True(t, serving.HasLanguage("go"))
	assert.Empty(t, serving.GetNodesByLanguage("rust"))
	for n := range serving.NodesByKindLang(graph.KindFunction, "go") {
		assert.NotEqual(t, "app", n.RepoPrefix)
		assert.NotEqual(t, "org/app", n.RepoPrefix)
	}

	// Content FTS keeps unprefixed and app-v2, excludes app.
	contentHits, err := serving.SearchContent("unique content needle", "", 20)
	require.NoError(t, err)
	var contentIDs []string
	for _, h := range contentHits {
		contentIDs = append(contentIDs, h.NodeID)
	}
	slices.Sort(contentIDs)
	assert.Equal(t, []string{"app-v2/main.go::Run", "app/solo.go::UnprefixedRun"}, contentIDs)

	// Symbol FTS count excludes withdrawn docs.
	ftsCount, err := serving.SymbolFTSCountContext(ctx)
	require.NoError(t, err)
	assert.Equal(t, 4, ftsCount) // solo + app-v2 + app2 + org/app-v2

	// Unfiltered handle derived from a filtered handle sees physical rows on disk.
	assert.NotNil(t, serving.Unfiltered().GetNode("app/main.go::Run"))
	assert.NotNil(t, serving.Unfiltered().GetNode("contract::http::GET /orders"))
	assert.True(t, serving.Unfiltered().HasLanguage("rust"))
}

func TestWithdrawnRepoSQLLimitFillAndAllReadSurfaces(t *testing.T) {
	store := openWithdrawnTestStore(t)
	ctx := context.Background()

	// Seed 5 withdrawn nodes with lexicographically earlier IDs ("aaa-app") so
	// any post-LIMIT Go filter would return 0 results for LIMIT 2.
	var nodes []*graph.Node
	var edges []*graph.Edge
	liveTarget := &graph.Node{
		ID: "zzz-live/target.go::Target", Name: "Target", QualName: "live.Target",
		Kind: graph.KindFunction, FilePath: "zzz-live/target.go", RepoPrefix: "zzz-live", Language: "go",
	}
	nodes = append(nodes, liveTarget)
	for i := 0; i < 5; i++ {
		id := "aaa-app/f" + string(rune('0'+i)) + ".go::SharedNeedle"
		fp := "aaa-app/f" + string(rune('0'+i)) + ".go"
		nodes = append(nodes, &graph.Node{
			ID: id, Name: "SharedNeedle", QualName: "shared.Needle",
			Kind: graph.KindFunction, FilePath: fp, RepoPrefix: "aaa-app", Language: "go",
		})
		edges = append(edges,
			&graph.Edge{From: id, To: liveTarget.ID, Kind: graph.EdgeCalls, FilePath: fp, Line: 10 + i, CrossRepo: true},
			&graph.Edge{From: liveTarget.ID, To: id, Kind: graph.EdgeCalls, FilePath: liveTarget.FilePath, Line: 20 + i, CrossRepo: true},
		)
	}
	for i := 0; i < 2; i++ {
		id := "zzz-live/f" + string(rune('0'+i)) + ".go::SharedNeedle"
		fp := "zzz-live/f" + string(rune('0'+i)) + ".go"
		nodes = append(nodes, &graph.Node{
			ID: id, Name: "SharedNeedle", QualName: "shared.Needle",
			Kind: graph.KindFunction, FilePath: fp, RepoPrefix: "zzz-live", Language: "go",
		})
		edges = append(edges,
			&graph.Edge{From: id, To: liveTarget.ID, Kind: graph.EdgeCalls, FilePath: fp, Line: 30 + i},
			&graph.Edge{From: liveTarget.ID, To: id, Kind: graph.EdgeCalls, FilePath: liveTarget.FilePath, Line: 40 + i},
		)
	}
	require.NoError(t, store.AddBatchChecked(nodes, edges))
	ftsByRepo := make(map[string][]graph.SymbolFTSItem)
	contentByRepo := make(map[string][]graph.ContentFTSItem)
	for _, n := range nodes {
		ftsByRepo[n.RepoPrefix] = append(ftsByRepo[n.RepoPrefix], graph.SymbolFTSItem{
			NodeID: n.ID,
			Tokens: n.Name + " SharedNeedle",
		})
		contentByRepo[n.RepoPrefix] = append(contentByRepo[n.RepoPrefix], graph.ContentFTSItem{
			NodeID:   n.ID,
			FilePath: n.FilePath,
			Body:     "SharedBodyNeedle " + n.ID,
		})
	}
	for repo, items := range ftsByRepo {
		require.NoError(t, store.BulkUpsertSymbolFTS(repo, items))
	}
	for repo, items := range contentByRepo {
		require.NoError(t, store.AppendContent(repo, items))
	}
	// Vectors: withdrawn entries have identical vector to query (distance 0) while
	// live entries are slightly rotated, proving LIMIT fills with live vectors.
	require.NoError(t, store.BulkUpsertEmbeddings([]graph.VectorItem{
		{NodeID: "aaa-app/f0.go::SharedNeedle", Vec: []float32{1, 0, 0}},
		{NodeID: "aaa-app/f1.go::SharedNeedle", Vec: []float32{1, 0, 0}},
		{NodeID: "aaa-app/f2.go::SharedNeedle", Vec: []float32{1, 0, 0}},
		{NodeID: "zzz-live/f0.go::SharedNeedle", Vec: []float32{0.9, 0.1, 0}},
		{NodeID: "zzz-live/f1.go::SharedNeedle", Vec: []float32{0.8, 0.2, 0}},
	}))
	require.NoError(t, store.BuildVectorIndex(3))

	// Enable and warm bundle cache BEFORE withdrawal so cache invalidation is exercised.
	serving := store.WithWithdrawnFilter()
	store.SetBundleFingerprints(map[string]uint64{
		"aaa-app":  1,
		"zzz-live": 1,
	})
	preBundles, err := serving.SearchSymbolBundles("Target", 5)
	require.NoError(t, err)
	require.Len(t, preBundles, 1)
	require.Len(t, preBundles[0].OutEdges, 7)

	release := store.WithdrawRepoPrefix("aaa-app")
	defer release()

	// 1. Bundle cache must invalidate immediately on withdrawal.
	postBundles, err := serving.SearchSymbolBundles("Target", 5)
	require.NoError(t, err)
	require.Len(t, postBundles, 1)
	assert.Len(t, postBundles[0].OutEdges, 2)
	assert.Len(t, postBundles[0].InEdges, 2)
	for _, e := range postBundles[0].OutEdges {
		assert.NotContains(t, e.To, "aaa-app/")
	}

	// 2. Symbol FTS & bundles with LIMIT 2 must return both live hits.
	symHits, err := serving.SearchSymbols("SharedNeedle", 2)
	require.NoError(t, err)
	require.Len(t, symHits, 2)
	for _, h := range symHits {
		assert.Contains(t, h.NodeID, "zzz-live/")
	}
	bundleHits, err := serving.SearchSymbolBundles("SharedNeedle", 2)
	require.NoError(t, err)
	require.Len(t, bundleHits, 2)
	for _, b := range bundleHits {
		assert.Equal(t, "zzz-live", b.Node.RepoPrefix)
	}
	pathBundles, err := serving.SearchSymbolBundlesPathScopedContext(ctx, "SharedNeedle", nil, []string{"f0.go"}, 2)
	require.NoError(t, err)
	require.Len(t, pathBundles, 1)
	assert.Equal(t, "zzz-live/f0.go::SharedNeedle", pathBundles[0].Node.ID)

	// 3. Content FTS with LIMIT 2 must return both live hits.
	contentHits, err := serving.SearchContent("SharedBodyNeedle", "", 2)
	require.NoError(t, err)
	require.Len(t, contentHits, 2)
	for _, h := range contentHits {
		assert.Contains(t, h.FilePath, "zzz-live/")
	}

	// 4. Vector search with LIMIT 2 must return both live hits.
	vecHits, err := serving.SimilarTo([]float32{1, 0, 0}, 2)
	require.NoError(t, err)
	require.Len(t, vecHits, 2)
	for _, h := range vecHits {
		assert.Contains(t, h.NodeID, "zzz-live/")
	}

	// 5. Name/qual-name lookups with LIMIT 2.
	subNodes := serving.FindNodesByNameContaining("SharedNeedle", 2)
	require.Len(t, subNodes, 2)
	for _, n := range subNodes {
		assert.Equal(t, "zzz-live", n.RepoPrefix)
	}
	qn := serving.GetNodeByQualName("shared.Needle")
	require.NotNil(t, qn)
	assert.Equal(t, "zzz-live", qn.RepoPrefix)

	// 6. Bounded node/edge projections & scanners.
	var scannedKeys []string
	require.NoError(t, serving.ScanNodeSearchKeys(ctx, 1, func(page []graph.NodeSearchKey) bool {
		for _, k := range page {
			assert.NotEqual(t, "aaa-app", k.RepoPrefix)
			scannedKeys = append(scannedKeys, k.ID)
		}
		return true
	}))
	assert.Len(t, scannedKeys, 3)

	inProj, err := serving.FindIncomingSourcesBounded(ctx, []string{liveTarget.ID}, graph.EdgeCalls, 2)
	require.NoError(t, err)
	assert.False(t, inProj.Truncated[liveTarget.ID])
	assert.Equal(t, []string{"zzz-live/f0.go::SharedNeedle", "zzz-live/f1.go::SharedNeedle"}, inProj.Sources[liveTarget.ID])

	cands, err := serving.ReadIncomingSourceCandidates(ctx, []string{liveTarget.ID}, graph.EdgeCalls)
	require.NoError(t, err)
	assert.Len(t, cands[liveTarget.ID], 2)
	for _, c := range cands[liveTarget.ID] {
		assert.Contains(t, c.From, "zzz-live/")
	}

	outIDs, err := serving.FindOutgoingEdgeIdentitiesBounded(ctx, []string{liveTarget.ID}, []graph.EdgeKind{graph.EdgeCalls}, 2)
	require.NoError(t, err)
	assert.False(t, outIDs.Truncated[liveTarget.ID])
	assert.Len(t, outIDs.ByEndpoint[liveTarget.ID], 2)
	for _, e := range outIDs.ByEndpoint[liveTarget.ID] {
		assert.Contains(t, e.To, "zzz-live/")
	}

	// Edge endpoint projections & file editing context.
	epFrom := serving.EdgeEndpointsFrom([]string{liveTarget.ID}, []graph.EdgeKind{graph.EdgeCalls})
	assert.Len(t, epFrom, 2)
	for _, e := range epFrom {
		assert.Contains(t, e.To, "zzz-live/")
	}
	epRec := serving.EdgeEndpointsRecordedAt([]string{liveTarget.FilePath, "aaa-app/f0.go"})
	assert.Len(t, epRec, 2)
	namesByID := serving.NodeNamesByIDs([]string{"aaa-app/f0.go::SharedNeedle", "zzz-live/f0.go::SharedNeedle"})
	assert.Equal(t, map[string]string{"zzz-live/f0.go::SharedNeedle": "SharedNeedle"}, namesByID)

	require.NoError(t, serving.WithFileEditingContextReader(ctx, func(_ context.Context, r graph.FileEditingContextRows) error {
		assert.Nil(t, r.GetNode("aaa-app/f0.go::SharedNeedle"))
		assert.NotNil(t, r.GetNode("zzz-live/f0.go::SharedNeedle"))
		assert.Len(t, r.GetOutEdges(liveTarget.ID), 2)
		assert.Len(t, r.GetInEdgesByNodeIDs([]string{liveTarget.ID})[liveTarget.ID], 2)
		return nil
	}))

	// Light/analysis projections & scoped export.
	var lightNodes int
	for n := range serving.NodesLightSeq() {
		assert.NotEqual(t, "aaa-app", n.RepoPrefix)
		lightNodes++
	}
	assert.Equal(t, 3, lightNodes)

	var lightEdges int
	for e := range serving.EdgesLightSeq(graph.EdgeCalls) {
		assert.NotContains(t, e.From, "aaa-app/")
		assert.NotContains(t, e.To, "aaa-app/")
		lightEdges++
	}
	assert.Equal(t, 4, lightEdges)

	seqErr, getErr := serving.EdgesLightSeqErr(ctx, graph.EdgeCalls)
	var checkedLightEdges int
	for e := range seqErr {
		assert.NotContains(t, e.From, "aaa-app/")
		assert.NotContains(t, e.To, "aaa-app/")
		checkedLightEdges++
	}
	require.NoError(t, getErr())
	assert.Equal(t, 4, checkedLightEdges)

	var batchedEdges int
	serving.ScanEdgesByKindsBatched([]graph.EdgeKind{graph.EdgeCalls}, 2, func(batch []*graph.Edge) bool {
		for _, e := range batch {
			assert.NotContains(t, e.From, "aaa-app/")
			assert.NotContains(t, e.To, "aaa-app/")
			batchedEdges++
		}
		return true
	})
	assert.Equal(t, 4, batchedEdges)

	var exportNodes, exportEdges int
	require.NoError(t, serving.ReadScopedGraphExport(ctx, []string{"aaa-app", "zzz-live"},
		func(n *graph.Node) bool {
			assert.Equal(t, "zzz-live", n.RepoPrefix)
			exportNodes++
			return true
		},
		func(e *graph.Edge) bool {
			assert.NotContains(t, e.From, "aaa-app/")
			assert.NotContains(t, e.To, "aaa-app/")
			exportEdges++
			return true
		},
	))
	assert.Equal(t, 3, exportNodes)
	assert.Equal(t, 4, exportEdges)

	// Fast-path projections decline cleanly while withdrawn so callers fall back
	// to standard filtered point reads.
	_, handled, err := serving.BFSAdmissionFilteredContext(ctx, graph.BFSAdmissionRequest{
		Seed: liveTarget.ID, Direction: graph.DirectionForward, Depth: 1, Limit: 10, Kinds: []graph.EdgeKind{graph.EdgeCalls},
	}, graph.OutlineEdgeFilter{})
	require.NoError(t, err)
	assert.False(t, handled)
	_, complete := serving.ProjectImportAdjacency([]string{liveTarget.FilePath})
	assert.False(t, complete)

	// Aggregate stats & counts reflect only live repo.
	assert.Equal(t, 3, serving.NodeCount())
	assert.Equal(t, 4, serving.EdgeCount())
	stats := serving.Stats()
	assert.Equal(t, 3, stats.TotalNodes)
	assert.Equal(t, 4, stats.TotalEdges)
	repoStats := serving.RepoStats()
	assert.NotContains(t, repoStats, "aaa-app")
	assert.Contains(t, repoStats, "zzz-live")
}

func TestWithdrawnRepoRefcountingDerivedGenerationAndAllowingHandle(t *testing.T) {
	store := openWithdrawnTestStore(t)

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "alpha/a.go::A", Name: "A", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha"},
		{ID: "beta/b.go::B", Name: "B", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
	}, nil))
	gen1 := store.AtGeneration(1)
	require.NoError(t, gen1.AddBatchChecked([]*graph.Node{
		{ID: "alpha/a.go::A", Name: "A", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha"},
	}, nil))

	ep0 := store.WithdrawnRepoEpoch()
	r1 := store.WithdrawRepoPrefix("alpha")
	ep1 := store.WithdrawnRepoEpoch()
	assert.Greater(t, ep1, ep0)

	// Nested withdrawal on same prefix increments refcount without bumping epoch.
	r2 := store.WithdrawRepoPrefix("alpha")
	assert.Equal(t, ep1, store.WithdrawnRepoEpoch())

	rBeta := store.WithdrawRepoPrefix("beta")
	ep2 := store.WithdrawnRepoEpoch()
	assert.Greater(t, ep2, ep1)

	serving := store.WithWithdrawnFilter()
	// Filtered serving handle hides both alpha and beta; raw base handle and
	// derived gen 1 still see alpha.
	assert.Nil(t, serving.GetNode("alpha/a.go::A"))
	assert.Nil(t, serving.GetNode("beta/b.go::B"))
	assert.NotNil(t, store.GetNode("alpha/a.go::A"))
	assert.NotNil(t, gen1.GetNode("alpha/a.go::A"))
	assert.NotNil(t, serving.AtGeneration(1).GetNode("alpha/a.go::A"))

	// AllowingWithdrawn("alpha") sees alpha but still hides beta.
	allowAlpha := serving.AllowingWithdrawn("alpha")
	assert.NotNil(t, allowAlpha.GetNode("alpha/a.go::A"))
	assert.Nil(t, allowAlpha.GetNode("beta/b.go::B"))
	assert.Nil(t, allowAlpha.SymbolSearchCoreKey())
	assert.False(t, serving.SharesSymbolSearchCore(allowAlpha))

	// Raw and filtered base handles do not share a symbol-search cache key during
	// an active withdrawal; derived generations keep the raw core key.
	assert.NotNil(t, store.SymbolSearchCoreKey())
	assert.Nil(t, serving.SymbolSearchCoreKey())
	assert.Equal(t, store.SymbolSearchCoreKey(), serving.AtGeneration(1).SymbolSearchCoreKey())
	assert.False(t, serving.SharesSymbolSearchCore(store))
	assert.NotEqual(t, store.SymbolSearchCoreKey(), serving.SymbolSearchCoreKey())
	assert.NotNil(t, serving.Unfiltered().GetNode("alpha/a.go::A"))
	assert.NotNil(t, serving.Unfiltered().GetNode("beta/b.go::B"))
	assert.True(t, store.SharesSymbolSearchCore(serving.Unfiltered()))

	// First release is idempotent and leaves alpha withdrawn while r2 is active.
	r1()
	r1()
	assert.True(t, serving.IsRepoWithdrawn("alpha"))
	assert.Nil(t, serving.GetNode("alpha/a.go::A"))

	// Final release of alpha restores visibility and bumps epoch.
	r2()
	assert.False(t, serving.IsRepoWithdrawn("alpha"))
	assert.NotNil(t, serving.GetNode("alpha/a.go::A"))
	assert.Greater(t, store.WithdrawnRepoEpoch(), ep2)

	rBeta()
	assert.False(t, serving.IsRepoWithdrawn("beta"))
	assert.NotNil(t, serving.GetNode("beta/b.go::B"))
}

func TestWithdrawnRepoConcurrentReadsUnderRace(t *testing.T) {
	store := openWithdrawnTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "dep/a.go::Run", Name: "Run", Kind: graph.KindFunction, FilePath: "dep/a.go", RepoPrefix: "dep", Language: "go"},
		{ID: "live/b.go::Run", Name: "Run", Kind: graph.KindFunction, FilePath: "live/b.go", RepoPrefix: "live", Language: "go"},
	}, []*graph.Edge{
		{From: "live/b.go::Run", To: "dep/a.go::Run", Kind: graph.EdgeCalls, FilePath: "live/b.go", Line: 5, CrossRepo: true},
	}))
	require.NoError(t, store.BulkUpsertSymbolFTS("dep", []graph.SymbolFTSItem{{NodeID: "dep/a.go::Run", Tokens: "Run dep"}}))
	require.NoError(t, store.BulkUpsertSymbolFTS("live", []graph.SymbolFTSItem{{NodeID: "live/b.go::Run", Tokens: "Run live"}}))
	require.NoError(t, store.AppendContent("dep", []graph.ContentFTSItem{{NodeID: "dep/a.go::Run", FilePath: "dep/a.go", Body: "racebody"}}))
	require.NoError(t, store.AppendContent("live", []graph.ContentFTSItem{{NodeID: "live/b.go::Run", FilePath: "live/b.go", Body: "racebody"}}))

	serving := store.WithWithdrawnFilter()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = serving.GetNode("live/b.go::Run")
				_ = serving.GetNode("dep/a.go::Run")
				_ = serving.GetOutEdges("live/b.go::Run")
				_, _ = serving.SearchSymbols("Run", 10)
				_, _ = serving.SearchSymbolBundles("Run", 10)
				_, _ = serving.SearchContent("racebody", "", 10)
				_ = serving.Stats()
				_ = serving.RepoStats()
				_ = serving.ScanNodeSearchKeys(ctx, 2, func(_ []graph.NodeSearchKey) bool { return true })
			}
		}()
	}
	for i := 0; i < 40; i++ {
		rel := store.WithdrawRepoPrefix("dep")
		_ = store.IsRepoWithdrawn("dep")
		rel()
	}
	close(stop)
	wg.Wait()
	assert.NotNil(t, store.GetNode("live/b.go::Run"))
	assert.NotNil(t, store.GetNode("dep/a.go::Run"))
}

func withdrawnNodeIDs(nodes []*graph.Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.ID)
	}
	slices.Sort(out)
	return out
}
