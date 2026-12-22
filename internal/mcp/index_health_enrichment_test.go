//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// fakeSemProvider is a minimal semantic.Provider whose Enrich returns a
// canned result — enough to drive Manager.EnrichAll and populate the
// per-(repo, provider) enrichment statuses the health payload surfaces.
type fakeSemProvider struct {
	name   string
	result *semantic.EnrichResult
	// langs overrides the declared languages. The manager dispatches on
	// provider.Languages()[0], not on ProviderConfig.Languages, so a test that
	// cares which language a status carries must set this. Empty means Go.
	langs []string
}

func (f *fakeSemProvider) Name() string { return f.name }
func (f *fakeSemProvider) Languages() []string {
	if len(f.langs) > 0 {
		return f.langs
	}
	return []string{"go"}
}
func (f *fakeSemProvider) Available() bool { return true }
func (f *fakeSemProvider) Close() error    { return nil }
func (f *fakeSemProvider) Enrich(g graph.Store, repoRoot string) (*semantic.EnrichResult, error) {
	return f.result, nil
}
func (f *fakeSemProvider) EnrichFile(g graph.Store, repoRoot, filePath string) (*semantic.EnrichResult, error) {
	return nil, nil
}

// TestIndexHealth_SurfacesSemanticEnrichmentState verifies index_health
// exposes the per-repo, per-provider enrichment lifecycle — a graph that
// parses 100% green but whose LSP pass was cut must be visibly partial,
// with a recommendation, instead of silently reporting healthy.
func TestIndexHealth_SurfacesSemanticEnrichmentState(t *testing.T) {
	srv, _ := setupTestServer(t)

	mgr := semantic.NewManager(semantic.Config{
		Enabled: true,
		Providers: []semantic.ProviderConfig{
			{Name: "lsp-fake", Languages: []string{"go"}, Priority: 1, Enabled: true},
		},
	}, zap.NewNop())
	mgr.RegisterProvider(&fakeSemProvider{
		name: "lsp-fake",
		result: &semantic.EnrichResult{
			Provider:       "lsp-fake",
			Language:       "go",
			EdgesConfirmed: 4,
			NodesEnriched:  9,
			Partial:        true,
			AbortReason:    "context deadline exceeded",
		},
	})
	_, _, err := mgr.EnrichAll(srv.graph, map[string]string{"repo-a": t.TempDir()}, semantic.EnrichOptions{})
	require.NoError(t, err)
	srv.SetSemanticManager(mgr)

	payload := srv.buildIndexHealthPayload()
	require.NotNil(t, payload)

	statuses, ok := payload["semantic_enrichment"].([]semantic.EnrichmentStatus)
	require.True(t, ok, "index_health must carry the semantic_enrichment statuses")
	require.Len(t, statuses, 1)
	assert.Equal(t, "repo-a", statuses[0].Repo)
	assert.Equal(t, "lsp-fake", statuses[0].Provider)
	assert.Equal(t, semantic.EnrichStatePartial, statuses[0].State)
	assert.Equal(t, 4, statuses[0].EdgesConfirmed)
	assert.Equal(t, 9, statuses[0].NodesEnriched)

	okFlag, ok := payload["semantic_enrichment_ok"].(bool)
	require.True(t, ok)
	assert.False(t, okFlag, "a partial pass must flip semantic_enrichment_ok to false")

	rec, _ := payload["recommendation"].(string)
	assert.True(t, strings.Contains(rec, "Semantic enrichment"),
		"partial enrichment must surface a recommendation, got: %q", rec)
}

// enrichmentRecommendation runs one fake pass with result and returns the
// index_health recommendation and the pass's reported bound reason.
func enrichmentRecommendation(t *testing.T, result *semantic.EnrichResult) (string, string) {
	t.Helper()
	srv, _ := setupTestServer(t)
	mgr := semantic.NewManager(semantic.Config{
		Enabled: true,
		Providers: []semantic.ProviderConfig{
			{Name: "lsp-fake", Languages: []string{"go"}, Priority: 1, Enabled: true},
		},
	}, zap.NewNop())
	mgr.RegisterProvider(&fakeSemProvider{name: "lsp-fake", result: result})
	_, _, err := mgr.EnrichAll(srv.graph, map[string]string{"repo-a": t.TempDir()}, semantic.EnrichOptions{})
	require.NoError(t, err)
	srv.SetSemanticManager(mgr)

	payload := srv.buildIndexHealthPayload()
	require.NotNil(t, payload)
	statuses, ok := payload["semantic_enrichment"].([]semantic.EnrichmentStatus)
	require.True(t, ok)
	require.Len(t, statuses, 1)
	assert.Equal(t, semantic.EnrichStatePartial, statuses[0].State)
	okFlag, _ := payload["semantic_enrichment_ok"].(bool)
	assert.False(t, okFlag)
	rec, _ := payload["recommendation"].(string)
	return rec, statuses[0].BoundReason
}

