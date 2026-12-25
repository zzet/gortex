//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
)

type withdrawnReadFixture struct {
	*lifecycleFixture
	appRoot      string
	appV2Root    string
	providerRoot string

	appEntry      config.RepoEntry
	appV2Entry    config.RepoEntry
	providerEntry config.RepoEntry

	appGraphID string

	appSymbolID      string
	appExtraSymbolID string
	appV2SymbolID    string
	providerSharedID string
	providerCallerID string
	appContentID     string
	appV2ContentID   string
}

func setupWithdrawnReadFixture(t *testing.T, cataloged bool) *withdrawnReadFixture {
	t.Helper()
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx := context.Background()

	writeRepoFile := func(root, name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(content), 0o644))
	}

	appRoot := f.gitRepo("app")
	appV2Root := f.gitRepo("app-v2")
	providerRoot := f.gitRepo("provider")

	writeRepoFile(appRoot, "main.go", `package app

// SharedQuantumToken DepartingOnlyToken
func RunApp() {
	SharedService()
}

func AppOnlyHelper() {}
`)
	writeRepoFile(appV2Root, "main.go", `package appv2

// SharedQuantumToken SiblingOnlyToken
func RunAppV2() {
	SharedService()
}
`)
	writeRepoFile(providerRoot, "lib.go", `package provider

// SharedQuantumToken ProviderOnlyToken
func SharedService() {}

func CallIntoApp() {}
`)

	appEntry := config.RepoEntry{Path: appRoot, Name: "app"}
	appV2Entry := config.RepoEntry{Path: appV2Root, Name: "app-v2"}
	providerEntry := config.RepoEntry{Path: providerRoot, Name: "provider"}

	var appGraphID string
	if cataloged {
		regApp, err := f.lc.Register(ctx, appEntry, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, regApp.CatalogErr)
		appGraphID = regApp.GraphID

		regV2, err := f.lc.Register(ctx, appV2Entry, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, regV2.CatalogErr)

		regProv, err := f.lc.Register(ctx, providerEntry, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, regProv.CatalogErr)
	} else {
		_, err := f.mi.TrackRepoCtx(ctx, appEntry)
		require.NoError(t, err)
		_, err = f.mi.TrackRepoCtx(ctx, appV2Entry)
		require.NoError(t, err)
		_, err = f.mi.TrackRepoCtx(ctx, providerEntry)
		require.NoError(t, err)
	}

	// Deterministic nodes + cross-repo edges in both directions, plus collision
	// names and high-frequency FTS tokens to exercise SQL LIMIT fill and
	// prefix-boundary separation ("app" vs "app-v2").
	appSymbol := &graph.Node{
		ID:         "app/main.go::RunApp",
		Name:       "QuantumSharedHandler",
		QualName:   "shared.QuantumSharedHandler",
		Kind:       graph.KindFunction,
		FilePath:   "app/main.go",
		RepoPrefix: "app",
		Language:   "go",
		StartLine:  4,
		EndLine:    6,
	}
	appExtraSymbol := &graph.Node{
		ID:         "app/main.go::AppOnlyHelper",
		Name:       "QuantumSharedHandlerAlpha",
		QualName:   "app.QuantumSharedHandlerAlpha",
		Kind:       graph.KindFunction,
		FilePath:   "app/main.go",
		RepoPrefix: "app",
		Language:   "go",
		StartLine:  8,
		EndLine:    8,
	}
	appV2Symbol := &graph.Node{
		ID:         "app-v2/main.go::RunAppV2",
		Name:       "QuantumSharedHandler",
		QualName:   "shared.QuantumSharedHandler",
		Kind:       graph.KindFunction,
		FilePath:   "app-v2/main.go",
		RepoPrefix: "app-v2",
		Language:   "go",
		StartLine:  4,
		EndLine:    6,
	}
	providerShared := &graph.Node{
		ID:         "provider/lib.go::SharedService",
		Name:       "SharedService",
		QualName:   "provider.SharedService",
		Kind:       graph.KindFunction,
		FilePath:   "provider/lib.go",
		RepoPrefix: "provider",
		Language:   "go",
		StartLine:  4,
		EndLine:    4,
	}
	providerCaller := &graph.Node{
		ID:         "provider/lib.go::CallIntoApp",
		Name:       "CallIntoApp",
		QualName:   "provider.CallIntoApp",
		Kind:       graph.KindFunction,
		FilePath:   "provider/lib.go",
		RepoPrefix: "provider",
		Language:   "go",
		StartLine:  6,
		EndLine:    6,
	}

	edges := []*graph.Edge{
		// Cross-repo: withdrawn "app" calls live "provider" (real EdgeCalls + cross-repo summary)
		{
			From:      appSymbol.ID,
			To:        providerShared.ID,
			Kind:      graph.EdgeCalls,
			CrossRepo: true,
			FilePath:  appSymbol.FilePath,
			Line:      5,
		},
		{
			From:      appSymbol.ID,
			To:        providerShared.ID,
			Kind:      graph.EdgeCrossRepoCalls,
			CrossRepo: true,
			FilePath:  appSymbol.FilePath,
			Line:      5,
		},
		// Cross-repo: live "app-v2" calls live "provider"
		{
			From:      appV2Symbol.ID,
			To:        providerShared.ID,
			Kind:      graph.EdgeCalls,
			CrossRepo: true,
			FilePath:  appV2Symbol.FilePath,
			Line:      5,
		},
		{
			From:      appV2Symbol.ID,
			To:        providerShared.ID,
			Kind:      graph.EdgeCrossRepoCalls,
			CrossRepo: true,
			FilePath:  appV2Symbol.FilePath,
			Line:      5,
		},
		// Cross-repo reverse: live "provider" calls withdrawn "app"
		{
			From:      providerCaller.ID,
			To:        appSymbol.ID,
			Kind:      graph.EdgeCalls,
			CrossRepo: true,
			FilePath:  providerCaller.FilePath,
			Line:      6,
		},
		// Intra-repo edge inside withdrawn "app"
		{
			From:     appSymbol.ID,
			To:       appExtraSymbol.ID,
			Kind:     graph.EdgeCalls,
			FilePath: appSymbol.FilePath,
			Line:     5,
		},
	}

	require.NoError(t, f.store.AddBatchChecked(
		[]*graph.Node{appSymbol, appExtraSymbol, appV2Symbol, providerShared, providerCaller},
		edges,
	))
	require.NoError(t, f.store.BulkUpsertSymbolFTS("app", []graph.SymbolFTSItem{
		{NodeID: appSymbol.ID, Tokens: "quantum shared handler quantum shared handler app"},
		{NodeID: appExtraSymbol.ID, Tokens: "quantum shared handler alpha app"},
	}))
	require.NoError(t, f.store.BulkUpsertSymbolFTS("app-v2", []graph.SymbolFTSItem{
		{NodeID: appV2Symbol.ID, Tokens: "quantum shared handler app v2"},
	}))
	require.NoError(t, f.store.BulkUpsertSymbolFTS("provider", []graph.SymbolFTSItem{
		{NodeID: providerShared.ID, Tokens: "shared service provider"},
		{NodeID: providerCaller.ID, Tokens: "call into app provider"},
	}))

	// Populate content_fts so content text search is exercised alongside trigram grep.
	appContentID := "app/docs/note.txt::sec0"
	appV2ContentID := "app-v2/docs/note.txt::sec0"
	require.NoError(t, f.store.AppendContent("app", []graph.ContentFTSItem{
		{
			NodeID:   appContentID,
			FilePath: "app/docs/note.txt",
			Ordinal:  0,
			Body:     "SharedQuantumToken SharedQuantumToken SharedQuantumToken DepartingOnlyToken",
		},
	}))
	require.NoError(t, f.store.AppendContent("app-v2", []graph.ContentFTSItem{
		{
			NodeID:   appV2ContentID,
			FilePath: "app-v2/docs/note.txt",
			Ordinal:  0,
			Body:     "SharedQuantumToken SiblingOnlyToken",
		},
	}))

	return &withdrawnReadFixture{
		lifecycleFixture: f,
		appRoot:          appRoot,
		appV2Root:        appV2Root,
		providerRoot:     providerRoot,
		appEntry:         appEntry,
		appV2Entry:       appV2Entry,
		providerEntry:    providerEntry,
		appGraphID:       appGraphID,
		appSymbolID:      appSymbol.ID,
		appExtraSymbolID: appExtraSymbol.ID,
		appV2SymbolID:    appV2Symbol.ID,
		providerSharedID: providerShared.ID,
		providerCallerID: providerCaller.ID,
		appContentID:     appContentID,
		appV2ContentID:   appV2ContentID,
	}
}

