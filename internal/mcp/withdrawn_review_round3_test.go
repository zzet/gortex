//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// nativeAnalyticsSQLiteStore wraps *store_sqlite.Store and implements
// graph.ComponentFinder and graph.KCorer by delegating to analysis.Compute*
// over the wrapped SQLite handle (preserving withdrawal filtering and
// AllowingWithdrawn semantics via its own concrete type).
type nativeAnalyticsSQLiteStore struct {
	*store_sqlite.Store
	wccCalls *int
	sccCalls *int
	kcCalls  *int
}

func (n *nativeAnalyticsSQLiteStore) WithWithdrawnRepoFilter() graph.Store {
	return &nativeAnalyticsSQLiteStore{
		Store:    n.WithWithdrawnFilter(),
		wccCalls: n.wccCalls,
		sccCalls: n.sccCalls,
		kcCalls:  n.kcCalls,
	}
}

func (n *nativeAnalyticsSQLiteStore) WithWithdrawnRepoFilterReader() graph.Reader {
	return n.WithWithdrawnRepoFilter()
}

func (n *nativeAnalyticsSQLiteStore) AllowingWithdrawnStore(prefixes ...string) graph.Store {
	return &nativeAnalyticsSQLiteStore{
		Store:    n.AllowingWithdrawn(prefixes...),
		wccCalls: n.wccCalls,
		sccCalls: n.sccCalls,
		kcCalls:  n.kcCalls,
	}
}

func (n *nativeAnalyticsSQLiteStore) AllowingWithdrawnRepos(prefixes ...string) graph.Reader {
	return n.AllowingWithdrawnStore(prefixes...)
}

func (n *nativeAnalyticsSQLiteStore) UnfilteredStore() graph.Store {
	return &nativeAnalyticsSQLiteStore{
		Store:    n.Unfiltered(),
		wccCalls: n.wccCalls,
		sccCalls: n.sccCalls,
		kcCalls:  n.kcCalls,
	}
}

func (n *nativeAnalyticsSQLiteStore) WeaklyConnectedComponents(opts graph.ComponentOpts) ([]graph.ComponentHit, error) {
	if n.wccCalls != nil {
		*n.wccCalls++
	}
	comps := analysis.ComputeWCC(n.Store, analysis.ComponentOptions{
		NodeKinds: opts.NodeKinds,
		EdgeKinds: opts.EdgeKinds,
	})
	var hits []graph.ComponentHit
	for _, c := range comps {
		for _, id := range c.Members {
			hits = append(hits, graph.ComponentHit{NodeID: id, ComponentID: int64(c.ID)})
		}
	}
	return hits, nil
}

func (n *nativeAnalyticsSQLiteStore) StronglyConnectedComponents(opts graph.ComponentOpts) ([]graph.ComponentHit, error) {
	if n.sccCalls != nil {
		*n.sccCalls++
	}
	comps := analysis.ComputeSCC(n.Store, analysis.ComponentOptions{
		NodeKinds: opts.NodeKinds,
		EdgeKinds: opts.EdgeKinds,
	})
	var hits []graph.ComponentHit
	for _, c := range comps {
		for _, id := range c.Members {
			hits = append(hits, graph.ComponentHit{NodeID: id, ComponentID: int64(c.ID)})
		}
	}
	return hits, nil
}

func (n *nativeAnalyticsSQLiteStore) KCoreDecomposition(opts graph.KCoreOpts) ([]graph.KCoreHit, error) {
	if n.kcCalls != nil {
		*n.kcCalls++
	}
	res := analysis.ComputeKCore(n.Store, analysis.KCoreOptions{
		NodeKinds: opts.NodeKinds,
		EdgeKinds: opts.EdgeKinds,
	})
	hits := make([]graph.KCoreHit, len(res))
	for i, r := range res {
		hits[i] = graph.KCoreHit{NodeID: r.NodeID, KDegree: int64(r.KDegree)}
	}
	return hits, nil
}

