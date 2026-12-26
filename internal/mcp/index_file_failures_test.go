//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/query"
)

func TestIndexFileFailures_SearchAndHealthRecover(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package app\n\nfunc Alpha() {}\n"), 0o644))
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	require.NoError(t, g.ReplaceFileIndexFailures("", []graph.FileIndexFailure{{Path: "blocked.go", Error: "open blocked.go: permission denied", PermissionDenied: true}}))
	require.Nil(t, g.GetNode("blocked.go"), "an initial failure must not need an existing file node")

	decode := func(result *mcplib.CallToolResult) map[string]any {
		t.Helper()
		require.False(t, result.IsError)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(result.Content[0].(mcplib.TextContent).Text), &payload))
		return payload
	}
	for _, tc := range []struct {
		term  string
		count float64
	}{{"Alpha", 1}, {"MissingNeedle", 0}} {
		result, err := srv.handleSearchText(context.Background(), makeReq("search_text", map[string]any{"query": tc.term, "format": "json"}))
		require.NoError(t, err)
		payload := decode(result)
		require.Equal(t, tc.count, payload["count"])
		require.Equal(t, false, payload["index_complete"])
		warning := payload["index_warning"].(map[string]any)
		require.Equal(t, float64(1), warning["unreadable_file_count"])
		require.Contains(t, warning["message"], "zero matches do not prove absence")
	}
	pathScoped, err := srv.handleSearchText(context.Background(), makeReq("search_text", map[string]any{"query": "Alpha", "format": "json", "path": "main.go"}))
	require.NoError(t, err)
	pathPayload := decode(pathScoped)
	require.Equal(t, float64(1), pathPayload["count"])
	require.NotContains(t, pathPayload, "index_warning", "a failure outside the requested path must not qualify its results")
	for _, format := range []string{"json", "compact", "toon", "gcx"} {
		args := map[string]any{"query": "Alpha", "format": format, "assist": "off"}
		if format == "compact" {
			args["compact"] = true
		}
		result, err := srv.handleSearchSymbols(context.Background(), makeReq("search_symbols", args))
		require.NoError(t, err)
		require.False(t, result.IsError)
		require.Len(t, result.Content, 1, "freshness decoration requires one text block")
		var bodies []string
		for _, content := range result.Content {
			if text, ok := content.(mcplib.TextContent); ok {
				bodies = append(bodies, text.Text)
			}
		}
		require.Contains(t, strings.Join(bodies, "\n"), "index_incomplete", format)
		if format == "json" {
			payload := decode(result)
			require.Equal(t, false, payload["truncated"], "index failures must not rewrite pagination completeness")
		}
	}
	health, err := srv.buildIndexHealthPayloadCtx(context.Background())
	require.NoError(t, err)
	require.Equal(t, "degraded", health["status"])
	require.Equal(t, 1, health["failed_file_count"])
	require.Equal(t, 1, health["unreadable_file_count"])
	require.Less(t, health["health_score"].(float64), float64(100))
	require.Contains(t, compactIndexHealth(health, time.Now(), true), "status=degraded")

	require.NoError(t, g.ReplaceFileIndexFailures("", nil))
	result, err := srv.handleSearchText(context.Background(), makeReq("search_text", map[string]any{"query": "MissingNeedle", "format": "json"}))
	require.NoError(t, err)
	require.NotContains(t, decode(result), "index_warning")
	health, err = srv.buildIndexHealthPayloadCtx(context.Background())
	require.NoError(t, err)
	require.Equal(t, "ready", health["status"])
	require.Equal(t, true, health["index_complete"])
	require.Equal(t, 0, health["failed_file_count"])
}