func (wf *withdrawnReadFixture) assertAppExcludedAndSiblingsVisible(t *testing.T, checkTrigram bool) {
	t.Helper()
	ctx := context.Background()
	s := wf.store.WithWithdrawnFilter()
	// query.NewEngine opts into withdrawal filtering even when handed raw wf.store.
	eng := query.NewEngine(wf.store)

	assertNoAppNode := func(label string, nodes []*graph.Node) {
		t.Helper()
		for _, n := range nodes {
			require.NotNil(t, n, label)
			require.NotEqual(t, "app", n.RepoPrefix, "%s leaked withdrawn repo node %s", label, n.ID)
			require.False(t, strings.HasPrefix(n.ID, "app/"), "%s leaked withdrawn repo node %s", label, n.ID)
		}
	}
	assertNoAppEdge := func(label string, edges []*graph.Edge) {
		t.Helper()
		for _, e := range edges {
			require.NotNil(t, e, label)
			require.False(t, strings.HasPrefix(e.From, "app/"), "%s leaked withdrawn edge %s -> %s", label, e.From, e.To)
			require.False(t, strings.HasPrefix(e.To, "app/"), "%s leaked withdrawn edge %s -> %s", label, e.From, e.To)
		}
	}

	// 1. Symbol search (direct store FTS, symbol bundles, query.Engine, and LIMIT 1 fill).
	ftsAll, err := s.SearchSymbols("QuantumSharedHandler", 20)
	require.NoError(t, err)
	foundAppV2Hit := false
	for _, hit := range ftsAll {
		require.False(t, strings.HasPrefix(hit.NodeID, "app/"), "store.SearchSymbols leaked withdrawn hit %s", hit.NodeID)
		if hit.NodeID == wf.appV2SymbolID {
			foundAppV2Hit = true
		}
	}
	require.True(t, foundAppV2Hit, "prefix-sibling app-v2 missing from store.SearchSymbols")

	ftsLimit1, err := s.SearchSymbols("QuantumSharedHandler", 1)
	require.NoError(t, err)
	require.Len(t, ftsLimit1, 1, "LIMIT 1 must still return live app-v2 row rather than being starved by withdrawn app rows")
	require.Equal(t, wf.appV2SymbolID, ftsLimit1[0].NodeID)

	bundles, err := s.SearchSymbolBundles("QuantumSharedHandler", 20)
	require.NoError(t, err)
	for _, b := range bundles {
		require.NotEqual(t, "app", b.Node.RepoPrefix, "SearchSymbolBundles leaked withdrawn node %s", b.Node.ID)
		assertNoAppEdge("SearchSymbolBundles.InEdges", b.InEdges)
		assertNoAppEdge("SearchSymbolBundles.OutEdges", b.OutEdges)
	}
	require.NotEmpty(t, bundles)

	engSyms := eng.SearchSymbols("QuantumSharedHandler", 10)
	assertNoAppNode("engine.SearchSymbols", engSyms)
	require.True(t, containsNodeID(engSyms, wf.appV2SymbolID))

	ranked := eng.SearchSymbolsRanked("QuantumSharedHandler", 1, query.QueryOptions{}, nil)
	require.Len(t, ranked, 1)
	require.Equal(t, wf.appV2SymbolID, ranked[0].Node.ID)

	// 2. Node lookups (direct ID, context, batch IDs, QualName collision, name/substring with LIMIT, file, all, kind, repo stats/prefixes).
	require.Nil(t, s.GetNode(wf.appSymbolID), "GetNode must not return withdrawn node")
	require.NotNil(t, s.GetNode(wf.appV2SymbolID), "GetNode must still return app-v2 sibling")
	require.NotNil(t, s.GetNode(wf.providerSharedID), "GetNode must still return provider node")

	gotCtx, err := s.GetNodeContext(ctx, wf.appSymbolID)
	require.NoError(t, err)
	require.Nil(t, gotCtx, "GetNodeContext must not return withdrawn node")

	batchNodes := s.GetNodesByIDs([]string{wf.appSymbolID, wf.appV2SymbolID, wf.providerSharedID})
	require.Nil(t, batchNodes[wf.appSymbolID], "GetNodesByIDs leaked withdrawn node")
	require.NotNil(t, batchNodes[wf.appV2SymbolID])
	require.NotNil(t, batchNodes[wf.providerSharedID])

	qualNode := s.GetNodeByQualName("shared.QuantumSharedHandler")
	require.NotNil(t, qualNode, "GetNodeByQualName must skip withdrawn row and find live app-v2 row")
	require.Equal(t, wf.appV2SymbolID, qualNode.ID)

	byName := s.FindNodesByName("QuantumSharedHandler")
	assertNoAppNode("FindNodesByName", byName)
	require.True(t, containsNodeID(byName, wf.appV2SymbolID))

	bySub := s.FindNodesByNameContaining("QuantumSharedHandler", 1)
	require.Len(t, bySub, 1, "FindNodesByNameContaining LIMIT 1 must return live app-v2 row")
	require.Equal(t, wf.appV2SymbolID, bySub[0].ID)

	require.Empty(t, s.GetFileNodes("app/main.go"), "GetFileNodes leaked withdrawn file nodes")
	require.NotEmpty(t, s.GetFileNodes("app-v2/main.go"))

	require.Empty(t, s.GetRepoNodes("app"), "GetRepoNodes leaked withdrawn repo")
	require.NotEmpty(t, s.GetRepoNodes("app-v2"))

	assertNoAppNode("AllNodes", s.AllNodes())
	var funcNodes []*graph.Node
	for n := range s.NodesByKind(graph.KindFunction) {
		funcNodes = append(funcNodes, n)
	}
	assertNoAppNode("NodesByKind", funcNodes)
	require.NotContains(t, s.RepoPrefixes(), "app", "RepoPrefixes leaked withdrawn repo")
	require.Contains(t, s.RepoPrefixes(), "app-v2")
	require.Contains(t, s.RepoPrefixes(), "provider")

	// 3. Edge lookups (cross-repo incoming, cross-repo outgoing, batch, AllEdges, EdgesByKind, BFS, FindUsages).
	inEdges := s.GetInEdges(wf.providerSharedID)
	assertNoAppEdge("GetInEdges(provider/SharedService)", inEdges)
	require.True(t, containsEdgeFrom(inEdges, wf.appV2SymbolID), "live app-v2 caller edge must survive")

	outFromProvider := s.GetOutEdges(wf.providerCallerID)
	assertNoAppEdge("GetOutEdges(provider/CallIntoApp)", outFromProvider)
	require.Empty(t, s.GetOutEdges(wf.appSymbolID), "GetOutEdges on withdrawn node must be empty")

	inBatch := s.GetInEdgesByNodeIDs([]string{wf.providerSharedID, wf.appExtraSymbolID})
	assertNoAppEdge("GetInEdgesByNodeIDs(provider)", inBatch[wf.providerSharedID])
	require.Empty(t, inBatch[wf.appExtraSymbolID])

	outBatch := s.GetOutEdgesByNodeIDs([]string{wf.providerCallerID, wf.appSymbolID, wf.appV2SymbolID})
	assertNoAppEdge("GetOutEdgesByNodeIDs(providerCaller)", outBatch[wf.providerCallerID])
	require.Empty(t, outBatch[wf.appSymbolID])
	require.NotEmpty(t, outBatch[wf.appV2SymbolID])

	assertNoAppEdge("AllEdges", s.AllEdges())
	var crossEdges []*graph.Edge
	for e := range s.EdgesByKind(graph.EdgeCrossRepoCalls) {
		crossEdges = append(crossEdges, e)
	}
	assertNoAppEdge("EdgesByKind", crossEdges)

	bfsHops, err := s.BFS([]string{wf.providerSharedID}, graph.DirectionBackward, []graph.EdgeKind{graph.EdgeCrossRepoCalls, graph.EdgeCalls}, 2, 50)
	require.NoError(t, err)
	foundAppV2BFS := false
	for _, hop := range bfsHops {
		require.False(t, strings.HasPrefix(hop.NodeID, "app/"), "BFS leaked withdrawn node %s", hop.NodeID)
		require.False(t, strings.HasPrefix(hop.ParentID, "app/"), "BFS leaked withdrawn parent %s", hop.ParentID)
		if hop.NodeID == wf.appV2SymbolID {
			foundAppV2BFS = true
		}
	}
	require.True(t, foundAppV2BFS, "BFS must still traverse live app-v2 caller")

	usages := eng.FindUsages(wf.providerSharedID)
	assertNoAppNode("FindUsages.Nodes", usages.Nodes)
	assertNoAppEdge("FindUsages.Edges", usages.Edges)
	require.True(t, containsNodeID(usages.Nodes, wf.appV2SymbolID), "FindUsages must keep live app-v2 caller")

	// 4. Text search (content FTS with LIMIT fill + ScanContent + MultiIndexer trigram grep).
	contentHits, err := s.SearchContent("SharedQuantumToken", "", 1)
	require.NoError(t, err)
	require.Len(t, contentHits, 1, "SearchContent LIMIT 1 must skip withdrawn app rows and return app-v2")
	require.Equal(t, wf.appV2ContentID, contentHits[0].NodeID)

	departingHits, err := s.SearchContent("DepartingOnlyToken", "", 10)
	require.NoError(t, err)
	require.Empty(t, departingHits, "SearchContent leaked withdrawn content row")

	var scannedIDs []string
	require.NoError(t, s.ScanContent("", func(nodeID, filePath, _ string) bool {
		require.False(t, strings.HasPrefix(filePath, "app/"), "ScanContent leaked withdrawn row %s", nodeID)
		scannedIDs = append(scannedIDs, nodeID)
		return true
	}))
	require.Contains(t, scannedIDs, wf.appV2ContentID)

	hasAppContent, err := s.ContentRepoHasRows("app")
	require.NoError(t, err)
	require.False(t, hasAppContent, "ContentRepoHasRows(app) must be false while withdrawn")

	if checkTrigram {
		textHits := wf.mi.GrepText(t.Context(), "SharedQuantumToken", 20)
		require.NotEmpty(t, textHits)
		for _, m := range textHits {
			require.False(t, strings.HasPrefix(m.Path, "app/"), "GrepText leaked withdrawn repo match %s", m.Path)
		}
		require.Empty(t, wf.mi.GrepText(t.Context(), "DepartingOnlyToken", 20), "GrepText leaked withdrawn-only literal")

		reHits, err := wf.mi.GrepRegexp(t.Context(), "SharedQuantumToken", "", 20)
		require.NoError(t, err)
		require.NotEmpty(t, reHits)
		for _, m := range reHits {
			require.False(t, strings.HasPrefix(m.Path, "app/"), "GrepRegexp leaked withdrawn repo match %s", m.Path)
		}
		reDeparting, err := wf.mi.GrepRegexp(t.Context(), "DepartingOnlyToken", "", 20)
		require.NoError(t, err)
		require.Empty(t, reDeparting, "GrepRegexp leaked withdrawn-only regex")
	}
}