// TestRound3AdmittedAnalyzeComponentsAndKCoreSeeWithdrawnRepo verifies that
// runComponents (wcc/scc) and runKCore keep visibility for pre-withdrawal
// admitted requests across BOTH the engine-native backendStoreFor path and the
// in-process readerFor fallback path, while post-withdrawal requests exclude
// the withdrawn repository.
func TestRound3AdmittedAnalyzeComponentsAndKCoreSeeWithdrawnRepo(t *testing.T) {
	for _, mode := range []string{"native", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			sqlStore, err := store_sqlite.Open(filepath.Join(dir, mode+".sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = sqlStore.Close() })

			// Build two mutually-connected cycles so WCC, SCC, and KCore all
			// surface both alpha and beta cleanly.
			require.NoError(t, sqlStore.AddBatchChecked([]*graph.Node{
				{ID: "alpha/a.go::Alpha1", Name: "Alpha1", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha", Language: "go"},
				{ID: "alpha/a.go::Alpha2", Name: "Alpha2", Kind: graph.KindFunction, FilePath: "alpha/a.go", RepoPrefix: "alpha", Language: "go"},
				{ID: "beta/b.go::Beta1", Name: "Beta1", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta", Language: "go"},
				{ID: "beta/b.go::Beta2", Name: "Beta2", Kind: graph.KindFunction, FilePath: "beta/b.go", RepoPrefix: "beta", Language: "go"},
			}, []*graph.Edge{
				{From: "alpha/a.go::Alpha1", To: "alpha/a.go::Alpha2", Kind: graph.EdgeCalls, FilePath: "alpha/a.go", Line: 10},
				{From: "alpha/a.go::Alpha2", To: "alpha/a.go::Alpha1", Kind: graph.EdgeCalls, FilePath: "alpha/a.go", Line: 20},
				{From: "beta/b.go::Beta1", To: "beta/b.go::Beta2", Kind: graph.EdgeCalls, FilePath: "beta/b.go", Line: 10},
				{From: "beta/b.go::Beta2", To: "beta/b.go::Beta1", Kind: graph.EdgeCalls, FilePath: "beta/b.go", Line: 20},
			}))

			var g graph.Store = sqlStore
			var wccCalls, sccCalls, kcCalls int
			if mode == "native" {
				g = &nativeAnalyticsSQLiteStore{
					Store:    sqlStore,
					wccCalls: &wccCalls,
					sccCalls: &sccCalls,
					kcCalls:  &kcCalls,
				}
			}

			eng := query.NewEngine(g)
			s := NewServer(eng, g, nil, nil, zap.NewNop(), nil)
			t.Cleanup(s.DrainBackground)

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

			// Withdraw alpha and close its serving admission.
			release := sqlStore.WithdrawRepoPrefix("alpha")
			defer release()
			_, err = leases.CloseRepositoryRegistration(regAlpha)
			require.NoError(t, err)

			// Admit Request B AFTER withdrawal.
			leaseB := leases.AcquireServingRepositoryRead()
			defer leaseB.Release()
			ctxB := withRequestRepositoryScope(context.Background(), leaseB)

			hasMember := func(comps []analysis.ComponentResult, id string) bool {
				for _, c := range comps {
					for _, m := range c.Members {
						if m == id {
							return true
						}
					}
				}
				return false
			}
			hasKCore := func(hits []graph.KCoreHit, id string) bool {
				for _, h := range hits {
					if h.NodeID == id {
						return true
					}
				}
				return false
			}

			// WCC
			wccA := s.runComponents(ctxA, false, analysis.ComponentOptions{MinSize: 2})
			assert.True(t, hasMember(wccA, "alpha/a.go::Alpha1"), "%s WCC: admitted request must see withdrawn alpha", mode)
			assert.True(t, hasMember(wccA, "beta/b.go::Beta1"))

			wccB := s.runComponents(ctxB, false, analysis.ComponentOptions{MinSize: 2})
			assert.False(t, hasMember(wccB, "alpha/a.go::Alpha1"), "%s WCC: post-withdrawal request must hide alpha", mode)
			assert.True(t, hasMember(wccB, "beta/b.go::Beta1"))

			// SCC
			sccA := s.runComponents(ctxA, true, analysis.ComponentOptions{MinSize: 2})
			assert.True(t, hasMember(sccA, "alpha/a.go::Alpha1"), "%s SCC: admitted request must see withdrawn alpha", mode)
			assert.True(t, hasMember(sccA, "beta/b.go::Beta1"))

			sccB := s.runComponents(ctxB, true, analysis.ComponentOptions{MinSize: 2})
			assert.False(t, hasMember(sccB, "alpha/a.go::Alpha1"), "%s SCC: post-withdrawal request must hide alpha", mode)
			assert.True(t, hasMember(sccB, "beta/b.go::Beta1"))

			// KCore
			kcA := s.runKCore(ctxA, graph.KCoreOpts{})
			assert.True(t, hasKCore(kcA, "alpha/a.go::Alpha1"), "%s kcore: admitted request must see withdrawn alpha", mode)
			assert.True(t, hasKCore(kcA, "beta/b.go::Beta1"))

			kcB := s.runKCore(ctxB, graph.KCoreOpts{})
			assert.False(t, hasKCore(kcB, "alpha/a.go::Alpha1"), "%s kcore: post-withdrawal request must hide alpha", mode)
			assert.True(t, hasKCore(kcB, "beta/b.go::Beta1"))

			if mode == "native" {
				assert.Equal(t, 2, wccCalls, "native mode must exercise ComponentFinder.WeaklyConnectedComponents")
				assert.Equal(t, 2, sccCalls, "native mode must exercise ComponentFinder.StronglyConnectedComponents")
				assert.Equal(t, 2, kcCalls, "native mode must exercise KCorer.KCoreDecomposition")
			}
		})
	}
}

// TestRound3AdmittedCompareWithOverlayNoSpuriousDeltaForWithdrawnRepo verifies
// that compare_with_overlay aligns its base engine with its overlay view for
// requests admitted before withdrawal so the withdrawn repository is not
// reported as spurious added or removed IDs.
func TestRound3AdmittedCompareWithOverlayNoSpuriousDeltaForWithdrawnRepo(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	gc := &config.GlobalConfig{}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	sqlStore, err := store_sqlite.Open(filepath.Join(dir, "overlay-diff-withdrawn.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlStore.Close() })

	alphaDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(alphaDir, "target.go"), []byte("package alpha\n\nfunc AlphaTarget() {}\nfunc AlphaCaller() { AlphaTarget() }\n"), 0o644))
	betaDir := t.TempDir()
	betaMain := filepath.Join(betaDir, "main.go")
	require.NoError(t, os.WriteFile(betaMain, []byte("package beta\n\nfunc BetaOnly() {}\n"), 0o644))

	reg := testRegistry()
	searchBackend := search.NewSwappable(search.NewSymbolSearcherBackend(sqlStore))
	mi := indexer.NewMultiIndexer(sqlStore, reg, searchBackend, cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	_, err = mi.TrackRepo(config.RepoEntry{Path: alphaDir, Name: "alpha"})
	require.NoError(t, err)
	_, err = mi.TrackRepo(config.RepoEntry{Path: betaDir, Name: "beta"})
	require.NoError(t, err)

	eng := query.NewEngine(sqlStore)
	eng.SetSearch(searchBackend)
	s := NewServer(eng, sqlStore, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})
	t.Cleanup(func() {
		s.DrainBackground()
		if s.lifecycle != nil {
			_ = s.lifecycle.Close()
		}
	})
	overlays := daemon.NewOverlayManager(time.Minute)
	s.SetOverlayManager(overlays)

	const sessionID = "admitted-overlay-diff-session"
	require.NoError(t, overlays.RegisterWithID(sessionID, ""))
	// Push an overlay editing an unrelated file in beta so overlay view is active
	// without modifying alpha/target.go at all.
	require.NoError(t, overlays.Push(sessionID, daemon.OverlayFile{
		Path:    betaMain,
		Content: "package beta\n\nfunc BetaOnly() {}\nfunc BetaExtra() {}\n",
	}, nil))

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
	ctxA := WithSessionID(withRequestRepositoryScope(context.Background(), leaseA), sessionID)

	// Withdraw alpha and close its serving admission.
	release := sqlStore.WithdrawRepoPrefix("alpha")
	defer release()
	_, err = leases.CloseRepositoryRegistration(regAlpha)
	require.NoError(t, err)

	// Admit Request B AFTER withdrawal.
	leaseB := leases.AcquireServingRepositoryRead()
	defer leaseB.Release()
	ctxB := WithSessionID(withRequestRepositoryScope(context.Background(), leaseB), sessionID)

	req := mcplib.CallToolRequest{}
	req.Params.Name = "compare_with_overlay"
	req.Params.Arguments = map[string]any{
		"kind": "get_callers",
		"id":   "alpha/target.go::AlphaTarget",
	}

	// Admitted request A: BOTH base and overlay see AlphaCaller -> common has
	// AlphaCaller and delta reports ZERO spurious added or removed IDs.
	resA, err := s.handleCompareWithOverlay(ctxA, req)
	require.NoError(t, err)
	require.False(t, resA.IsError, resultText(resA))
	var payloadA struct {
		Base    []string `json:"base"`
		Overlay []string `json:"overlay"`
		Delta   struct {
			Added   []string `json:"added"`
			Removed []string `json:"removed"`
			Common  []string `json:"common"`
		} `json:"delta"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(resA)), &payloadA))
	assert.Contains(t, payloadA.Base, "alpha/target.go::AlphaCaller", "admitted base side must see withdrawn alpha")
	assert.Contains(t, payloadA.Overlay, "alpha/target.go::AlphaCaller", "admitted overlay side must see withdrawn alpha")
	assert.Contains(t, payloadA.Delta.Common, "alpha/target.go::AlphaCaller")
	assert.Empty(t, payloadA.Delta.Added, "admitted compare_with_overlay must not report spurious added IDs for withdrawn repo")
	assert.Empty(t, payloadA.Delta.Removed, "admitted compare_with_overlay must not report spurious removed IDs for withdrawn repo")

	// Post-withdrawal request B: NEITHER base nor overlay sees alpha.
	resB, err := s.handleCompareWithOverlay(ctxB, req)
	require.NoError(t, err)
	require.False(t, resB.IsError, resultText(resB))
	var payloadB struct {
		Base    []string `json:"base"`
		Overlay []string `json:"overlay"`
		Delta   struct {
			Added   []string `json:"added"`
			Removed []string `json:"removed"`
		} `json:"delta"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(resB)), &payloadB))
	assert.Empty(t, payloadB.Base)
	assert.Empty(t, payloadB.Overlay)
	assert.Empty(t, payloadB.Delta.Added)
	assert.Empty(t, payloadB.Delta.Removed)
}

