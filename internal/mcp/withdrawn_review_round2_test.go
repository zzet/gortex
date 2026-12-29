//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// TestRound2PinnedRequestSeesWithdrawnRepoThroughDirectSGraphTools verifies that
// tools which previously read s.graph directly honor a pre-withdrawal request's
// AllowingWithdrawn allowance, while post-withdrawal requests still hide the repo.
func TestRound2PinnedRequestSeesWithdrawnRepoThroughDirectSGraphTools(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	gc := &config.GlobalConfig{}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	store, err := store_sqlite.Open(filepath.Join(dir, "round2-direct-sgraph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	alphaDir := t.TempDir()
	alphaMain := filepath.Join(alphaDir, "main.go")
	alphaTest := filepath.Join(alphaDir, "main_test.go")
	require.NoError(t, os.WriteFile(alphaMain, []byte("package alpha\n\nfunc AlphaServe() {\n\tAlphaHelper()\n}\nfunc AlphaHelper() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(alphaTest, []byte("package alpha\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) { AlphaServe() }\n"), 0o644))

	betaDir := t.TempDir()
	betaMain := filepath.Join(betaDir, "main.go")
	require.NoError(t, os.WriteFile(betaMain, []byte("package beta\n\nfunc BetaServe() {}\n"), 0o644))

	reg := testRegistry()
	searchBackend := search.NewSwappable(search.NewSymbolSearcherBackend(store))
	mi := indexer.NewMultiIndexer(store, reg, searchBackend, cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	_, err = mi.TrackRepo(config.RepoEntry{Path: alphaDir, Name: "alpha"})
	require.NoError(t, err)
	_, err = mi.TrackRepo(config.RepoEntry{Path: betaDir, Name: "beta"})
	require.NoError(t, err)

	singleton := indexer.New(store, reg, config.IndexConfig{}, zap.NewNop())
	t.Cleanup(singleton.Close)

	// Stamp parse error metadata onto alpha's file node to exercise fileSyntaxHealth,
	// and ensure alpha has a function/test/call edge for pagerank, review, AST, and dataflow.
	alphaFileNode := store.GetNode("alpha/main.go")
	if alphaFileNode == nil {
		alphaFileNode = &graph.Node{
			ID: "alpha/main.go", Name: "main.go", Kind: graph.KindFile,
			FilePath: "alpha/main.go", RepoPrefix: "alpha", Language: "go",
		}
	}
	if alphaFileNode.Meta == nil {
		alphaFileNode.Meta = map[string]any{}
	}
	alphaFileNode.Meta["has_parse_errors"] = true
	alphaFileNode.Meta["parse_errors"] = 2
	store.AddNode(alphaFileNode)

	eng := query.NewEngine(store)
	eng.SetSearch(searchBackend)
	s := NewServer(eng, store, singleton, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})
	t.Cleanup(func() {
		s.DrainBackground()
		if s.lifecycle != nil {
			_ = s.lifecycle.Close()
		}
	})

	leases := graphview.NewLeaseManager()
	regAlpha, err := leases.RegisterRepositoryOwnerHandle(graphview.RepositoryOwner{
		GraphID: "g-alpha", CheckoutID: "c-alpha", Incarnation: "i-alpha", RepoPrefix: "alpha",
	}, nil)
	require.NoError(t, err)
	require.NoError(t, leases.RegisterRepositoryOwner(graphview.RepositoryOwner{
		GraphID: "g-beta", CheckoutID: "c-beta", Incarnation: "i-beta", RepoPrefix: "beta",
	}))

	// Admit Request A BEFORE withdrawal.
	leaseA := leases.AcquireServingRepositoryRead()
	defer leaseA.Release()
	ctxA := withRequestRepositoryScope(context.Background(), leaseA)

	// Begin withdrawal of alpha and close its serving admission.
	releaseWithdrawal := store.WithdrawRepoPrefix("alpha")
	defer releaseWithdrawal()
	_, err = leases.CloseRepositoryRegistration(regAlpha)
	require.NoError(t, err)

	// Admit Request B AFTER withdrawal.
	leaseB := leases.AcquireServingRepositoryRead()
	defer leaseB.Release()
	ctxB := withRequestRepositoryScope(context.Background(), leaseB)

	// 1. tools_review.go:767 — coverageKnownForDiff / testLangsIndexed
	assert.True(t, s.coverageKnownForDiff(ctxA, "", []string{"alpha/main.go"}),
		"pre-withdrawal request must still observe alpha test languages via coverageKnownForDiff")
	assert.False(t, s.coverageKnownForDiff(ctxB, "", []string{"beta/main.go"}),
		"post-withdrawal request must not observe withdrawn alpha test languages")

	// 2. tools_review.go:1379 — identityEditForSymbol
	_, okA := s.identityEditForSymbol(ctxA, "alpha/main.go::AlphaServe")
	assert.True(t, okA, "pre-withdrawal request must still build identityEditForSymbol for alpha")
	_, okB := s.identityEditForSymbol(ctxB, "alpha/main.go::AlphaServe")
	assert.False(t, okB, "post-withdrawal request must not build identityEditForSymbol for withdrawn alpha")

	// 3. tools_ast.go:168 — buildASTTargets
	targetsA, err := s.buildASTTargets(ctxA, "go", "", nil)
	require.NoError(t, err)
	var pathsA []string
	for _, tgt := range targetsA {
		pathsA = append(pathsA, tgt.GraphPath)
	}
	assert.Contains(t, pathsA, "alpha/main.go", "pre-withdrawal buildASTTargets must include alpha/main.go")

	targetsB, err := s.buildASTTargets(ctxB, "go", "", nil)
	require.NoError(t, err)
	var pathsB []string
	for _, tgt := range targetsB {
		pathsB = append(pathsB, tgt.GraphPath)
	}
	assert.NotContains(t, pathsB, "alpha/main.go", "post-withdrawal buildASTTargets must omit withdrawn alpha/main.go")

	// 4. tools_enhancements.go:4232 — buildIndexHealthBasePayloadCtx
	healthA, err := s.buildIndexHealthBasePayloadCtx(ctxA)
	require.NoError(t, err)
	healthB, err := s.buildIndexHealthBasePayloadCtx(ctxB)
	require.NoError(t, err)
	assert.Greater(t, healthA["node_count"], healthB["node_count"],
		"pre-withdrawal index_health must include alpha nodes while post-withdrawal excludes them")

	// 5. tools_analyze_pagerank.go:177 — handleAnalyzePageRank
	prResA, err := s.handleAnalyzePageRank(ctxA, makeReq("analyze", map[string]any{"kind": "pagerank", "limit": float64(50)}))
	require.NoError(t, err)
	prJSONA, err := json.Marshal(resultJSON(t, prResA))
	require.NoError(t, err)
	assert.Contains(t, string(prJSONA), "alpha/main.go::AlphaServe",
		"pre-withdrawal pagerank must still include alpha symbols")

	prResB, err := s.handleAnalyzePageRank(ctxB, makeReq("analyze", map[string]any{"kind": "pagerank", "limit": float64(50)}))
	require.NoError(t, err)
	prJSONB, err := json.Marshal(resultJSON(t, prResB))
	require.NoError(t, err)
	assert.NotContains(t, string(prJSONB), "alpha/main.go::AlphaServe",
		"post-withdrawal pagerank must exclude withdrawn alpha symbols")

	// 6. Sibling direct s.graph callers: overlayBaseReaderFor, requestSelectedBaseReader, handleTracePath
	assert.NotNil(t, s.overlayBaseReaderFor(ctxA).GetNode("alpha/main.go::AlphaServe"),
		"pre-withdrawal overlayBaseReaderFor must see alpha")
	assert.Nil(t, s.overlayBaseReaderFor(ctxB).GetNode("alpha/main.go::AlphaServe"),
		"post-withdrawal overlayBaseReaderFor must hide alpha")
	assert.NotNil(t, s.requestSelectedBaseReader(ctxA).GetNode("alpha/main.go::AlphaServe"),
		"pre-withdrawal requestSelectedBaseReader must see alpha")
	assert.Nil(t, s.requestSelectedBaseReader(ctxB).GetNode("alpha/main.go::AlphaServe"),
		"post-withdrawal requestSelectedBaseReader must hide alpha")

	tpA, err := s.handleTracePath(ctxA, makeReq("trace_path", map[string]any{
		"source_id": "alpha/main.go::AlphaServe",
		"sink_id":   "alpha/main.go::AlphaHelper",
	}))
	require.NoError(t, err)
	tpJSONA, err := json.Marshal(resultJSON(t, tpA))
	require.NoError(t, err)
	assert.Contains(t, string(tpJSONA), "alpha/main.go::AlphaHelper",
		"pre-withdrawal trace_path must still find paths inside alpha")

	tpB, err := s.handleTracePath(ctxB, makeReq("trace_path", map[string]any{
		"source_id": "alpha/main.go::AlphaServe",
		"sink_id":   "alpha/main.go::AlphaHelper",
	}))
	require.NoError(t, err)
	tpJSONB, err := json.Marshal(resultJSON(t, tpB))
	require.NoError(t, err)
	assert.NotContains(t, string(tpJSONB), `"found":true`,
		"post-withdrawal trace_path must not traverse withdrawn alpha")

	// 7. tools_fileops.go:1033 — fileSyntaxHealth + attachMutationFreshness + handleEditFile
	directHealthA := s.fileSyntaxHealth(ctxA, "alpha/main.go", alphaMain)
	require.NotNil(t, directHealthA, "pre-withdrawal fileSyntaxHealth must still read parse-error stamp from allowed base store")
	assert.Equal(t, false, directHealthA["healthy"])
	assert.Nil(t, s.fileSyntaxHealth(ctxB, "alpha/main.go", alphaMain),
		"post-withdrawal fileSyntaxHealth must hide withdrawn alpha file node")

	freshRespA := map[string]any{}
	s.attachMutationFreshness(ctxA, freshRespA, "alpha/main.go", alphaMain, mutationReindexOutcome{Reindexed: true})
	syntaxFromFreshA, ok := freshRespA["syntax_health"].(map[string]any)
	assert.True(t, ok && syntaxFromFreshA["healthy"] == false,
		"pre-withdrawal attachMutationFreshness must attach syntax_health from allowed base store")
	freshRespB := map[string]any{}
	s.attachMutationFreshness(ctxB, freshRespB, "alpha/main.go", alphaMain, mutationReindexOutcome{Reindexed: true})
	assert.NotContains(t, freshRespB, "syntax_health",
		"post-withdrawal attachMutationFreshness must not attach syntax_health for withdrawn alpha")

	editRespA, err := s.handleEditFile(ctxA, makeReq("edit_file", map[string]any{
		"path":               alphaMain,
		"old_string":         "func AlphaHelper() {}",
		"new_string":         "func AlphaHelper() {",
		"allow_parse_errors": true,
	}))
	require.NoError(t, err)
	editJSONA := resultJSON(t, editRespA)
	require.Equal(t, "applied", editJSONA["status"])
	fileViewA, ok := editJSONA["file_view"].(map[string]any)
	require.True(t, ok, "pre-withdrawal edit_file must produce file_view projection (got %v)", editJSONA)
	assert.Equal(t, "projected", fileViewA["state"],
		"pre-withdrawal edit_file must project via pickIndexerForPathForCtx rather than parser_unavailable")
	assert.Equal(t, "parse_errors", editJSONA["file_reason"])
}

// TestRound2HybridBackendAllowingWithdrawnRelaxesVectorChannel verifies that
// HybridBackend.AllowingWithdrawnRepos relaxes both the text channel AND the
// delegated vector channel so pre-withdrawal semantic searches stay coherent.
func TestRound2HybridBackendAllowingWithdrawnRelaxesVectorChannel(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "round2-hybrid-vector.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "alpha/a.go::AlphaVec", Name: "AlphaVec", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha"},
		{ID: "beta/b.go::BetaVec", Name: "BetaVec", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
	}, nil))
	require.NoError(t, store.UpsertEmbedding("alpha/a.go::AlphaVec", []float32{1, 0, 0}))
	require.NoError(t, store.UpsertEmbedding("beta/b.go::BetaVec", []float32{0, 1, 0}))

	filteredVec := graph.WithWithdrawnRepoFilterVectorSearcher(store)
	vecBackend := search.NewDelegatedVector(3, filteredVec, 2, 0)
	textBackend := search.NewSymbolSearcherBackend(store)
	hybrid := search.NewHybrid(textBackend, vecBackend, fixedQueryEmbedder{vec: []float32{1, 0, 0}})
	sw := search.NewSwappable(hybrid)

	release := store.WithdrawRepoPrefix("alpha")
	defer release()

	// Filtered hybrid excludes alpha from the vector channel.
	vecFiltered, _ := sw.VectorChannelOnly("alpha query", 10)
	assert.NotContains(t, vecFiltered, "alpha/a.go::AlphaVec", "filtered vector channel must exclude withdrawn alpha")
	assert.Contains(t, vecFiltered, "beta/b.go::BetaVec")

	// AllowingWithdrawnRepos("alpha") must relax the vector channel as well.
	allowed := search.AllowingWithdrawnBackend(sw, "alpha")
	vco, ok := allowed.(interface {
		VectorChannelOnly(string, int) ([]string, search.ChannelTimings)
	})
	require.True(t, ok, "allowed hybrid backend must keep VectorChannelOnly")
	vecAllowed, _ := vco.VectorChannelOnly("alpha query", 10)
	assert.Contains(t, vecAllowed, "alpha/a.go::AlphaVec",
		"HybridBackend.AllowingWithdrawnRepos must relax the vector channel as well as text")

	// Verify SearchChannels on the allowed hybrid also returns alpha's vector ID.
	cs, ok := allowed.(search.ChannelSearcher)
	require.True(t, ok)
	_, chVec := cs.SearchChannels("alpha query", 10)
	assert.Contains(t, chVec, "alpha/a.go::AlphaVec")
}

// TestRound2WrapperReadersPropagateWithdrawnAllowance verifies that
// contractCoreEdges (including all capability variants) and the contract
// composedReader propagate AllowingWithdrawnRepos even if composed before
// withdrawal started.
func TestRound2WrapperReadersPropagateWithdrawnAllowance(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "round2-wrappers.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "alpha/a.go::AlphaFn", Name: "AlphaFn", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha"},
		{ID: "alpha/a.go::AlphaCallee", Name: "AlphaCallee", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha"},
		{ID: "alpha/c.yaml::AlphaContract", Name: "AlphaContract", Kind: graph.KindContract, FilePath: "alpha/c.yaml", RepoPrefix: "alpha"},
		{ID: "beta/b.go::BetaFn", Name: "BetaFn", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
	}, []*graph.Edge{
		{From: "alpha/a.go::AlphaFn", To: "alpha/a.go::AlphaCallee", Kind: graph.EdgeCalls},
		{From: "alpha/a.go::AlphaFn", To: "alpha/c.yaml::AlphaContract", Kind: graph.EdgeProvides},
	}))

	serving := store.WithWithdrawnFilter()
	releaseAlpha := store.WithdrawRepoPrefix("alpha")
	defer releaseAlpha()
	releaseBeta := store.WithdrawRepoPrefix("beta")
	defer releaseBeta()

	// 1. Direct contractCoreEdges wrapper over SQLite serving handle.
	wrapped := newContractCoreEdges(serving, context.Background(), nil)
	assert.Nil(t, wrapped.GetNode("alpha/a.go::AlphaFn"), "filtered contractCoreEdges must hide withdrawn alpha")

	allowedWrapped := graph.AllowingWithdrawnReader(wrapped, "alpha")
	assert.IsType(t, wrapped, allowedWrapped, "AllowingWithdrawnReader must preserve contractCoreEdges capability variant")
	assert.NotNil(t, allowedWrapped.GetNode("alpha/a.go::AlphaFn"),
		"contractCoreEdges.AllowingWithdrawnRepos must expose allowed withdrawn alpha")
	assert.Nil(t, allowedWrapped.GetNode("beta/b.go::BetaFn"),
		"contractCoreEdges.AllowingWithdrawnRepos must still hide non-allowed withdrawn beta")
	// Core call edge survives while contract edge remains filtered.
	outs := allowedWrapped.GetOutEdges("alpha/a.go::AlphaFn")
	require.Len(t, outs, 1)
	assert.Equal(t, "alpha/a.go::AlphaCallee", outs[0].To)

	// 2. Contract composedReader memoized BEFORE withdrawal begins, then queried
	//    again through s.readerFor(ctx) AFTER withdrawal begins on a pre-admitted request.
	releaseAlpha()
	releaseBeta()

	eng := query.NewEngine(store)
	s := NewServer(eng, store, nil, nil, zap.NewNop(), nil)
	t.Cleanup(s.DrainBackground)

	leases := graphview.NewLeaseManager()
	regAlpha, err := leases.RegisterRepositoryOwnerHandle(graphview.RepositoryOwner{
		GraphID: "g-alpha", CheckoutID: "c-alpha", Incarnation: "i-alpha", RepoPrefix: "alpha",
	}, nil)
	require.NoError(t, err)

	leaseA := leases.AcquireServingRepositoryRead()
	defer leaseA.Release()

	analysisGraph := graph.New()
	binding := &contractAnalysisContext{
		graph: analysisGraph,
		views: map[string]*graphview.ContractAnalysisView{"alpha": {}},
	}
	binding.lazyOnce.Do(func() {})
	binding.graphOnce.Do(func() {}) // mark graph already initialized

	ctxA := withRequestRepositoryScope(context.Background(), leaseA)
	ctxA = withContractAnalysisContext(ctxA, binding)
	ctxA = context.WithValue(ctxA, contractConsumerContextKey{}, &contractConsumerStatus{navigate: true})

	// Step 1 (before withdrawal): memoizes binding.composed over s.graph.
	rBefore := s.readerFor(ctxA)
	require.NotNil(t, rBefore.GetNode("alpha/a.go::AlphaFn"))

	// Step 2: withdraw alpha mid-request.
	releaseAlpha2 := store.WithdrawRepoPrefix("alpha")
	defer releaseAlpha2()
	_, err = leases.CloseRepositoryRegistration(regAlpha)
	require.NoError(t, err)

	// Step 3: same pre-admitted request calls s.readerFor(ctxA) again.
	rAfter := s.readerFor(ctxA)
	assert.NotNil(t, rAfter.GetNode("alpha/a.go::AlphaFn"),
		"memoized contract composedReader must still allow pre-admitted withdrawn alpha")
	assert.NotEmpty(t, rAfter.GetOutEdges("alpha/a.go::AlphaFn"),
		"memoized contract composedReader must still expose edges for pre-admitted withdrawn alpha")
}