func containsNodeID(nodes []*graph.Node, want string) bool {
	for _, n := range nodes {
		if n != nil && n.ID == want {
			return true
		}
	}
	return false
}

func containsEdgeFrom(edges []*graph.Edge, from string) bool {
	for _, e := range edges {
		if e != nil && e.From == from {
			return true
		}
	}
	return false
}

func TestWithdrawnRepoExcludedDuringHeldStartupCleanup(t *testing.T) {
	wf := setupWithdrawnReadFixture(t, true)
	ctx := context.Background()

	// Pin "app", untrack so cleanup is durable and pending, stop cleanup runtime,
	// release pin, and restart with deferred seed retirements (held cleanup window).
	pin := wf.lc.ViewLeases().AcquireBaseCorpus("app")
	require.True(t, pin.OwnerPinned())
	out, err := wf.lc.Untrack(ctx, wf.appRoot)
	if err != nil {
		require.ErrorIs(t, err, ErrRepositoryCleanupPending)
	}
	require.True(t, out.Pending)
	wf.lc.StopRepositoryCleanupForTest()
	pin.Release()
	wf.restart()

	wf.lc.EnableDeferredSeedRetirements()
	require.NoError(t, wf.lc.Seed(ctx))
	// Warm-load surviving sibling repos just like daemon warmup does.
	_, err = wf.mi.ReconcileRepoCtx(ctx, wf.appV2Entry, wf.store.LoadFileMtimes("app-v2"))
	require.NoError(t, err)
	_, err = wf.mi.ReconcileRepoCtx(ctx, wf.providerEntry, wf.store.LoadFileMtimes("provider"))
	require.NoError(t, err)

	wf.assertAppExcludedAndSiblingsVisible(t, true)

	// Releasing held cleanups must finish deleting "app" and permit re-tracking "app".
	wf.lc.ReleaseHeldRepositoryCleanups()
	deadline := time.Now().Add(20 * time.Second)
	for {
		_, graphPresent, gErr := wf.catalog.GetDedicatedGraph(ctx, wf.appGraphID)
		require.NoError(t, gErr)
		entries, jErr := wf.catalog.ListCleanupEntries(ctx)
		require.NoError(t, jErr)
		if !graphPresent && len(entries) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("held cleanup did not converge: graph=%v entries=%+v", graphPresent, entries)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Re-track "app" after purge and confirm fresh rows are visible again.
	reReg, err := wf.lc.Register(ctx, wf.appEntry, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, reReg.CatalogErr)
	reborn := sentinelNode("app", "RebornAfterPurge")
	require.NoError(t, wf.store.AddBatchChecked([]*graph.Node{reborn}, nil))
	require.NotNil(t, wf.store.GetNode(reborn.ID), "re-tracked repository must be readable after cleanup finalized")
}

func TestWithdrawnRepoExcludedDuringLivePendingUntrack(t *testing.T) {
	wf := setupWithdrawnReadFixture(t, true)
	ctx := context.Background()

	// Hold a pinned reader on "app" so live Untrack withdraws it immediately while
	// both its SQLite rows and its MultiIndexer trigram searcher stay in place.
	pin := wf.lc.ViewLeases().AcquireBaseCorpus("app")
	require.True(t, pin.OwnerPinned())
	released := false
	releasePin := func() {
		if !released {
			pin.Release()
			released = true
		}
	}
	t.Cleanup(releasePin)

	out, err := wf.lc.Untrack(ctx, wf.appRoot)
	if err != nil {
		require.ErrorIs(t, err, ErrRepositoryCleanupPending)
	}
	require.True(t, out.Pending)

	wf.assertAppExcludedAndSiblingsVisible(t, true)

	releasePin()
	finishRepositoryCleanup(t, wf.lc, "app")
	require.Nil(t, wf.store.GetNode(wf.appSymbolID))
	require.NotNil(t, wf.store.GetNode(wf.appV2SymbolID))
}

func TestWithdrawnRepoExcludedDuringLegacyUntrackWindow(t *testing.T) {
	wf := setupWithdrawnReadFixture(t, false)
	ctx := context.Background()

	// Hold the SQLite write gate so legacy UntrackRepoChecked hides "app" in
	// MultiIndexer and then pauses before committing the SQLite purge.
	releaseGate, err := wf.store.HoldWriteGate(ctx)
	require.NoError(t, err)
	gateReleased := false
	unlockGate := func() {
		if !gateReleased {
			releaseGate()
			gateReleased = true
		}
	}
	t.Cleanup(unlockGate)

	untrackDone := make(chan error, 1)
	go func() {
		_, _, uErr := wf.mi.UntrackRepoChecked(ctx, "app")
		untrackDone <- uErr
	}()

	deadline := time.Now().Add(10 * time.Second)
	for wf.mi.GetMetadata("app") != nil {
		if time.Now().After(deadline) {
			t.Fatal("legacy UntrackRepoChecked did not hide app before blocking on purge")
		}
		time.Sleep(5 * time.Millisecond)
	}

	wf.assertAppExcludedAndSiblingsVisible(t, true)

	unlockGate()
	require.NoError(t, <-untrackDone)
	require.Nil(t, wf.store.GetNode(wf.appSymbolID))
	require.NotNil(t, wf.store.GetNode(wf.appV2SymbolID))
}

func TestWithdrawnRepoExcludedDuringChunkedBaseDrain(t *testing.T) {
	wf := setupWithdrawnReadFixture(t, true)
	ctx := context.Background()

	// Add >1000 extra base rows to "app" so chunked base drain executes multiple chunks.
	const extraNodes = 1200
	extra := make([]*graph.Node, 0, extraNodes)
	extraEdges := make([]*graph.Edge, 0, extraNodes-1)
	for i := 0; i < extraNodes; i++ {
		id := fmt.Sprintf("app/chunk_%04d.go::ChunkFn%04d", i/20, i)
		extra = append(extra, &graph.Node{
			ID:         id,
			Name:       fmt.Sprintf("ChunkFn%04d", i),
			RepoPrefix: "app",
			FilePath:   fmt.Sprintf("app/chunk_%04d.go", i/20),
			Language:   "go",
			Kind:       graph.KindFunction,
		})
		if i > 0 {
			extraEdges = append(extraEdges, &graph.Edge{
				From:     extra[i-1].ID,
				To:       id,
				Kind:     graph.EdgeCalls,
				FilePath: extra[i-1].FilePath,
				Line:     10 + i,
			})
		}
	}
	require.NoError(t, wf.store.AddBatchChecked(extra, extraEdges))

	pin := wf.lc.ViewLeases().AcquireBaseCorpus("app")
	require.True(t, pin.OwnerPinned())
	out, err := wf.lc.Untrack(ctx, wf.appRoot)
	if err != nil {
		require.ErrorIs(t, err, ErrRepositoryCleanupPending)
	}
	require.True(t, out.Pending)
	wf.lc.StopRepositoryCleanupForTest()
	pin.Release()
	wf.restart()

	wf.lc.EnableDeferredSeedRetirements()
	require.NoError(t, wf.lc.Seed(ctx))
	wf.lc.repositoryCleanupMu.Lock()
	rt := wf.lc.repositoryCleanup
	wf.lc.repositoryCleanupMu.Unlock()
	require.NotNil(t, rt)
	rt.mu.Lock()
	st := rt.states[wf.appGraphID]
	rt.mu.Unlock()
	require.NotNil(t, st)
	select {
	case <-st.waitReady:
	case <-time.After(10 * time.Second):
		t.Fatal("cleanup producers never drained")
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var chunks atomic.Int32
	restore := store_sqlite.SetBaseDrainChunkHookForTest(func(prefix, phase string, count int) {
		if prefix == "app" {
			chunks.Add(1)
			if phase == "unreferenced_nodes" {
				cancel()
			}
		}
	})
	t.Cleanup(restore)

	wf.lc.unholdRepositoryCleanup(wf.appGraphID)
	err = wf.lc.rec.Resume(cancelCtx)
	require.ErrorIs(t, err, context.Canceled)
	restore()
	require.GreaterOrEqual(t, chunks.Load(), int32(2))

	// Mid-drain, some "app" rows have been removed and others still remain in SQLite,
	// yet unscoped reads must see zero "app" rows.
	wf.assertAppExcludedAndSiblingsVisible(t, false)

	// Finish the interrupted cleanup cleanly.
	wf.lc.ReleaseHeldRepositoryCleanups()
	require.NoError(t, wf.lc.rec.Resume(ctx))
	finishRepositoryCleanup(t, wf.lc, "app")
	require.Nil(t, wf.store.GetNode(wf.appSymbolID))
	require.NotNil(t, wf.store.GetNode(wf.appV2SymbolID))
}