// TestIndexHealth_ContentModifiedPartialAdvice verifies a pass that is
// partial only because its server kept answering ContentModified reports
// bound_reason content_modified and is not told to raise the deadline,
// while a pass cut by its deadline still is.
func TestIndexHealth_ContentModifiedPartialAdvice(t *testing.T) {
	rec, bound := enrichmentRecommendation(t, &semantic.EnrichResult{
		Provider: "lsp-fake", Language: "go", EdgesConfirmed: 4, Partial: true,
		AbortReason: "3 LSP request(s) still answered ContentModified after retries; the edges behind them are unconfirmed",
		BoundReason: semantic.EnrichBoundContentModified,
	})
	assert.Equal(t, semantic.EnrichBoundContentModified, bound)
	assert.Contains(t, rec, "Semantic enrichment")
	assert.Contains(t, rec, "ContentModified")
	assert.Contains(t, rec, "reindex_repository")
	assert.Contains(t, rec, "does not help", "the advice must say a longer deadline is no fix, got: %q", rec)
	assert.NotContains(t, rec, "raise GORTEX_LSP_ENRICH_TIMEOUT")

	rec, bound = enrichmentRecommendation(t, &semantic.EnrichResult{
		Provider: "lsp-fake", Language: "go", EdgesConfirmed: 4, Partial: true,
		AbortReason: "context deadline exceeded",
	})
	assert.Equal(t, semantic.EnrichBoundBudget, bound)
	assert.Contains(t, rec, "raise GORTEX_LSP_ENRICH_TIMEOUT")
}

// TestIndexHealth_SemanticEnrichmentCompletedIsGreen verifies a fully
// completed pass reports ok=true and adds no enrichment recommendation.
func TestIndexHealth_SemanticEnrichmentCompletedIsGreen(t *testing.T) {
	srv, _ := setupTestServer(t)

	mgr := semantic.NewManager(semantic.Config{
		Enabled: true,
		Providers: []semantic.ProviderConfig{
			{Name: "lsp-fake", Languages: []string{"go"}, Priority: 1, Enabled: true},
		},
	}, zap.NewNop())
	mgr.RegisterProvider(&fakeSemProvider{
		name:   "lsp-fake",
		result: &semantic.EnrichResult{Provider: "lsp-fake", Language: "go", EdgesConfirmed: 2},
	})
	_, _, err := mgr.EnrichAll(srv.graph, map[string]string{"repo-a": t.TempDir()}, semantic.EnrichOptions{})
	require.NoError(t, err)
	srv.SetSemanticManager(mgr)

	payload := srv.buildIndexHealthPayload()
	require.NotNil(t, payload)

	okFlag, ok := payload["semantic_enrichment_ok"].(bool)
	require.True(t, ok)
	assert.True(t, okFlag)
	rec, _ := payload["recommendation"].(string)
	assert.False(t, strings.Contains(rec, "Semantic enrichment"), "completed enrichment must not warn, got: %q", rec)
}