// TestRound2SymbolAnchorMigrationReadsRawUnfilteredGraph verifies that
// MigrateSymbolAnchors / symbolAnchorRewriter reads raw unfiltered rows so an
// ambiguous anchor across a temporarily withdrawn repo is never silently
// rewritten to the remaining sibling repo.
func TestRound2SymbolAnchorMigrationReadsRawUnfilteredGraph(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "round2-anchor-migration.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "alpha/internal/foo.go::Bar", Kind: graph.KindFunction, Name: "Bar", FilePath: "alpha/internal/foo.go", RepoPrefix: "alpha"},
		{ID: "beta/internal/foo.go::Bar", Kind: graph.KindFunction, Name: "Bar", FilePath: "beta/internal/foo.go", RepoPrefix: "beta"},
	}, nil))

	sidecar, err := persistence.OpenSidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sidecar.Close() })

	eng := query.NewEngine(store)
	srv := NewServer(eng, store, nil, nil, zap.NewNop(), nil)
	t.Cleanup(srv.DrainBackground)
	srv.memories = newMemoryManagerFromSidecar(sidecar, "repo-key", "", nil)
	srv.notes = newNotesManagerFromSidecar(sidecar, "repo-key", "", nil)

	require.NoError(t, sidecar.UpsertMemory("repo-key", persistence.MemoryEntry{
		ID: "m1", Body: "ambiguous note", SymbolIDs: []string{"internal/foo.go::Bar"},
	}))
	srv.memories.reload()

	// Temporarily withdraw alpha before running one-time anchor migration.
	release := store.WithdrawRepoPrefix("alpha")
	defer release()

	srv.MigrateSymbolAnchors(zap.NewNop())

	rows, err := sidecar.LoadMemoriesRows("repo-key")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, []string{"internal/foo.go::Bar"}, rows[0].SymbolIDs,
		"MigrateSymbolAnchors must read raw rows so a temporarily withdrawn repo never turns an ambiguous anchor into a wrong rewrite")
}