// TestRound3AdmittedQueryProjectSeesWithdrawnRepo verifies that query_project
// relaxes s.engine for pre-withdrawal admitted requests while hiding the
// withdrawn repository from post-withdrawal requests.
func TestRound3AdmittedQueryProjectSeesWithdrawnRepo(t *testing.T) {
	dir := t.TempDir()
	alphaDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(alphaDir, "main.go"), []byte("package alpha\n\nfunc UniqueAlphaProjSymbol() {}\n"), 0o644))
	betaDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(betaDir, "main.go"), []byte("package beta\n\nfunc UniqueBetaProjSymbol() {}\n"), 0o644))

	cfgPath := filepath.Join(dir, "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: alphaDir, Name: "alpha", Project: "proj-alpha"},
			{Path: betaDir, Name: "beta", Project: "proj-beta"},
		},
	}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	sqlStore, err := store_sqlite.Open(filepath.Join(dir, "query-project-withdrawn.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlStore.Close() })

	reg := testRegistry()
	searchBackend := search.NewSwappable(search.NewSymbolSearcherBackend(sqlStore))
	mi := indexer.NewMultiIndexer(sqlStore, reg, searchBackend, cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	_, err = mi.TrackRepo(config.RepoEntry{Path: alphaDir, Name: "alpha", Project: "proj-alpha"})
	require.NoError(t, err)
	_, err = mi.TrackRepo(config.RepoEntry{Path: betaDir, Name: "beta", Project: "proj-beta"})
	require.NoError(t, err)

	eng := query.NewEngine(sqlStore)
	eng.SetSearch(searchBackend)
	s := NewServer(eng, sqlStore, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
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

	leaseA := leases.AcquireServingRepositoryRead()
	defer leaseA.Release()
	ctxA := withRequestRepositoryScope(context.Background(), leaseA)

	release := sqlStore.WithdrawRepoPrefix("alpha")
	defer release()
	_, err = leases.CloseRepositoryRegistration(regAlpha)
	require.NoError(t, err)

	leaseB := leases.AcquireServingRepositoryRead()
	defer leaseB.Release()
	ctxB := withRequestRepositoryScope(context.Background(), leaseB)

	req := mcplib.CallToolRequest{}
	req.Params.Name = "query_project"
	req.Params.Arguments = map[string]any{
		"project": "proj-alpha",
		"query":   "UniqueAlphaProjSymbol",
	}

	resA, err := s.handleQueryProject(ctxA, req)
	require.NoError(t, err)
	require.False(t, resA.IsError, resultText(resA))
	var qpA struct {
		Results []map[string]any `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(resA)), &qpA))
	require.NotEmpty(t, qpA.Results, "admitted query_project must return withdrawn alpha symbol")
	assert.Equal(t, "UniqueAlphaProjSymbol", qpA.Results[0]["name"])

	resB, err := s.handleQueryProject(ctxB, req)
	require.NoError(t, err)
	require.False(t, resB.IsError, resultText(resB))
	var qpB struct {
		Results []map[string]any `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(resB)), &qpB))
	assert.Empty(t, qpB.Results, "post-withdrawal query_project must hide withdrawn alpha")

	// Also verify smartContextSections routes repoPrefixForPath through requestBaseStore(ctx):
	// give alpha a custom .gortex.yaml enabling in_pack + include_call_paths by default.
	require.NoError(t, os.WriteFile(filepath.Join(alphaDir, ".gortex.yaml"), []byte("mcp:\n  smart_context:\n    in_pack: true\n    include_call_paths: true\n"), 0o644))
	cm.LoadWorkspaceConfig("alpha", alphaDir)
	secA := s.smartContextSections(ctxA, map[string]any{}, "alpha/main.go")
	assert.True(t, secA.CallPaths, "admitted smartContextSections must resolve repo config for withdrawn alpha")
	secB := s.smartContextSections(ctxB, map[string]any{}, "alpha/main.go")
	assert.False(t, secB.CallPaths, "post-withdrawal smartContextSections must not resolve repo config for withdrawn alpha")
}

// TestRound4CompareWithOverlayReportsAddedCaller verifies that
// compare_with_overlay runs its base side against s.baseEngineFor(ctx) rather
// than s.engineFor(ctx) (which would read the overlaid view from
// prepareOverlayRequest), so a caller added in the overlay appears under
// delta.added while still preserving pre-withdrawal allowances.
func TestRound4CompareWithOverlayReportsAddedCaller(t *testing.T) {
	dir := t.TempDir()
	alphaDir := t.TempDir()
	betaDir := t.TempDir()

	cfgPath := filepath.Join(dir, "config.yaml")
	gc := &config.GlobalConfig{}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	sqlStore, err := store_sqlite.Open(filepath.Join(dir, "overlay-diff-added.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlStore.Close() })

	alphaTarget := filepath.Join(alphaDir, "target.go")
	require.NoError(t, os.WriteFile(alphaTarget, []byte("package alpha\n\nfunc AlphaTarget() {}\nfunc AlphaCaller() { AlphaTarget() }\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(betaDir, "main.go"), []byte("package beta\n\nfunc BetaOnly() {}\n"), 0o644))

	reg := testRegistry()
	searchBackend := search.NewSwappable(search.NewSymbolSearcherBackend(sqlStore))
	mi := indexer.NewMultiIndexer(sqlStore, reg, searchBackend, cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	_, err = mi.TrackRepo(config.RepoEntry{Path: alphaDir, Name: "alpha"})
	require.NoError(t, err)
	_, err = mi.TrackRepo(config.RepoEntry{Path: betaDir, Name: "beta"})
	require.NoError(t, err)

	eng := query.NewEngine(sqlStore)
	eng.SetSearch(searchBackend)
	s := NewServer(eng, sqlStore, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})
	t.Cleanup(func() {
		s.DrainBackground()
		if s.lifecycle != nil {
			_ = s.lifecycle.Close()
		}
	})
	overlays := daemon.NewOverlayManager(time.Minute)
	s.SetOverlayManager(overlays)

	const sessionID = "overlay-diff-added-caller-session"
	require.NoError(t, overlays.RegisterWithID(sessionID, ""))
	// Push an overlay that ADDS a new caller of AlphaTarget.
	require.NoError(t, overlays.Push(sessionID, daemon.OverlayFile{
		Path: alphaTarget,
		Content: "package alpha\n\n" +
			"func AlphaTarget() {}\n" +
			"func AlphaCaller() { AlphaTarget() }\n" +
			"func AlphaOverlayCaller() { AlphaTarget() }\n",
	}, nil))

	req := mcplib.CallToolRequest{}
	req.Params.Name = "compare_with_overlay"
	req.Params.Arguments = map[string]any{
		"kind": "get_callers",
		"id":   "alpha/target.go::AlphaTarget",
	}

	type diffPayload struct {
		Base    []string `json:"base"`
		Overlay []string `json:"overlay"`
		Delta   struct {
			Added   []string `json:"added"`
			Removed []string `json:"removed"`
			Common  []string `json:"common"`
		} `json:"delta"`
	}

	// Normal (non-withdrawn) request: overlay adds AlphaOverlayCaller.
	resLive, err := s.handleCompareWithOverlay(WithSessionID(context.Background(), sessionID), req)
	require.NoError(t, err)
	require.False(t, resLive.IsError, resultText(resLive))
	var payloadLive diffPayload
	require.NoError(t, json.Unmarshal([]byte(resultText(resLive)), &payloadLive))
	assert.Contains(t, payloadLive.Base, "alpha/target.go::AlphaCaller")
	assert.NotContains(t, payloadLive.Base, "alpha/target.go::AlphaOverlayCaller",
		"base side must not read the overlay view")
	assert.Contains(t, payloadLive.Overlay, "alpha/target.go::AlphaOverlayCaller")
	assert.Contains(t, payloadLive.Delta.Added, "alpha/target.go::AlphaOverlayCaller",
		"overlay-added caller must appear under delta.added")
	assert.Contains(t, payloadLive.Delta.Common, "alpha/target.go::AlphaCaller")
	assert.Empty(t, payloadLive.Delta.Removed)

	// Pre-withdrawal admitted request: base keeps withdrawal allowance without
	// reading the overlay, so AlphaOverlayCaller still appears under added and
	// AlphaCaller stays under common.
	leases := graphview.NewLeaseManager()
	regAlpha, err := leases.RegisterRepositoryOwnerHandle(graphview.RepositoryOwner{
		GraphID: "g-alpha", CheckoutID: "c-alpha", Incarnation: "i-alpha", RepoPrefix: "alpha",
	}, nil)
	require.NoError(t, err)
	leaseA := leases.AcquireServingRepositoryRead()
	defer leaseA.Release()
	ctxA := WithSessionID(withRequestRepositoryScope(context.Background(), leaseA), sessionID)

	release := sqlStore.WithdrawRepoPrefix("alpha")
	defer release()
	_, err = leases.CloseRepositoryRegistration(regAlpha)
	require.NoError(t, err)

	resAdmitted, err := s.handleCompareWithOverlay(ctxA, req)
	require.NoError(t, err)
	require.False(t, resAdmitted.IsError, resultText(resAdmitted))
	var payloadAdmitted diffPayload
	require.NoError(t, json.Unmarshal([]byte(resultText(resAdmitted)), &payloadAdmitted))
	assert.Contains(t, payloadAdmitted.Base, "alpha/target.go::AlphaCaller")
	assert.NotContains(t, payloadAdmitted.Base, "alpha/target.go::AlphaOverlayCaller")
	assert.Contains(t, payloadAdmitted.Delta.Added, "alpha/target.go::AlphaOverlayCaller")
	assert.Contains(t, payloadAdmitted.Delta.Common, "alpha/target.go::AlphaCaller")
	assert.Empty(t, payloadAdmitted.Delta.Removed)
}

// TestDetectFlightKeyIsolatesWithdrawnEpochAndPreWithdrawalAllowance verifies
// that detect_changes single-flight never shares a flight across a withdrawal
// epoch transition or for a request carrying pre-withdrawal allowances.
func TestDetectFlightKeyIsolatesWithdrawnEpochAndPreWithdrawalAllowance(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "detect_flight_withdrawn.db")
	sqlStore, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlStore.Close() })

	s := NewServer(query.NewEngine(sqlStore), sqlStore, nil, nil, zap.NewNop(), nil)
	t.Cleanup(s.DrainBackground)

	diff := &analysis.DiffResult{ChangedFiles: []string{"beta/b.go"}}
	keyBefore, shareBefore := s.detectFlightKeyFor(context.Background(), false, "/repo/beta", "beta", "unstaged", "", false, diff)
	require.True(t, shareBefore)

	leases := graphview.NewLeaseManager()
	regAlpha, err := leases.RegisterRepositoryOwnerHandle(graphview.RepositoryOwner{
		GraphID: "g-alpha", CheckoutID: "c-alpha", Incarnation: "i-alpha", RepoPrefix: "alpha",
	}, nil)
	require.NoError(t, err)
	leaseA := leases.AcquireServingRepositoryRead()
	defer leaseA.Release()
	ctxAdmitted := withRequestRepositoryScope(context.Background(), leaseA)

	release := sqlStore.WithdrawRepoPrefix("alpha")
	defer release()
	_, err = leases.CloseRepositoryRegistration(regAlpha)
	require.NoError(t, err)

	keyAfter, shareAfter := s.detectFlightKeyFor(context.Background(), false, "/repo/beta", "beta", "unstaged", "", false, diff)
	require.True(t, shareAfter)
	assert.NotEqual(t, keyBefore.generation, keyAfter.generation,
		"withdrawing a repository must change the detect single-flight generation key")

	_, shareAdmitted := s.detectFlightKeyFor(ctxAdmitted, false, "/repo/beta", "beta", "unstaged", "", false, diff)
	assert.False(t, shareAdmitted,
		"a request carrying pre-withdrawal allowances must not share a canonical detect flight")
}