// TestIndexHealth_SurfacesDegradedEnrichment verifies a compile-db-degraded
// pass (reference confirmation only) is not treated as a failure — ok stays
// true — but surfaces the status flag, its reason as detail, and a
// remediation recommendation.
func TestIndexHealth_SurfacesDegradedEnrichment(t *testing.T) {
	srv, _ := setupTestServer(t)

	mgr := semantic.NewManager(semantic.Config{
		Enabled: true,
		Providers: []semantic.ProviderConfig{
			{Name: "lsp-clangd", Languages: []string{"c"}, Priority: 1, Enabled: true},
		},
	}, zap.NewNop())
	mgr.RegisterProvider(&fakeSemProvider{
		name: "lsp-clangd",
		result: &semantic.EnrichResult{
			Provider:       "lsp-clangd",
			Language:       "c",
			EdgesConfirmed: 3,
			Degraded:       true,
			DegradedReason: "no compilation database found; enrichment limited to reference confirmation",
		},
	})
	_, _, err := mgr.EnrichAll(srv.graph, map[string]string{"repo-a": t.TempDir()}, semantic.EnrichOptions{})
	require.NoError(t, err)
	srv.SetSemanticManager(mgr)

	payload := srv.buildIndexHealthPayload()
	require.NotNil(t, payload)

	statuses, ok := payload["semantic_enrichment"].([]semantic.EnrichmentStatus)
	require.True(t, ok)
	require.Len(t, statuses, 1)
	assert.True(t, statuses[0].Degraded, "the status must carry the degraded flag")
	assert.Equal(t, semantic.EnrichStateCompleted, statuses[0].State, "degradation is not a failure state")
	assert.Contains(t, statuses[0].Detail, "compilation database", "the degraded reason should surface as detail")

	// Degradation is intentional — it must not flip the ok flag.
	okFlag, ok := payload["semantic_enrichment_ok"].(bool)
	require.True(t, ok)
	assert.True(t, okFlag, "a degraded pass is not a failure and must keep semantic_enrichment_ok true")

	rec, _ := payload["recommendation"].(string)
	assert.True(t, strings.Contains(rec, "degraded") && strings.Contains(rec, "compile_commands.json"),
		"a degraded pass must recommend generating a compile database, got: %q", rec)
	assert.Contains(t, rec, "lsp-clangd in repo-a", "the recommendation should name the repo/provider")
}

// A go-types pass with packages that failed to load still landed edges: a
// partial success that keeps semantic_enrichment_ok, reported with its own
// reason and not the clangd compilation-database remediation.
func TestIndexHealth_ReducedGoTypesReportsItsOwnReason(t *testing.T) {
	srv, _ := setupTestServer(t)

	mgr := semantic.NewManager(semantic.Config{
		Enabled: true,
		Providers: []semantic.ProviderConfig{
			{Name: "go-types", Languages: []string{"go"}, Priority: 1, Enabled: true},
		},
	}, zap.NewNop())
	mgr.RegisterProvider(&fakeSemProvider{
		name: "go-types",
		result: &semantic.EnrichResult{
			Provider:       "go-types",
			Language:       "go",
			EdgesConfirmed: 3,
			Degraded:       true,
			DegradedReason: "go/packages: 1 of 2 packages failed to load (example.com/broken/a): a/a.go:3:8: could not import example.com/missing/pkg; compiler links in their files may be missing",
		},
	})
	_, _, err := mgr.EnrichAll(srv.graph, map[string]string{"repo-a": t.TempDir()}, semantic.EnrichOptions{})
	require.NoError(t, err)
	srv.SetSemanticManager(mgr)

	payload := srv.buildIndexHealthPayload()
	require.NotNil(t, payload)
	okFlag, ok := payload["semantic_enrichment_ok"].(bool)
	require.True(t, ok)
	assert.True(t, okFlag, "a degraded pass that landed edges is a partial success")

	rec, _ := payload["recommendation"].(string)
	assert.Contains(t, rec, "go-types in repo-a: go/packages: 1 of 2 packages failed to load", "the provider's own reason must be surfaced, got: %q", rec)
	assert.NotContains(t, rec, "compile_commands.json", "a Go pass must not be handed a C/C++ compilation-database remediation")
	assert.NotContains(t, rec, "compilation database")
}

// A degraded pass that landed NOTHING is not a partial success: for that
// language the semantic tier does not exist. It must not report as ok, and it
// must report its own reason rather than the compile-database remediation.
func TestIndexHealth_InertDegradedEnrichmentIsNotOK(t *testing.T) {
	srv, _ := setupTestServer(t) // indexes a main.go, so the graph has Go nodes

	mgr := semantic.NewManager(semantic.Config{
		Enabled: true,
		Providers: []semantic.ProviderConfig{
			{Name: "go-types", Languages: []string{"go"}, Priority: 1, Enabled: true},
		},
	}, zap.NewNop())
	mgr.RegisterProvider(&fakeSemProvider{
		name: "go-types",
		result: &semantic.EnrichResult{
			Provider:       "go-types",
			Language:       "go",
			Degraded:       true,
			DegradedReason: "go/packages loadability probe found no cleanly-loading packages; full typecheck skipped",
		},
	})
	_, _, err := mgr.EnrichAll(srv.graph, map[string]string{"repo-a": t.TempDir()}, semantic.EnrichOptions{})
	require.NoError(t, err)
	srv.SetSemanticManager(mgr)

	payload := srv.buildIndexHealthPayload()
	require.NotNil(t, payload)

	okFlag, ok := payload["semantic_enrichment_ok"].(bool)
	require.True(t, ok)
	assert.False(t, okFlag,
		"a degraded pass that produced no edges, nodes or symbols must not report as ok")

	rec, _ := payload["recommendation"].(string)
	assert.Contains(t, rec, "produced nothing", "the recommendation must say the pass produced nothing, got: %q", rec)
	assert.Contains(t, rec, "go-types in repo-a", "the recommendation should name the repo/provider")
	assert.Contains(t, rec, "loadability probe", "the provider's own reason must be surfaced")
	assert.NotContains(t, rec, "compile_commands.json",
		"a Go pass must not be handed a C/C++ compilation-database remediation")
}