func TestIndexFileFailures_PartialExtractionInSelectedReader(t *testing.T) {
	for _, tt := range []struct {
		name         string
		contractCore bool
	}{
		{name: "plain"},
		{name: "contract_core", contractCore: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "Bad.cs"), []byte("\"unterminated\n"), 0o644))
			g := graph.New()
			idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
			idx.SetRepoPrefix("affected")
			idx.SetWorkspaceID("affected")
			idx.SetProjectID("affected")
			_, err := idx.Index(dir)
			require.NoError(t, err)
			require.NotNil(t, g.GetNode("affected/Bad.cs"))
			failures, err := g.FileIndexFailuresForRepo("affected")
			require.NoError(t, err)
			require.Len(t, failures, 1)

			srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
			if tt.contractCore {
				srv.contractAnalysisRuntime = &ContractAnalysisRuntime{}
			}
			require.Nil(t, srv.indexFileFailureWarning(t.Context(), ResolvedScope{
				WorkspaceID: "unrelated",
				RepoAllow:   map[string]bool{"unrelated": true},
			}, nil))
			warning := srv.indexFileFailureWarning(t.Context(), ResolvedScope{
				WorkspaceID: "affected",
				RepoAllow:   map[string]bool{"affected": true},
			}, nil)
			require.Equal(t, 1, warning["failed_file_count"])

			health, err := srv.buildIndexHealthPayloadCtx(t.Context())
			require.NoError(t, err)
			require.Equal(t, "degraded", health["status"])
			require.Equal(t, 1, health["failed_file_count"])
			require.Equal(t, 1, health["total_detected"])
			require.Equal(t, 0, health["successfully_indexed"])
			require.Equal(t, 0.0, health["health_score"])
			require.Equal(t, false, health["index_complete"])
		})
	}
}

func TestScopedIndexFileFailures(t *testing.T) {
	srv, g := setupContractMultiRepoServer(t, "alpha", "beta", "gamma")
	srv.indexer = indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	for _, failure := range []indexer.FileIndexFailure{
		{Path: "alpha/svc/blocked.go", RepoPrefix: "alpha", WorkspaceID: "shared", ProjectID: "backend"},
		{Path: "beta/svc/blocked.go", RepoPrefix: "beta", WorkspaceID: "shared", ProjectID: "frontend"},
		{Path: "gamma/svc/blocked.go", RepoPrefix: "gamma", WorkspaceID: "other", ProjectID: "backend"},
		{Path: "svc/unowned.go"},
	} {
		if failure.RepoPrefix != "" {
			idx := srv.multiIndexer.GetIndexer(failure.RepoPrefix)
			idx.SetWorkspaceID(failure.WorkspaceID)
			idx.SetProjectID(failure.ProjectID)
		}
		require.NoError(t, g.ReplaceFileIndexFailures(failure.RepoPrefix, []graph.FileIndexFailure{failure}))
	}
	for _, tc := range []struct {
		name  string
		scope ResolvedScope
		paths []string
		want  []string
	}{
		{"repo", ResolvedScope{RepoAllow: map[string]bool{"alpha": true}}, nil, []string{"alpha/svc/blocked.go"}},
		{"workspace", ResolvedScope{WorkspaceID: "shared"}, nil, []string{"alpha/svc/blocked.go", "beta/svc/blocked.go"}},
		{"project", ResolvedScope{ProjectID: "backend"}, nil, []string{"alpha/svc/blocked.go", "gamma/svc/blocked.go"}},
		{"combined", ResolvedScope{WorkspaceID: "shared", ProjectID: "backend"}, []string{"svc"}, []string{"alpha/svc/blocked.go"}},
		{"prefixed path", ResolvedScope{}, []string{"beta/svc"}, []string{"beta/svc/blocked.go"}},
		{"prefixed glob", ResolvedScope{}, []string{"beta/*.go"}, []string{"beta/svc/blocked.go"}},
		{"shared and prefixed", ResolvedScope{}, []string{"beta/svc/*", "*.go"}, []string{"alpha/svc/blocked.go", "beta/svc/blocked.go", "gamma/svc/blocked.go", "svc/unowned.go"}},
		{"path boundary", ResolvedScope{}, []string{"sv"}, nil},
		{"other path", ResolvedScope{}, []string{"tests"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			failures, err := srv.readIndexFileFailures(context.Background(), tc.scope, tc.paths)
			require.NoError(t, err)
			for _, failure := range failures {
				paths = append(paths, failure.Path)
			}
			require.Equal(t, tc.want, paths)
		})
	}

	// A failed root walk hides even a narrow glob, but only in its owner.
	require.NoError(t, g.ReplaceFileIndexFailures("alpha", []graph.FileIndexFailure{{Path: "alpha/.", IsDir: true}}))
	ctx := context.Background()
	require.NotNil(t, srv.indexFileFailureWarning(ctx, ResolvedScope{}, []string{"alpha/pkg/*/x.go"}))
	require.NotNil(t, srv.indexFileFailureWarning(ctx, ResolvedScope{RepoAllow: map[string]bool{"alpha": true}}, []string{"pkg/file.go"}))
	require.Nil(t, srv.indexFileFailureWarning(ctx, ResolvedScope{RepoAllow: map[string]bool{"beta": true}}, []string{"pkg/file.go"}))
	require.Nil(t, srv.indexFileFailureWarning(ctx, ResolvedScope{}, []string{"beta/pkg/*/x.go"}))
}