// TestRound2ContractCoreExclusionCachePartitionsByFilterAndAllowance verifies
// that a filtered handle's cached contract-owned ID set never poisons a raw or
// AllowingWithdrawn handle (and vice versa).
func TestRound2ContractCoreExclusionCachePartitionsByFilterAndAllowance(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "round2-contract-exclusions.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "alpha/c.yaml::AlphaContract", Kind: graph.KindContract, Name: "AlphaContract", FilePath: "alpha/c.yaml", RepoPrefix: "alpha"},
		{ID: "beta/c.yaml::BetaContract", Kind: graph.KindContract, Name: "BetaContract", FilePath: "beta/c.yaml", RepoPrefix: "beta"},
	}, nil))

	release := store.WithdrawRepoPrefix("alpha")
	defer release()

	serving := store.WithWithdrawnFilter()
	allowing := serving.AllowingWithdrawn("alpha")
	cache := newContractCoreExclusionCache(contractCoreExclusionLimit)
	ctx := context.Background()

	// Warm cache twice (builds on second sighting) via filtered serving handle.
	_, _, err = cache.owned(ctx, serving)
	require.NoError(t, err)
	filteredSet, _, err := cache.owned(ctx, serving)
	require.NoError(t, err)
	require.NotNil(t, filteredSet)
	assert.NotContains(t, filteredSet, "alpha/c.yaml::AlphaContract", "filtered handle excludes alpha contract")
	assert.Contains(t, filteredSet, "beta/c.yaml::BetaContract")

	// Raw unfiltered handle must NOT be poisoned by filtered entry.
	_, _, err = cache.owned(ctx, store)
	require.NoError(t, err)
	rawSet, _, err := cache.owned(ctx, store)
	require.NoError(t, err)
	require.NotNil(t, rawSet)
	assert.Contains(t, rawSet, "alpha/c.yaml::AlphaContract", "raw handle must see alpha contract")
	assert.Contains(t, rawSet, "beta/c.yaml::BetaContract")

	// AllowingWithdrawn("alpha") handle must ALSO see alpha contract (and not be poisoned by filtered).
	_, _, err = cache.owned(ctx, allowing)
	require.NoError(t, err)
	allowSet, _, err := cache.owned(ctx, allowing)
	require.NoError(t, err)
	require.NotNil(t, allowSet)
	assert.Contains(t, allowSet, "alpha/c.yaml::AlphaContract", "AllowingWithdrawn handle must see alpha contract")
	assert.Contains(t, allowSet, "beta/c.yaml::BetaContract")
}