// A provider that degrades for a language the graph does not contain is
// correct and expected — the Go pass on a Rust tree. It must not lower the
// enrichment signal, or every polyglot repo would report a false alarm.
func TestIndexHealth_InertDegradedForAbsentLanguageStaysOK(t *testing.T) {
	srv, _ := setupTestServer(t)

	mgr := semantic.NewManager(semantic.Config{
		Enabled: true,
		Providers: []semantic.ProviderConfig{
			{Name: "rust-analyzer", Languages: []string{"rust"}, Priority: 1, Enabled: true},
		},
	}, zap.NewNop())
	mgr.RegisterProvider(&fakeSemProvider{
		name:  "rust-analyzer",
		langs: []string{"rust"},
		result: &semantic.EnrichResult{
			Provider:       "rust-analyzer",
			Language:       "rust",
			Degraded:       true,
			DegradedReason: "no Cargo.toml within two directory levels",
		},
	})
	_, _, err := mgr.EnrichAll(srv.graph, map[string]string{"repo-a": t.TempDir()}, semantic.EnrichOptions{})
	require.NoError(t, err)
	srv.SetSemanticManager(mgr)

	payload := srv.buildIndexHealthPayload()
	require.NotNil(t, payload)

	okFlag, ok := payload["semantic_enrichment_ok"].(bool)
	require.True(t, ok)
	assert.True(t, okFlag,
		"a language absent from the graph cannot be under-enriched and must not lower the signal")

	rec, _ := payload["recommendation"].(string)
	assert.NotContains(t, rec, "produced nothing",
		"an absent language must not raise the inert-enrichment alarm, got: %q", rec)
	assert.NotContains(t, rec, "still landed edges", "a pass that landed nothing must not be reported as landing edges")
	assert.NotContains(t, rec, "compile_commands.json", "a pass that landed nothing has no reduced mode to remedy")
}

// A language server that answered none of the pass's requests landed nothing,
// even when the status counts symbols as covered: SymbolsCovered is
// pre-seeded with symbols an earlier pass already stamped. It must lower
// semantic_enrichment_ok and surface the provider's own reason, not be read as
// a reduced pass handed the compilation-database remediation.
func TestIndexHealth_UnresponsiveEnrichmentIsNotOK(t *testing.T) {
	srv, _ := setupTestServer(t) // indexes a main.go, so the graph has Go nodes

	mgr := semantic.NewManager(semantic.Config{
		Enabled: true,
		Providers: []semantic.ProviderConfig{
			{Name: "lsp-gopls", Languages: []string{"go"}, Priority: 1, Enabled: true},
		},
	}, zap.NewNop())
	mgr.RegisterProvider(&fakeSemProvider{
		name: "lsp-gopls",
		result: &semantic.EnrichResult{
			Provider:       "lsp-gopls",
			Language:       "go",
			SymbolsTotal:   10,
			SymbolsCovered: 4,
			Degraded:       true,
			Unresponsive:   true,
			DegradedReason: "language server answered none of the 2 requests sent for this workspace (every one timed out or failed)",
		},
	})
	_, _, err := mgr.EnrichAll(srv.graph, map[string]string{"repo-a": t.TempDir()}, semantic.EnrichOptions{})
	require.NoError(t, err)
	srv.SetSemanticManager(mgr)

	payload := srv.buildIndexHealthPayload()
	require.NotNil(t, payload)

	okFlag, ok := payload["semantic_enrichment_ok"].(bool)
	require.True(t, ok)
	assert.False(t, okFlag, "a pass the server never answered must not report as ok")

	rec, _ := payload["recommendation"].(string)
	assert.Contains(t, rec, "produced nothing for lsp-gopls in repo-a")
	assert.Contains(t, rec, "answered none of the 2 requests")
	assert.NotContains(t, rec, "compile_commands.json")
}