func TestIndexFileFailureSummaryBoundsSamples(t *testing.T) {
	var failures []indexer.FileIndexFailure
	for i := 0; i < indexFailureSampleLimit+3; i++ {
		failures = append(failures, indexer.FileIndexFailure{Path: fmt.Sprintf("alpha/file%d.go", i), RepoPrefix: "alpha", PermissionDenied: i%2 == 0})
	}
	summary := indexFileFailureSummary(failures)
	require.Equal(t, len(failures), summary["failed_file_count"])
	require.Len(t, summary["failed_files"], indexFailureSampleLimit)
	require.Equal(t, true, summary["failed_files_truncated"])
	require.Equal(t, map[string]int{"alpha": 23}, summary["failed_files_by_repo"])
	require.Equal(t, map[string]int{"alpha": 12}, summary["unreadable_files_by_repo"])
}

func TestIndexHealthFailureCountsAvoidDoubleCountingParseErrors(t *testing.T) {
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("alpha")
	idx.SetRootPath(t.TempDir())
	failures := []indexer.FileIndexFailure{{Path: "alpha/bad.go", RepoPrefix: "alpha"}}
	for _, key := range []string{"alpha/bad.go", "bad.go", filepath.Join(idx.RootPath(), "bad.go")} {
		errors := []indexer.IndexError{{FilePath: key, Error: "parse failure"}}
		total, successful := indexHealthFailureCounts(g, 2, 1, indexHealthParseErrorsForCounts(errors, idx), failures)
		require.Equal(t, 2, total)
		require.Equal(t, 1, successful)
		require.Equal(t, key, errors[0].FilePath, "normalization must preserve reported parse-error paths")
	}
	other := []indexer.IndexError{{FilePath: filepath.Join(t.TempDir(), "bad.go"), Error: "other repository"}}
	_, successful := indexHealthFailureCounts(g, 3, 2, indexHealthParseErrorsForCounts(other, idx), failures)
	require.Equal(t, 1, successful, "matching basenames from another root must not collapse distinct failures")
	for _, tc := range []struct{ relative, graphPath string }{
		{"alpha/bad.go", "alpha/alpha/bad.go"},
		{"cafe\u0301.go", "alpha/caf\u00e9.go"},
	} {
		errors := []indexer.IndexError{{FilePath: filepath.Join(idx.RootPath(), tc.relative), Error: "parse failure"}}
		normalized := indexHealthParseErrorsForCounts(errors, idx)
		require.Equal(t, tc.graphPath, normalized[0].FilePath)
		_, successful := indexHealthFailureCounts(g, 2, 1, normalized, []indexer.FileIndexFailure{{Path: tc.graphPath, RepoPrefix: "alpha"}})
		require.Equal(t, 1, successful, "absolute paths must use the same prefixed NFC keys as the ledger")
	}
}