// TestRound2SymbolPageCursorInvalidatesOnWithdrawal verifies that a symbol
// pagination cursor issued before a repository withdrawal (or with a broader
// pre-withdrawal allowance) refuses continuation instead of replaying pages
// containing withdrawn rows.
func TestRound2SymbolPageCursorInvalidatesOnWithdrawal(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "round2-symbol-cursor.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	var nodes []*graph.Node
	var ftsAlpha, ftsBeta []graph.SymbolFTSItem
	for i := range 6 {
		aID := fmt.Sprintf("alpha/f%d.go::CursorNeedle%d", i, i)
		bID := fmt.Sprintf("beta/f%d.go::CursorNeedle%d", i, i)
		nodes = append(nodes,
			&graph.Node{ID: aID, Name: fmt.Sprintf("CursorNeedle%d", i), Kind: graph.KindFunction, FilePath: fmt.Sprintf("alpha/f%d.go", i), RepoPrefix: "alpha", Language: "go", StartLine: 1},
			&graph.Node{ID: bID, Name: fmt.Sprintf("CursorNeedle%d", i), Kind: graph.KindFunction, FilePath: fmt.Sprintf("beta/f%d.go", i), RepoPrefix: "beta", Language: "go", StartLine: 1},
		)
		ftsAlpha = append(ftsAlpha, graph.SymbolFTSItem{NodeID: aID, Tokens: fmt.Sprintf("CursorNeedle%d cursorneedle", i)})
		ftsBeta = append(ftsBeta, graph.SymbolFTSItem{NodeID: bID, Tokens: fmt.Sprintf("CursorNeedle%d cursorneedle", i)})
	}
	require.NoError(t, store.AddBatchChecked(nodes, nil))
	require.NoError(t, store.BulkUpsertSymbolFTS("alpha", ftsAlpha))
	require.NoError(t, store.BulkUpsertSymbolFTS("beta", ftsBeta))

	eng := query.NewEngine(store)
	eng.SetSearch(search.NewSymbolSearcherBackend(store))
	eng.SetRerank(nil)
	srv := NewServer(eng, store, nil, nil, zap.NewNop(), nil)
	t.Cleanup(srv.DrainBackground)

	call := func(ctx context.Context, cursor string) (*mcplib.CallToolResult, error) {
		req := mcplib.CallToolRequest{}
		req.Params.Name = "search_symbols"
		req.Params.Arguments = map[string]any{"query": "cursorneedle", "limit": 2, "cursor": cursor, "max_bytes": 0}
		return srv.handleSearchSymbols(ctx, req)
	}

	// Case 1: Page 0 built BEFORE withdrawal; continuation arrives AFTER withdrawal.
	first, err := call(context.Background(), "")
	require.NoError(t, err)
	require.False(t, first.IsError)
	body1 := resultJSON(t, first)
	cursor1, _ := body1["next_cursor"].(string)
	require.NotEmpty(t, cursor1, "expected multi-page search to return next_cursor")

	release := store.WithdrawRepoPrefix("alpha")
	defer release()

	cont, err := call(context.Background(), cursor1)
	require.NoError(t, err)
	require.True(t, cont.IsError, "symbol cursor built before withdrawal must be rejected after withdrawal instead of replaying stale pages")

	// Case 2: Page 0 built DURING withdrawal by a pre-admitted request (allowing alpha);
	// continuation arrives from a post-withdrawal request (not allowing alpha) at the SAME epoch.
	leases := graphview.NewLeaseManager()
	regAlpha, err := leases.RegisterRepositoryOwnerHandle(graphview.RepositoryOwner{
		GraphID: "g-alpha", CheckoutID: "c-alpha", Incarnation: "i-alpha", RepoPrefix: "alpha",
	}, nil)
	require.NoError(t, err)
	require.NoError(t, leases.RegisterRepositoryOwner(graphview.RepositoryOwner{
		GraphID: "g-beta", CheckoutID: "c-beta", Incarnation: "i-beta", RepoPrefix: "beta",
	}))
	leaseAllowed := leases.AcquireServingRepositoryRead()
	defer leaseAllowed.Release()
	_, err = leases.CloseRepositoryRegistration(regAlpha)
	require.NoError(t, err)
	leasePost := leases.AcquireServingRepositoryRead()
	defer leasePost.Release()

	ctxAllowed := withRequestRepositoryScope(context.Background(), leaseAllowed)
	ctxPost := withRequestRepositoryScope(context.Background(), leasePost)

	firstAllowed, err := call(ctxAllowed, "")
	require.NoError(t, err)
	require.False(t, firstAllowed.IsError)
	cursorAllowed, _ := resultJSON(t, firstAllowed)["next_cursor"].(string)
	require.NotEmpty(t, cursorAllowed)

	contPost, err := call(ctxPost, cursorAllowed)
	require.NoError(t, err)
	require.True(t, contPost.IsError,
		"symbol cursor built under an AllowingWithdrawn lease must be rejected by a post-withdrawal request at the same epoch")
}