func TestIndexFileFailures_SelectedReaderDoesNotInheritBase(t *testing.T) {
	base, selected := graph.New(), graph.New()
	require.NoError(t, base.ReplaceFileIndexFailures("", []graph.FileIndexFailure{{Path: "base.go", Error: "permission denied", PermissionDenied: true}}))
	idx := indexer.New(base, testRegistry(), config.Default().Index, zap.NewNop())
	srv := &Server{graph: base, indexer: idx, contractAnalysisRuntime: &ContractAnalysisRuntime{}}
	require.NotNil(t, srv.indexFileFailureWarning(context.Background(), ResolvedScope{}, nil))
	ctx := withRequestView(context.Background(), &requestView{reader: selected})
	require.Nil(t, srv.indexFileFailureWarning(ctx, ResolvedScope{}, nil), "an empty selected ledger is authoritative")
	require.NoError(t, selected.ReplaceFileIndexFailures("", []graph.FileIndexFailure{{Path: "selected.go", Error: "read failed"}}))
	warning := srv.indexFileFailureWarning(ctx, ResolvedScope{}, nil)
	require.Equal(t, 1, warning["failed_file_count"])
	require.Equal(t, 0, warning["unreadable_file_count"])
	failures := warning["failed_files"].([]indexer.FileIndexFailure)
	require.Equal(t, "selected.go", failures[0].Path)

	layer := graph.NewOverlayLayer()
	layer.MarkFile("selected.go", false)
	overlayCtx := WithOverlayView(ctx, graph.NewOverlaidView(selected, layer))
	require.Nil(t, srv.indexFileFailureWarning(overlayCtx, ResolvedScope{}, nil), "an editor replacement hides its own selected-view failure")
}

type unavailableIndexFailureReader struct {
	graph.Reader
	err error
}

func (r unavailableIndexFailureReader) FileIndexFailuresForRepo(string) ([]graph.FileIndexFailure, error) {
	return nil, r.err
}

func TestIndexFileFailures_ReadErrorDoesNotClaimCompleteness(t *testing.T) {
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	reader := unavailableIndexFailureReader{Reader: g, err: fmt.Errorf("ledger unavailable\nsecond line")}
	ctx := withRequestView(context.Background(), &requestView{reader: reader})
	warning := srv.indexFileFailureWarning(ctx, ResolvedScope{}, nil)
	require.NotNil(t, warning)
	require.Equal(t, 0, warning["failed_file_count"])
	require.Contains(t, warning["index_state_read_error"], "ledger unavailable")
	require.Contains(t, warning["message"], "completeness is unknown")
	result := decorateIndexFileFailureResult(mcplib.NewToolResultText("total: 0\n"), warning)
	require.Len(t, result.Content, 1)
	require.NotContains(t, result.Content[0].(mcplib.TextContent).Text, "\nsecond line", "multiline errors must remain a quoted TOON value")
	health, err := srv.buildIndexHealthPayloadCtx(ctx)
	require.NoError(t, err)
	require.Equal(t, false, health["index_complete"])
	require.Equal(t, "degraded", health["status"])
	require.Contains(t, health["index_state_read_error"], "ledger unavailable")
	require.Contains(t, compactIndexHealth(health, time.Now(), false), "status=degraded")
	require.Nil(t, srv.indexFileFailureWarning(ctx, ResolvedScope{RepoAllow: map[string]bool{"other": true}}, nil), "unselected repository read failures must not affect scoped warnings")
	idx.SetWorkspaceID("unrelated")
	idx.SetProjectID("other-project")
	require.Nil(t, srv.indexFileFailureWarning(ctx, ResolvedScope{WorkspaceID: "selected"}, nil), "another workspace's unreadable ledger must not qualify this workspace")
	require.Nil(t, srv.indexFileFailureWarning(ctx, ResolvedScope{ProjectID: "selected-project"}, nil), "project narrowing must apply before reading failure state")
	require.NotNil(t, srv.indexFileFailureWarning(ctx, ResolvedScope{WorkspaceID: "unrelated"}, nil), "an in-scope ledger error must remain visible")
}

func TestIndexFileFailures_DirectoryFailureQualifiesNestedSearch(t *testing.T) {
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	require.NoError(t, g.ReplaceFileIndexFailures("", []graph.FileIndexFailure{
		{Path: "restricted.v1", IsDir: true, Error: "permission denied", PermissionDenied: true},
		{Path: "pkg/a.go", Error: "permission denied", PermissionDenied: true},
		{Path: "pkg/noext", Error: "permission denied", PermissionDenied: true},
	}))
	for _, tc := range []struct {
		path    string
		warning bool
	}{
		{"restricted.v1/nested/file.go", true},
		{"res*/**/*.go", true},
		{"other*/*.go", false},
		{"restricted.v1", true},
		{"restricted.v1-other/file.go", false},
		{"pkg/*/x.go", false},
		{"pkg/a.go/*.go", false},
		{"pkg/noext/*.go", false},
		{"pkg/*.go", true},
	} {
		result, err := srv.handleSearchText(context.Background(), makeReq("search_text", map[string]any{"query": "MissingNeedle", "path": tc.path, "format": "json"}))
		require.NoError(t, err)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(result.Content[0].(mcplib.TextContent).Text), &payload))
		require.Equal(t, float64(0), payload["count"])
		_, warned := payload["index_warning"]
		require.Equal(t, tc.warning, warned, tc.path)
	}
	ctx := context.Background()
	require.NoError(t, g.ReplaceFileIndexFailures("", []graph.FileIndexFailure{{Path: "restricted"}}))
	require.NotNil(t, srv.indexFileFailureWarning(ctx, ResolvedScope{}, []string{"restricted/nested/file.go"}), "legacy ledger without a directory marker")
	require.Nil(t, srv.indexFileFailureWarning(ctx, ResolvedScope{}, []string{"restricted-other/file.go"}))
	require.NoError(t, g.ReplaceFileIndexFailures("", []graph.FileIndexFailure{{Path: "."}}))
	require.NotNil(t, srv.indexFileFailureWarning(ctx, ResolvedScope{}, []string{"pkg/file.go"}))
}

func TestIndexFileFailures_HealthCacheRefreshesLiveLedger(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package app\n\nfunc Alpha() {}\n"), 0o644))
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	srv.contractAnalysisRuntime = &ContractAnalysisRuntime{}
	baseline, err := srv.buildIndexHealthBasePayloadCtx(context.Background())
	require.NoError(t, err)
	srv.indexHealth.mu.Lock()
	srv.indexHealth.payload = baseline
	srv.indexHealth.updatedAt = time.Now()
	srv.indexHealth.mu.Unlock()
	read := func(ctx context.Context) map[string]any {
		t.Helper()
		result, err := srv.handleIndexHealth(ctx, makeReq("index_health", map[string]any{"format": "json"}))
		require.NoError(t, err)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(result.Content[0].(mcplib.TextContent).Text), &payload))
		return payload
	}
	healthy := read(context.Background())
	require.Equal(t, true, healthy["index_complete"])
	require.NoError(t, g.ReplaceFileIndexFailures("", []graph.FileIndexFailure{{Path: "blocked.go", Error: "permission denied", PermissionDenied: true}}))
	failed := read(context.Background())
	require.Equal(t, "degraded", failed["status"])
	require.Less(t, failed["health_score"].(float64), healthy["health_score"].(float64))
	compact, err := srv.handleIndexHealth(context.Background(), makeReq("index_health", map[string]any{"compact": true}))
	require.NoError(t, err)
	require.Contains(t, compact.Content[0].(mcplib.TextContent).Text, "status=degraded")
	require.Contains(t, compact.Content[0].(mcplib.TextContent).Text, "unreadable_files=1")
	require.NotContains(t, baseline, "failed_file_count", "response-time overlay must not mutate the shared cache")
	selected := graph.New()
	selectedCtx := withRequestView(context.Background(), &requestView{reader: selected})
	require.Equal(t, true, read(selectedCtx)["index_complete"], "a healthy selected ledger must override primary failures")
	brokenCtx := withRequestView(context.Background(), &requestView{reader: unavailableIndexFailureReader{Reader: selected, err: fmt.Errorf("selected ledger unavailable")}})
	unknown := read(brokenCtx)
	require.Equal(t, false, unknown["index_complete"])
	require.Contains(t, unknown["index_state_read_error"], "selected ledger unavailable")
	require.NoError(t, g.ReplaceFileIndexFailures("", nil))
	recovered := read(context.Background())
	require.Equal(t, "ready", recovered["status"])
	require.Equal(t, healthy["health_score"], recovered["health_score"], "recovery must restore the baseline score before cache expiry")
	require.NotContains(t, recovered, "failed_files")
	require.NotContains(t, recovered, "index_state_read_error")
	require.Equal(t, healthy["recommendation"], recovered["recommendation"])
}