// TestRound2DerivedViewBatchReusesWarmFTSRankerAndFiltersBaseDuringWithdrawal
// verifies that a derived-generation view search during an active withdrawal
// reuses the warmed raw FTSRanker (via SymbolSearchCoreKey keeping raw core
// key for derived generations) while a mixed [derived, base] batch still
// filters withdrawn base rows accurately.
func TestRound2DerivedViewBatchReusesWarmFTSRankerAndFiltersBaseDuringWithdrawal(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "round2-fts-ranker.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "alpha/a.go::SharedToken", Name: "SharedToken", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha"},
		{ID: "beta/b.go::SharedToken", Name: "SharedToken", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
	}, nil))
	require.NoError(t, store.BulkUpsertSymbolFTS("alpha", []graph.SymbolFTSItem{{NodeID: "alpha/a.go::SharedToken", Tokens: "sharedtoken alpha"}}))
	require.NoError(t, store.BulkUpsertSymbolFTS("beta", []graph.SymbolFTSItem{{NodeID: "beta/b.go::SharedToken", Tokens: "sharedtoken beta"}}))

	gen1 := store.AtGeneration(1)
	require.NoError(t, gen1.AddBatchChecked([]*graph.Node{
		{ID: "beta/b.go::DerivedShared", Name: "DerivedShared", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta"},
	}, nil))
	require.NoError(t, gen1.BulkUpsertSymbolFTS("beta", []graph.SymbolFTSItem{{NodeID: "beta/b.go::DerivedShared", Tokens: "sharedtoken derived"}}))

	// Warm the shared per-core FTSRanker using the raw store handle (as WarmRoute does).
	rawGen1Backend := search.NewSymbolSearcherBackend(gen1)
	beforeRanked := search.FTSRankedGenerations()
	resWarm, handled, err := rawGen1Backend.SearchViewBatchContextErr(context.Background(), "sharedtoken", nil, []search.Backend{rawGen1Backend}, 10)
	require.NoError(t, err)
	require.True(t, handled)
	require.Len(t, resWarm, 1)
	require.Greater(t, search.FTSRankedGenerations(), beforeRanked, "warm search must hit the in-memory FTSRanker")

	// Now withdraw alpha and verify:
	// 1) A derived-generation filtered handle shares the exact raw core key and
	//    still uses the warm FTSRanker (not a cold second ranker).
	// 2) A mixed [derived, base] filtered batch still filters withdrawn alpha out of gen 0.
	release := store.WithdrawRepoPrefix("alpha")
	defer release()

	servingGen1 := store.WithWithdrawnFilter().AtGeneration(1)
	assert.Equal(t, store.SymbolSearchCoreKey(), servingGen1.SymbolSearchCoreKey())

	servingGen1Backend := search.NewSymbolSearcherBackend(servingGen1)
	servingGen0Backend := search.NewSymbolSearcherBackend(store)
	beforeMixed := search.FTSRankedGenerations()
	mixed, handled, err := servingGen1Backend.SearchViewBatchContextErr(
		context.Background(), "sharedtoken", nil, []search.Backend{servingGen1Backend, servingGen0Backend}, 10,
	)
	require.NoError(t, err)
	require.True(t, handled)
	require.Len(t, mixed, 2)
	assert.Greater(t, search.FTSRankedGenerations(), beforeMixed, "derived generation must keep using warm shared FTSRanker during withdrawal")

	var gen0IDs []string
	for _, r := range mixed[1] {
		gen0IDs = append(gen0IDs, r.ID)
	}
	assert.Contains(t, gen0IDs, "beta/b.go::SharedToken")
	assert.NotContains(t, gen0IDs, "alpha/a.go::SharedToken",
		"gen 0 in a mixed [derived, base] batch must still exclude withdrawn alpha even when shared FTSRanker was warmed from raw store")
}