type healthFailureContentSource struct {
	source.ContentSource
	denied bool
}

func (s *healthFailureContentSource) Open(path string) (io.ReadCloser, source.FileMeta, error) {
	if s.denied && filepath.Base(path) == "blocked.go" {
		return nil, source.FileMeta{}, &os.PathError{Op: "open", Path: path, Err: syscall.EPERM}
	}
	return s.ContentSource.Open(path)
}

func TestIndexFileFailures_HealthCacheClearsRecoveredParsePenalty(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "blocked.go"), []byte("package app\n\nfunc Blocked() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "readable.go"), []byte("package app\n\nfunc Readable() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "another.go"), []byte("package app\n\nfunc Another() {}\n"), 0o644))
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	filesystem, err := source.NewFilesystemSource(dir)
	require.NoError(t, err)
	// Release the os.Root handle before TempDir cleanup removes the directory;
	// Windows does not allow removal while the source keeps that handle open.
	t.Cleanup(func() { require.NoError(t, filesystem.Close()) })
	content := &healthFailureContentSource{ContentSource: filesystem, denied: true}
	idx.SetContentSource(content)
	_, err = idx.Index(dir)
	require.NoError(t, err)
	require.NotEmpty(t, idx.ParseErrors(), "full indexing must report the injected read failure")
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	baseline, err := srv.buildIndexHealthBasePayloadCtx(context.Background())
	require.NoError(t, err)
	require.Less(t, baseline["health_score"].(float64), float64(100))
	failedHealth, err := srv.buildIndexHealthPayloadCtx(context.Background())
	require.NoError(t, err)
	require.Equal(t, 3, failedHealth["total_detected"])
	require.Equal(t, 2, failedHealth["successfully_indexed"], "one absolute parse error and its ledger entry identify the same failed file")
	require.Equal(t, float64(66.7), failedHealth["health_score"])
	content.denied = false
	_, err = idx.IncrementalReindexPaths(dir, []string{filepath.Join(dir, "blocked.go")})
	require.NoError(t, err)
	require.Empty(t, idx.ParseErrors(), "successful incremental recovery must clear the historical read failure")
	for _, ceiling := range []float64{100, 40} {
		cached := make(map[string]any, len(baseline))
		for key, value := range baseline {
			cached[key] = value
		}
		cached[indexHealthLivenessCeilingKey] = ceiling
		srv.indexHealth.mu.Lock()
		srv.indexHealth.payload, srv.indexHealth.updatedAt = cached, time.Now()
		srv.indexHealth.mu.Unlock()
		result, err := srv.handleIndexHealth(context.Background(), makeReq("index_health", map[string]any{"format": "json"}))
		require.NoError(t, err)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(result.Content[0].(mcplib.TextContent).Text), &payload))
		require.Equal(t, ceiling, payload["health_score"], "recovery must clear the cached parse penalty while retaining the liveness ceiling")
		require.NotContains(t, payload, "parse_failures")
		require.NotContains(t, payload, indexHealthLivenessCeilingKey, "internal cache bookkeeping must not reach callers")
		require.Contains(t, cached, "parse_failures", "refresh must not mutate the shared cached parse error slice")
		if ceiling == 100 {
			require.NotContains(t, fmt.Sprint(payload["recommendation"]), "Health score below 80%")
		}
	}
}

func TestIndexFileFailures_EmptyHealthBaselineWithoutIndexer(t *testing.T) {
	srv := &Server{graph: graph.New()}
	baseline := map[string]any{"health_score": float64(0), "total_detected": 0, "file_node_count": 0, indexHealthLivenessCeilingKey: float64(100)}
	result := srv.refreshIndexHealthFileFailures(context.Background(), baseline)
	require.Equal(t, float64(0), result["health_score"])
	require.NotContains(t, result, indexHealthLivenessCeilingKey)
	require.Contains(t, baseline, indexHealthLivenessCeilingKey)
}
