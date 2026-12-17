package mcp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/review"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/search/trigram"
	"github.com/zzet/gortex/internal/secretredact"
)

type attrSearchTextResponse struct {
	Matches []enrichedTextMatch `json:"matches"`
	Count   int                 `json:"count"`
}

type diffContextResponse struct {
	Files                []diffFileGroup `json:"files"`
	ChangedFiles         []string        `json:"changed_files"`
	UnverifiedFiles      []string        `json:"unverified_files"`
	MalformedDiffEntries bool            `json:"malformed_diff_entries"`
	TotalSymbols         int             `json:"total_symbols"`
	TotalFiles           int             `json:"total_files"`
	Truncated            bool            `json:"truncated"`
	Complete             *bool           `json:"complete"`
	Message              string          `json:"message"`
}

func runSearchTextCtx(t *testing.T, srv *Server, ctx context.Context, q string) attrSearchTextResponse {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "search_text"
	req.Params.Arguments = map[string]any{"query": q, "format": "json"}
	res, err := srv.handleSearchText(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError, "search_text %q failed: %s", q, toolText(res))
	var out attrSearchTextResponse
	require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out), toolText(res))
	return out
}

func decodePRReviewFull(t *testing.T, res *mcplib.CallToolResult) prReviewContext {
	t.Helper()
	require.False(t, res.IsError, "pr_review_context failed: %s", toolText(res))
	var out prReviewContext
	require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out), toolText(res))
	return out
}

func attrGateStatus(out prReviewContext, name string) (string, bool) {
	for _, g := range out.Gates {
		if g.Name == name {
			return g.Status, true
		}
	}
	return "", false
}

func runDiffContextCtx(t *testing.T, srv *Server, ctx context.Context, args map[string]any) diffContextResponse {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "diff_context"
	req.Params.Arguments = args
	res, err := srv.handleDiffContext(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError, "diff_context failed: %s", toolText(res))
	var out diffContextResponse
	require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out), toolText(res))
	return out
}

func indexSingleRepoServer(t *testing.T, dir string, cfg config.IndexConfig) (*Server, *graph.Graph, *indexer.Indexer) {
	t.Helper()
	g := graph.New()
	idx := indexer.New(g, testRegistry(), cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	return srv, g, idx
}

func TestSearchTextWithholdsSymbolWhenDiskShiftedAheadOfGraph(t *testing.T) {
	dir := t.TempDir()
	rel := "pkg/proj.go"
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))

	v1 := strings.Join([]string{
		"package pkg",
		"",
		"type pendingProjections struct{}",
		"",
		"func (pendingProjections) dropCheckedRetired() string {",
		`	return "RET_SHIFT_ANCHOR"`,
		"}",
		"",
		"func retireCaughtUp() string {",
		`	return "idle"`,
		"}",
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(abs, []byte(v1), 0o644))

	srv, _, idx := indexSingleRepoServer(t, dir, config.Default().Index)

	// Clean index enriches accurately.
	clean := runSearchTextCtx(t, srv, t.Context(), "RET_SHIFT_ANCHOR")
	require.Len(t, clean.Matches, 1)
	require.Equal(t, "dropCheckedRetired", clean.Matches[0].SymbolName)
	require.NotEmpty(t, clean.Matches[0].SymbolID)

	// Shift lines on disk so the token now lies inside retireCaughtUp at lines
	// previously owned by dropCheckedRetired, without reindexing.
	v2 := strings.Join([]string{
		"package pkg",
		"",
		"type pendingProjections struct{}",
		"",
		"func retireCaughtUp() string {",
		`	return "RET_SHIFT_ANCHOR"`,
		"}",
		"",
		"func (pendingProjections) dropCheckedRetired() string {",
		`	return "idle"`,
		"}",
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(abs, []byte(v2), 0o644))

	stale := runSearchTextCtx(t, srv, t.Context(), "RET_SHIFT_ANCHOR")
	require.Len(t, stale.Matches, 1)
	require.Empty(t, stale.Matches[0].SymbolID, "stale graph must withhold symbol_id")
	require.Empty(t, stale.Matches[0].SymbolName, "must never misattribute as dropCheckedRetired")

	// Reindexing restores accurate attribution to retireCaughtUp.
	require.NoError(t, idx.IndexFile(abs))
	refreshed := runSearchTextCtx(t, srv, t.Context(), "RET_SHIFT_ANCHOR")
	require.Len(t, refreshed.Matches, 1)
	require.Equal(t, "retireCaughtUp", refreshed.Matches[0].SymbolName)
	require.Contains(t, refreshed.Matches[0].SymbolID, "retireCaughtUp")

	// Direct anchor-drift proof: disk and graph both match v2, but a stale v1
	// trigram.Match passed to enrichTextMatchesContext fails line coherence and
	// stays unenriched while preserving the textual hit.
	oldMatches := []trigram.Match{{Path: rel, Line: 5, Text: "func (pendingProjections) dropCheckedRetired() string {"}}
	enriched, idxs := srv.enrichTextMatchesContext(t.Context(), oldMatches, query.QueryOptions{})
	require.Len(t, enriched, 1)
	require.Equal(t, oldMatches[0].Text, enriched[0].Text)
	require.Empty(t, enriched[0].SymbolID)
	require.Empty(t, enriched[0].SymbolName)
	require.NotNil(t, idxs[rel])
	require.True(t, idxs[rel].saturated, "drifted text file must mark index saturated for localization")
}

func TestSearchTextRoutedWorktreeStaleAndCleanCRLF(t *testing.T) {
	stack := newWorktreeSearchStack(t)
	const marker = "wt-attr-marker-901"

	prev := stack.dirtyGeneration(t)
	refWriteFiles(t, stack.worktree, map[string]string{
		"keep.go": "package repo\n\nfunc OldOwner() string {\n\treturn \"" + marker + "\"\n}\n",
	})
	stack.awaitDirtyGenerationAfter(t, prev)

	ctx := t.Context()
	matV1, err := stack.srv.Materializer().MaterializeCheckout(ctx, stack.checkoutID)
	require.NoError(t, err)
	defer matV1.Close()

	pinnedV1 := &requestView{
		kind:         requestViewKindWorktree,
		reader:       matV1.Reader,
		materialized: matV1,
		viewRoot:     stack.worktree,
		rider:        coherenceRider(stack.checkoutID),
	}

	// Clean routed worktree enriches to OldOwner.
	clean := runSearchTextCtx(t, stack.srv, withRequestView(ctx, pinnedV1), marker)
	require.Len(t, clean.Matches, 1)
	require.Equal(t, "OldOwner", clean.Matches[0].SymbolName)

	// Edit keep.go on disk in the worktree so marker now sits inside NewOwner,
	// while still querying through pinnedV1 (deterministic stale route).
	prev = stack.dirtyGeneration(t)
	refWriteFiles(t, stack.worktree, map[string]string{
		"keep.go": "package repo\n\nfunc NewOwner() string {\n\treturn \"" + marker + "\"\n}\n\nfunc OldOwner() string {\n\treturn \"moved\"\n}\n",
	})
	stale := runSearchTextCtx(t, stack.srv, withRequestView(ctx, pinnedV1), marker)
	require.Len(t, stale.Matches, 1)
	require.Empty(t, stale.Matches[0].SymbolID, "stale routed view must withhold symbol_id")
	require.Empty(t, stale.Matches[0].SymbolName, "stale routed view must not misattribute OldOwner")

	// Wait for dirty generation publication, materialize fresh view -> NewOwner.
	stack.awaitDirtyGenerationAfter(t, prev)
	matV2, err := stack.srv.Materializer().MaterializeCheckout(ctx, stack.checkoutID)
	require.NoError(t, err)
	defer matV2.Close()
	pinnedV2 := &requestView{
		kind:         requestViewKindWorktree,
		reader:       matV2.Reader,
		materialized: matV2,
		viewRoot:     stack.worktree,
		rider:        coherenceRider(stack.checkoutID),
	}
	fresh := runSearchTextCtx(t, stack.srv, withRequestView(ctx, pinnedV2), marker)
	require.Len(t, fresh.Matches, 1)
	require.Equal(t, "NewOwner", fresh.Matches[0].SymbolName)

	// Clean CRLF working-tree file against an LF FileMetaRow (GitTreeSource shape).
	crlfDir := t.TempDir()
	lfSrc := "package crlf\n\nfunc HandleCRLF() string {\n\treturn \"CRLF_TOKEN_77\"\n}\n"
	crlfSrc := strings.ReplaceAll(lfSrc, "\n", "\r\n")
	crlfAbs := filepath.Join(crlfDir, "crlf.go")
	require.NoError(t, os.WriteFile(crlfAbs, []byte(crlfSrc), 0o644))

	crlfSrv, crlfGraph, _ := indexSingleRepoServer(t, crlfDir, config.Default().Index)
	// Replace persisted FileMetaRow with LF hash+size (as committed GitTreeSource records).
	lfSum := blake3.Sum256([]byte(lfSrc))
	require.NoError(t, crlfGraph.SetFileMetas("", []graph.FileMetaRow{{
		FilePath:    "crlf.go",
		ContentHash: hex.EncodeToString(lfSum[:]),
		Size:        len(lfSrc),
	}}))
	crlfRes := runSearchTextCtx(t, crlfSrv, t.Context(), "CRLF_TOKEN_77")
	require.Len(t, crlfRes.Matches, 1)
	require.Equal(t, "HandleCRLF", crlfRes.Matches[0].SymbolName)
}

func TestSearchTextBaseNarrowedViewVerifiesAndEnriches(t *testing.T) {
	dir := t.TempDir()
	rel := "pkg/base.go"
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
	src := "package pkg\n\nfunc BaseFn() string {\n\treturn \"BASE_NARROW_TOKEN\"\n}\n"
	require.NoError(t, os.WriteFile(abs, []byte(src), 0o644))

	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "base.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: dir, Name: "repo"}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	mi := indexer.NewMultiIndexer(store, testRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	_, err = mi.TrackRepoCtx(t.Context(), gc.Repos[0])
	require.NoError(t, err)

	leases := graphview.NewLeaseManager()
	require.NoError(t, leases.RegisterRepositoryOwner(graphview.RepositoryOwner{
		GraphID: "g-repo", CheckoutID: "c-repo", Incarnation: "inc-1", RepoPrefix: "repo",
	}))
	mat := &graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: leases}

	srv := NewServer(query.NewEngine(store), store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})
	srv.SetMaterializer(mat)

	baseReader := newBaseGraphReader(store, "repo")
	require.NotNil(t, baseReader)

	// 1. Direct view:{kind:"base"} verifies and enriches cleanly.
	baseCtx := withRequestView(t.Context(), &requestView{
		kind:         requestViewKindBase,
		reader:       baseReader,
		baseNarrowed: true,
		declared:     baseGraphCompleteness(),
	})
	resDirect := runSearchTextCtx(t, srv, baseCtx, "BASE_NARROW_TOKEN")
	require.Len(t, resDirect.Matches, 1)
	require.Equal(t, "BaseFn", resDirect.Matches[0].SymbolName)

	// 2. baseGraphReader wrapped inside OverlaidView also verifies and enriches.
	ovCtx := WithOverlayView(baseCtx, graph.NewOverlaidView(baseReader, graph.NewOverlayLayer()))
	resOverlaid := runSearchTextCtx(t, srv, ovCtx, "BASE_NARROW_TOKEN")
	require.Len(t, resOverlaid.Matches, 1)
	require.Equal(t, "BaseFn", resOverlaid.Matches[0].SymbolName)

	// 3. contractIdentityLayer over contractCoreEdges resolves FileMetaRow via fileVersionReader.
	contractWrapped := graph.NewOverlaidViewWithLayer(
		newContractCoreEdges(baseReader, t.Context(), nil),
		&contractIdentityLayer{graph.NewOverlayLayer()},
	)
	metaRows, metaOK := readSelectedReviewFileVersions(t.Context(), fileVersionReader(contractWrapped), []graph.ConstantFileKey{
		{RepoPrefix: "repo", FilePath: "repo/pkg/base.go"},
	})
	require.True(t, metaOK)
	require.Contains(t, metaRows, graph.ConstantFileKey{RepoPrefix: "repo", FilePath: "repo/pkg/base.go"})
	contractIdxs := srv.verifyFileIndexesWithCheck(t.Context(), contractWrapped, []string{"repo/pkg/base.go"}, query.QueryOptions{}, nil)
	require.NotNil(t, contractIdxs["repo/pkg/base.go"])
	require.False(t, contractIdxs["repo/pkg/base.go"].saturated)
	_, gotName := contractIdxs["repo/pkg/base.go"].find(4)
	require.Equal(t, "BaseFn", gotName)

	// 4. An unrelated repo-wide AcquireBaseCorpusMutation lease does NOT
	// withhold an unchanged file (per-file witness replaces repo-wide BasePin).
	write, err := leases.AcquireBaseCorpusMutation(t.Context(), "repo", dir)
	require.NoError(t, err)
	duringMut := runSearchTextCtx(t, srv, baseCtx, "BASE_NARROW_TOKEN")
	require.Len(t, duringMut.Matches, 1)
	require.Equal(t, "BaseFn", duringMut.Matches[0].SymbolName, "unrelated repo lease must not withhold unchanged file")

	_, err = write.CompleteUnchanged("fp-v1")
	require.NoError(t, err)
	write.Release()

	afterMut := runSearchTextCtx(t, srv, baseCtx, "BASE_NARROW_TOKEN")
	require.Len(t, afterMut.Matches, 1)
	require.Equal(t, "BaseFn", afterMut.Matches[0].SymbolName)

	// 5. Stale disk file withholds attribution.
	require.NoError(t, os.WriteFile(abs, []byte("package pkg\n\n// shifted\nfunc BaseFn() string {\n\treturn \"BASE_NARROW_TOKEN\"\n}\n"), 0o644))
	stale := runSearchTextCtx(t, srv, baseCtx, "BASE_NARROW_TOKEN")
	require.Len(t, stale.Matches, 1)
	require.Empty(t, stale.Matches[0].SymbolID)
	require.Empty(t, stale.Matches[0].SymbolName)
}

func TestSearchTextWithholdsSymbolWhenEditorOverlayDiffersFromDisk(t *testing.T) {
	dir, runGit, writeFile := initDiffBudgetRepo(t)
	rel := "pkg/ov.go"
	diskSrc := "package pkg\n\nfunc DiskFunc() string {\n\treturn \"OVERLAY_TOKEN_42\"\n}\n"
	writeFile(rel, diskSrc)
	runGit("add", ".")
	runGit("commit", "-m", "init")

	srv, g, idx := indexSingleRepoServer(t, dir, config.Default().Index)

	// Unsaved editor overlay diverges from disk bytes -> search_text omits symbol.
	layer := graph.NewOverlayLayer()
	layer.MarkFile(rel, false)
	layer.AddNode(rel, &graph.Node{
		ID: rel + "::OverlayFunc", Name: "OverlayFunc", Kind: graph.KindFunction,
		FilePath: rel, StartLine: 1, EndLine: 6, Language: "go",
	})
	ovCtx := WithOverlayView(t.Context(), graph.NewOverlaidView(g, layer))
	ovCtx = withOverlayRequestSnapshot(ovCtx, &overlayRequestSnapshot{
		sessionID: "s1",
		canonical: true,
		files:     []daemon.OverlayFile{{Path: rel, Content: "package pkg\n\n// unsaved\nfunc OverlayFunc() {}\n"}},
	})
	diverged := runSearchTextCtx(t, srv, ovCtx, "OVERLAY_TOKEN_42")
	require.Len(t, diverged.Matches, 1)
	require.Empty(t, diverged.Matches[0].SymbolID)
	require.Empty(t, diverged.Matches[0].SymbolName)

	// Deleted file removed from disk & reindexed out of base graph, while an
	// editor overlay still serves line-span symbols for the vanished path ->
	// diff_context withholds vanished overlay symbols as unverified.
	require.NoError(t, os.Remove(filepath.Join(dir, filepath.FromSlash(rel))))
	_, err := idx.Index(dir)
	require.NoError(t, err)

	dc := runDiffContextCtx(t, srv, ovCtx, map[string]any{"scope": "unstaged", "format": "json"})
	requireCompleteFalse(t, dc.Complete)
	require.Contains(t, dc.UnverifiedFiles, rel)
	require.Empty(t, dc.Files, "vanished-path overlay symbols must not join unverified")
}

func TestDiffContextWithholdsStaleFileInsteadOfMixingSymbolAndSource(t *testing.T) {
	dir, runGit, writeFile := initDiffBudgetRepo(t)
	rel := "pkg/sched.go"
	v1 := strings.Join([]string{
		"package pkg",
		"",
		"func batchSymbolNeighbors() int {",
		"	return 1",
		"}",
		"",
		"func retrySymbolSuccessor() int {",
		"	return 2",
		"}",
		"",
	}, "\n")
	writeFile(rel, v1)
	runGit("add", ".")
	runGit("commit", "-m", "base")

	srv, _, idx := indexSingleRepoServer(t, dir, config.Default().Index)

	// Shift lines so retrySymbolSuccessor occupies batchSymbolNeighbors's old
	// range [3..5] with an unstaged edit, without reindexing.
	v2 := strings.Join([]string{
		"package pkg",
		"",
		"func retrySymbolSuccessor() int {",
		"	return 200",
		"}",
		"",
		"func batchSymbolNeighbors() int {",
		"	return 1",
		"}",
		"",
	}, "\n")
	writeFile(rel, v2)

	stale := runDiffContextCtx(t, srv, t.Context(), map[string]any{"scope": "unstaged", "format": "json"})
	requireCompleteFalse(t, stale.Complete)
	require.Contains(t, stale.UnverifiedFiles, rel)
	require.Empty(t, stale.Files)
	staleJSON, _ := json.Marshal(stale)
	require.NotContains(t, string(staleJSON), "batchSymbolNeighbors",
		"stale symbol ID itself must be withheld, not merely mismatched source")

	// After reindex, verified symbol and matching source are returned.
	require.NoError(t, idx.IndexFile(filepath.Join(dir, filepath.FromSlash(rel))))
	fresh := runDiffContextCtx(t, srv, t.Context(), map[string]any{"scope": "unstaged", "format": "json"})
	require.NotNil(t, fresh.Complete)
	require.True(t, *fresh.Complete)
	require.Empty(t, fresh.UnverifiedFiles)
	require.Len(t, fresh.Files, 1)
	var gotRetry *diffSymbolInfo
	for i := range fresh.Files[0].Symbols {
		if fresh.Files[0].Symbols[i].Name == "retrySymbolSuccessor" {
			gotRetry = &fresh.Files[0].Symbols[i]
		}
	}
	require.NotNil(t, gotRetry)
	require.Contains(t, gotRetry.Source, "func retrySymbolSuccessor()")
	require.Contains(t, gotRetry.Source, "return 200")

	// Routed worktree config file with a secret differing from its canonical
	// sibling is redacted directly from the verified worktree bytes.
	cfgDir, runCfgGit, writeCfg := initDiffBudgetRepo(t)
	writeCfg("config.yaml", "service:\n  api_key:\n    canonical-secret-aaa\n")
	runCfgGit("add", ".")
	runCfgGit("commit", "-m", "base-cfg")

	wt := filepath.Join(t.TempDir(), "wt-cfg")
	runGitT(t, cfgDir, "worktree", "add", "--detach", wt, "HEAD")
	wtYAML := "service:\n  api_key:\n    worktree-only-secret-999\n"
	require.NoError(t, os.WriteFile(filepath.Join(wt, "config.yaml"), []byte(wtYAML), 0o644))

	canonSrv, _, _ := indexSingleRepoServer(t, cfgDir, config.Default().Index)
	wtGraph := graph.New()
	wtIdx := indexer.New(wtGraph, testRegistry(), config.Default().Index, zap.NewNop())
	t.Cleanup(wtIdx.Close)
	_, err := wtIdx.Index(wt)
	require.NoError(t, err)

	wtCtx := withRequestView(t.Context(), &requestView{
		kind:         requestViewKindWorktree,
		viewRoot:     wt,
		reader:       wtGraph,
		materialized: &graphview.RepoView{},
	})
	wtRes := runDiffContextCtx(t, canonSrv, wtCtx, map[string]any{"scope": "unstaged", "format": "json"})
	require.NotNil(t, wtRes.Complete)
	require.True(t, *wtRes.Complete)
	wtJSON, _ := json.Marshal(wtRes)
	require.NotContains(t, string(wtJSON), "worktree-only-secret-999",
		"worktree-only secret must be redacted from verified worktree bytes")
	require.NotContains(t, string(wtJSON), "canonical-secret-aaa")
}

func TestDiffContextPartialStaleAndPureDeletion(t *testing.T) {
	dir, runGit, writeFile := initDiffBudgetRepo(t)
	writeFile("pkg/clean.go", "package pkg\n\nfunc CleanFn() int {\n\treturn 1\n}\n")
	writeFile("pkg/stale.go", "package pkg\n\nfunc StaleFn() int {\n\treturn 1\n}\n")
	runGit("add", ".")
	runGit("commit", "-m", "base")

	writeFile("pkg/clean.go", "package pkg\n\nfunc CleanFn() int {\n\treturn 2\n}\n")
	writeFile("pkg/stale.go", "package pkg\n\nfunc StaleFn() int {\n\treturn 2\n}\n")
	srv, _, _ := indexSingleRepoServer(t, dir, config.Default().Index)

	// Modify only pkg/stale.go again on disk without reindexing.
	writeFile("pkg/stale.go", "package pkg\n\n// extra line\nfunc StaleFn() int {\n\treturn 3\n}\n")

	dc := runDiffContextCtx(t, srv, t.Context(), map[string]any{"scope": "unstaged", "format": "json"})
	requireCompleteFalse(t, dc.Complete)
	require.Equal(t, []string{"pkg/stale.go"}, dc.UnverifiedFiles)
	require.Len(t, dc.Files, 1)
	require.Equal(t, "pkg/clean.go", dc.Files[0].FilePath)
	require.Len(t, dc.Files[0].Symbols, 1)
	require.Equal(t, "CleanFn", dc.Files[0].Symbols[0].Name)
	require.Contains(t, dc.Files[0].Symbols[0].Source, "return 2")

	// Compact mode reports both the verified symbol and the unverified path summary.
	compactReq := mcplib.CallToolRequest{}
	compactReq.Params.Name = "diff_context"
	compactReq.Params.Arguments = map[string]any{"scope": "unstaged", "compact": true}
	compactRes, err := srv.handleDiffContext(t.Context(), compactReq)
	require.NoError(t, err)
	require.False(t, compactRes.IsError)
	compactText := toolText(compactRes)
	require.Contains(t, compactText, "pkg/clean.go::CleanFn")
	require.Contains(t, compactText, "incomplete: 1 changed file(s) have unverified graph revision; symbol attribution withheld (pkg/stale.go)")

	// Clean pure-deletion hunk between two functions preserves StrictInsertAfter
	// without falsely matching the preceding function.
	delDir, runDelGit, writeDel := initDiffBudgetRepo(t)
	writeDel("pkg/gap.go", strings.Join([]string{
		"package pkg",
		"",
		"func First() int {",
		"	return 1",
		"}",
		"// delete me",
		"func Second() int {",
		"	return 2",
		"}",
		"",
	}, "\n"))
	runDelGit("add", ".")
	runDelGit("commit", "-m", "base")

	writeDel("pkg/gap.go", strings.Join([]string{
		"package pkg",
		"",
		"func First() int {",
		"	return 1",
		"}",
		"func Second() int {",
		"	return 2",
		"}",
		"",
	}, "\n"))
	delSrv, _, _ := indexSingleRepoServer(t, delDir, config.Default().Index)
	delRes := runDiffContextCtx(t, delSrv, t.Context(), map[string]any{"scope": "unstaged", "format": "json"})
	require.Empty(t, delRes.UnverifiedFiles)
	require.Empty(t, delRes.Files, "pure deletion between two functions must not falsely match First or Second")
	require.Equal(t, "no changes detected", delRes.Message)
}

func TestDiffContextCompareScopeRejectsDirtyWorkingTreeDrift(t *testing.T) {
	dir, runGit, writeFile := initDiffBudgetRepo(t)
	rel := "pkg/cmp.go"
	writeFile(rel, "package pkg\n\nfunc Alpha() int {\n\t// ctx-1\n\t// ctx-2\n\t// ctx-3\n\treturn 1\n}\n")
	runGit("add", ".")
	runGit("commit", "-m", "base")
	runGit("tag", "base-ref")

	writeFile(rel, "package pkg\n\nfunc Alpha() int {\n\t// ctx-1\n\t// ctx-2\n\t// ctx-3\n\treturn 2\n}\n")
	runGit("add", ".")
	runGit("commit", "-m", "change")

	// Rename enclosing declaration header in working tree while keeping hunk
	// body and surrounding context lines identical, then index working tree.
	writeFile(rel, "package pkg\n\nfunc Beta() int {\n\t// ctx-1\n\t// ctx-2\n\t// ctx-3\n\treturn 2\n}\n")
	srv, _, _ := indexSingleRepoServer(t, dir, config.Default().Index)

	// scope=compare diffs base-ref...HEAD; --full-index NewIndexOID is HEAD's
	// blob (Alpha), which does not match working-tree Beta -> withheld.
	dc := runDiffContextCtx(t, srv, t.Context(), map[string]any{
		"scope": "compare", "base_ref": "base-ref", "format": "json",
	})
	requireCompleteFalse(t, dc.Complete)
	require.Contains(t, dc.UnverifiedFiles, rel)
	require.Empty(t, dc.Files)

	// Malformed combined-hunk (@@@) merge conflict in unstaged diff is withheld.
	confDir, runConfGit, writeConf := initDiffBudgetRepo(t)
	writeConf("pkg/conf.go", "package pkg\n\nfunc C() int {\n\treturn 0\n}\n")
	runConfGit("add", ".")
	runConfGit("commit", "-m", "base")
	runConfGit("checkout", "-b", "side")
	writeConf("pkg/conf.go", "package pkg\n\nfunc C() int {\n\treturn 1\n}\n")
	runConfGit("add", ".")
	runConfGit("commit", "-m", "side")
	runConfGit("checkout", "main")
	writeConf("pkg/conf.go", "package pkg\n\nfunc C() int {\n\treturn 2\n}\n")
	runConfGit("add", ".")
	runConfGit("commit", "-m", "main")
	confSrv, _, _ := indexSingleRepoServer(t, confDir, config.Default().Index)
	mergeCmd := exec.Command("git", "merge", "side")
	mergeCmd.Dir = confDir
	mergeCmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
	)
	_ = mergeCmd.Run() // Expected non-zero exit due to merge conflict.

	confRes := runDiffContextCtx(t, confSrv, t.Context(), map[string]any{"scope": "unstaged", "format": "json"})
	requireCompleteFalse(t, confRes.Complete)
	require.Contains(t, confRes.UnverifiedFiles, "pkg/conf.go")

	// Newly added binary UTF-16 .ps1 script without graph metadata is withheld as
	// unverified, while a binary .png asset alongside a clean indexed .go file
	// remains exempt (complete: true / PASS).
	binDir, runBinGit, writeBin := initDiffBudgetRepo(t)
	writeBin("pkg/app.go", "package pkg\n\nfunc App() int {\n\treturn 1\n}\n")
	runBinGit("add", ".")
	runBinGit("commit", "-m", "base")
	runBinGit("tag", "base-ref")

	writeBin("pkg/app.go", "package pkg\n\nfunc App() int {\n\treturn 2\n}\n")
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d}
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "logo.png"), pngBytes, 0o644))
	runBinGit("add", ".")
	runBinGit("commit", "-m", "add-png")

	binSrv, _, _ := indexSingleRepoServer(t, binDir, config.Default().Index)
	pngReview := decodePRReviewFull(t, callPRReviewContext(t, binSrv, t.Context(), map[string]any{
		"base": "base-ref", "sections": "diff_context",
	}))
	require.True(t, pngReview.Complete)
	require.Equal(t, prReviewPass, pngReview.Verdict)
	require.Empty(t, pngReview.UnverifiedFiles)

	// Stage a UTF-16LE .ps1 script without indexing it -> git marks it Binary.
	utf16PS1 := []byte{0xFF, 0xFE, 'f', 0, 'u', 0, 'n', 0, 'c', 0, 't', 0, 'i', 0, 'o', 0, 'n', 0, ' ', 0, 'F', 0, '{', 0, '}', 0, '\n', 0}
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "deploy.ps1"), utf16PS1, 0o644))
	runBinGit("add", "deploy.ps1")
	ps1Res := runDiffContextCtx(t, binSrv, t.Context(), map[string]any{"scope": "staged", "format": "json"})
	requireCompleteFalse(t, ps1Res.Complete)
	require.Contains(t, ps1Res.UnverifiedFiles, "deploy.ps1")
}

// lateDriftReader wraps a graph.Reader to succeed on the first file-version
// batch and fail on the second (reverifyDiffFiles), modeling concurrent index
// drift without timing hooks.
type lateDriftReader struct {
	graph.Reader
	calls atomic.Int32
}

func (r *lateDriftReader) readReviewFileVersions(ctx context.Context, keys []graph.ConstantFileKey) (map[graph.ConstantFileKey]graph.FileMetaRow, bool) {
	if r.calls.Add(1) == 1 {
		return readSelectedReviewFileVersions(ctx, r.Reader, keys)
	}
	return map[graph.ConstantFileKey]graph.FileMetaRow{}, true
}

func TestPRReviewContextWarnsWithPathsAndExemptsManifests(t *testing.T) {
	dir, runGit, writeFile := initDiffBudgetRepo(t)
	writeFile("pkg/svc.go", "package pkg\n\n// header\nfunc Svc() int {\n\treturn 1\n}\n")
	writeFile("go.mod", "module example.com/test\n\ngo 1.24\n")
	writeFile("go.sum", "example.com/a v1.0.0 h1:abc=\n")
	writeFile(".gitignore", "*.tmp\n")
	writeFile("CLAUDE.md", "# Guide\nClean config.\n")
	runGit("add", ".")
	runGit("commit", "-m", "base")
	runGit("tag", "base-ref")

	// Clean diff modifying indexed .go alongside go.mod, go.sum, .gitignore -> PASS.
	writeFile("pkg/svc.go", "package pkg\n\n// header\nfunc Svc() int {\n\treturn 2\n}\n")
	writeFile("go.mod", "module example.com/test\n\ngo 1.25\n")
	writeFile("go.sum", "example.com/a v1.0.1 h1:def=\n")
	writeFile(".gitignore", "*.tmp\n*.log\n")
	runGit("add", ".")
	runGit("commit", "-m", "clean-with-manifests")

	srv, g, _ := indexSingleRepoServer(t, dir, config.Default().Index)

	cleanOut := decodePRReviewFull(t, callPRReviewContext(t, srv, t.Context(), map[string]any{
		"base": "base-ref", "audit_config": false,
	}))
	require.True(t, cleanOut.Complete)
	require.Equal(t, prReviewPass, cleanOut.Verdict)
	require.Empty(t, cleanOut.UnverifiedFiles)

	// Late invalidation on an admitted file whose symbol join returned zero
	// symbols (comment-only edit) still drops stale aggregate sections/gates,
	// preserves ConfigAudit, sets WARN + Complete=false, and lists the file.
	writeFile("pkg/svc.go", "package pkg\n\n// updated-comment\nfunc Svc() int {\n\treturn 2\n}\n")
	require.NoError(t, srv.indexer.IndexFile(filepath.Join(dir, "pkg/svc.go")))

	lateReader := &lateDriftReader{Reader: g}
	lateCtx := withRequestView(t.Context(), &requestView{kind: requestViewKindBase, reader: lateReader, baseNarrowed: true})
	lateOut := decodePRReviewFull(t, callPRReviewContext(t, srv, lateCtx, map[string]any{
		"scope": "unstaged", "audit_config": true,
	}))
	require.False(t, lateOut.Complete)
	require.Equal(t, prReviewWarn, lateOut.Verdict)
	require.Equal(t, []string{"pkg/svc.go"}, lateOut.UnverifiedFiles)
	require.Nil(t, lateOut.Verify)
	require.Nil(t, lateOut.Impact)
	require.Nil(t, lateOut.Contracts)
	require.Nil(t, lateOut.Guards)
	require.NotNil(t, lateOut.ConfigAudit, "independent audit_agent_config must survive late invalidation")
	var gateNames []string
	for _, gt := range lateOut.Gates {
		gateNames = append(gateNames, gt.Name)
		if gt.Name == "diff_context" {
			require.Equal(t, prReviewWarn, gt.Status)
			require.Contains(t, gt.Detail, "pkg/svc.go")
		}
	}
	require.Contains(t, gateNames, "diff_context")
	require.Contains(t, gateNames, "audit_agent_config")

	// Stale disk edit on .go -> WARN, unverified_files, GCX gate detail names path,
	// and !wantDiffCtx emits diff_attribution WARN gate naming the path.
	writeFile("pkg/svc.go", "package pkg\n\n// stale-on-disk\nfunc Svc() int {\n\treturn 99\n}\n")
	staleOut := decodePRReviewFull(t, callPRReviewContext(t, srv, t.Context(), map[string]any{
		"scope": "unstaged", "sections": "verify",
	}))
	require.False(t, staleOut.Complete)
	require.Equal(t, prReviewWarn, staleOut.Verdict)
	require.Contains(t, staleOut.UnverifiedFiles, "pkg/svc.go")
	st, ok := attrGateStatus(staleOut, "diff_attribution")
	require.True(t, ok)
	require.Equal(t, prReviewWarn, st)

	gcxRes := callPRReviewContext(t, srv, t.Context(), map[string]any{
		"scope": "unstaged", "format": "gcx", "audit_config": false,
	})
	require.Contains(t, toolText(gcxRes), "pkg/svc.go", "GCX gate detail must name unverified file paths")

	// Newly added unindexed .go file fails closed into unverified_files.
	writeFile("pkg/unindexed.go", "package pkg\n\nfunc BrandNew() {}\n")
	runGit("add", "pkg/unindexed.go")
	unidxOut := decodePRReviewFull(t, callPRReviewContext(t, srv, t.Context(), map[string]any{
		"scope": "staged", "audit_config": false,
	}))
	require.False(t, unidxOut.Complete)
	require.Equal(t, prReviewWarn, unidxOut.Verdict)
	require.Contains(t, unidxOut.UnverifiedFiles, "pkg/unindexed.go")
}

func TestSearchASTAnchorDriftAndCommandTransformRejection(t *testing.T) {
	dir := t.TempDir()
	rel := "pkg/long.go"
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))

	// >200-byte function with panic call and two callers (tests clean enrichment
	// on truncated match text + min_fan_in_of_enclosing_func).
	longComment := strings.Repeat("x", 220)
	v1 := strings.Join([]string{
		"package pkg",
		"",
		"func LongHot() {",
		"	// " + longComment,
		`	panic("boom")`,
		"}",
		"",
		"func CallerOne() { LongHot() }",
		"func CallerTwo() { LongHot() }",
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(abs, []byte(v1), 0o644))

	srv, _, idx := indexSingleRepoServer(t, dir, config.Default().Index)

	clean := callSearchAST(t, srv, map[string]any{
		"pattern":                      `((function_declaration name: (identifier) @name body: (block)) @match (#eq? @name "LongHot"))`,
		"language":                     "go",
		"min_fan_in_of_enclosing_func": float64(2),
	})
	require.Equal(t, float64(1), clean["total"])
	first := clean["matches"].([]any)[0].(map[string]any)
	require.Equal(t, "LongHot", first["symbol_name"])
	require.Contains(t, first["text"].(string), "…", "match text must be truncated beyond 200 bytes")

	// Capture v1 AST match directly, then edit a line OUTSIDE @match (CallerTwo)
	// and reindex v2 so disk matches graph v2 while @match line/text are identical.
	v1AST, err := astquery.Run(t.Context(), astquery.Options{
		Pattern:  `((call_expression function: (identifier) @fn) @match (#eq? @fn "panic"))`,
		Language: "go",
		Targets:  []astquery.Target{{AbsPath: abs, GraphPath: rel, Language: "go"}},
		Resolver: astquery.DefaultLanguageResolver,
	})
	require.NoError(t, err)
	require.Len(t, v1AST.Matches, 1)

	v2 := strings.Replace(v1, "func CallerTwo() { LongHot() }", "func CallerTwo() { /* changed */ LongHot() }", 1)
	require.NoError(t, os.WriteFile(abs, []byte(v2), 0o644))

	// Stale disk before reindex omits symbol_id/symbol_name in search_ast.
	staleAST := callSearchAST(t, srv, map[string]any{
		"pattern":  `((call_expression function: (identifier) @fn) @match (#eq? @fn "panic"))`,
		"language": "go",
	})
	require.Equal(t, float64(1), staleAST["total"])
	staleRow := staleAST["matches"].([]any)[0].(map[string]any)
	require.Empty(t, staleRow["symbol_id"])
	require.Empty(t, staleRow["symbol_name"])

	// Reindex v2, then pass v1's match (same line/text, stale SourceHash) to
	// enrichASTMatchesContext -> SourceHash mismatch withholds attribution.
	require.NoError(t, idx.IndexFile(abs))
	driftedMatches := append([]astquery.Match(nil), v1AST.Matches...)
	srv.enrichASTMatchesContext(t.Context(), driftedMatches)
	require.Empty(t, driftedMatches[0].SymbolID)
	require.Empty(t, driftedMatches[0].SymbolName)

	// Search-only strict ambiguity safety vs generic fileSymbolIndex.find.
	strictIdx := &fileSymbolIndex{strictAttribution: true}
	strictIdx.add(&graph.Node{ID: "f::outer", Name: "outer", Kind: graph.KindFunction, StartLine: 10, EndLine: 40})
	strictIdx.add(&graph.Node{ID: "f::inlineCl", Name: "inlineCl", Kind: graph.KindClosure, StartLine: 32, EndLine: 32})
	strictIdx.add(&graph.Node{ID: "f::multiCl", Name: "multiCl", Kind: graph.KindClosure, StartLine: 20, EndLine: 25})
	strictIdx.add(&graph.Node{ID: "f::eqA", Name: "eqA", Kind: graph.KindFunction, StartLine: 50, EndLine: 50})
	strictIdx.add(&graph.Node{ID: "f::eqB", Name: "eqB", Kind: graph.KindFunction, StartLine: 50, EndLine: 50})
	strictIdx.add(&graph.Node{ID: "f::csA", Name: "csA", Kind: graph.KindMethod, StartLine: 60, EndLine: 61})
	strictIdx.add(&graph.Node{ID: "f::csB", Name: "csB", Kind: graph.KindMethod, StartLine: 60, EndLine: 60})
	strictIdx.add(&graph.Node{ID: "f::endA", Name: "endA", Kind: graph.KindMethod, StartLine: 70, EndLine: 71})
	strictIdx.add(&graph.Node{ID: "f::endB", Name: "endB", Kind: graph.KindMethod, StartLine: 71, EndLine: 71})
	strictIdx.add(&graph.Node{ID: "f::PyCls", Name: "PyCls", Kind: graph.KindType, StartLine: 80, EndLine: 90})
	strictIdx.add(&graph.Node{ID: "f::PyLast", Name: "PyLast", Kind: graph.KindMethod, StartLine: 85, EndLine: 90})
	strictIdx.finalise()

	// Multiline AST match [32, 34] spanning past 1-line closure -> outer.
	owner, amb := strictIdx.smallestEnclosingRange(32, 34)
	require.False(t, amb)
	require.NotNil(t, owner)
	require.Equal(t, "f::outer", owner.ID)
	// Single-line match on line 32 containing inline closure -> nil + ambiguous.
	require.Nil(t, strictIdx.smallestEnclosing(32))
	owner32, amb32 := strictIdx.smallestEnclosingRange(32, 32)
	require.Nil(t, owner32)
	require.True(t, amb32)
	// Verified top-level line outside all symbols -> nil + NOT ambiguous.
	ownerTop, ambTop := strictIdx.smallestEnclosingRange(2, 2)
	require.Nil(t, ownerTop)
	require.False(t, ambTop)
	// Strictly interior line of multiline closure -> multiCl; boundaries -> nil.
	innerCl := strictIdx.smallestEnclosing(22)
	require.NotNil(t, innerCl)
	require.Equal(t, "f::multiCl", innerCl.ID)
	require.Nil(t, strictIdx.smallestEnclosing(20))
	require.Nil(t, strictIdx.smallestEnclosing(25))
	// Equal-span, unequal-span shared-start, and non-type shared-end siblings -> nil.
	require.Nil(t, strictIdx.smallestEnclosing(50))
	require.Nil(t, strictIdx.smallestEnclosing(60))
	require.Nil(t, strictIdx.smallestEnclosing(71))
	// Python class final method sharing EndLine with KindType -> preserved.
	pyMethod := strictIdx.smallestEnclosing(90)
	require.NotNil(t, pyMethod)
	require.Equal(t, "f::PyLast", pyMethod.ID)

	// Generic fileSymbolIndex (strictAttribution: false) keeps deterministic tie-break.
	genericIdx := &fileSymbolIndex{syms: strictIdx.syms}
	gotID, _ := genericIdx.find(50)
	require.Equal(t, "f::eqA", gotID)

	// Configured external command transform is rejected safely without executing it.
	cmdDir := t.TempDir()
	markerFile := filepath.Join(t.TempDir(), "should-not-exist.txt")
	cmdFile := filepath.Join(cmdDir, "x.go")
	cmdSrc := "package x\n\nfunc CmdFn() string {\n\treturn \"CMD_TRANSFORM_TOKEN\"\n}\n"
	require.NoError(t, os.WriteFile(cmdFile, []byte(cmdSrc), 0o644))

	cmdCfg := config.Default().Index
	cmdArgv := []string{"sh", "-c", `touch "$1"`, "_", markerFile}
	if runtime.GOOS == "windows" {
		cmdArgv = []string{"cmd", "/c", "echo ran>" + markerFile}
	}
	cmdCfg.Transforms = []config.TransformRule{{
		Name:       "sentinel-cmd",
		Extensions: []string{".go"},
		Command:    cmdArgv,
	}}
	cmdGraph := graph.New()
	cmdIdx := indexer.New(cmdGraph, testRegistry(), cmdCfg, zap.NewNop())
	t.Cleanup(cmdIdx.Close)
	cmdIdx.SetRootPath(cmdDir)
	_, _, safe := cmdIdx.CoordinateSafeContentIdentity("x.go", "x.go", []byte(cmdSrc))
	require.False(t, safe, "matching command transform must fail CoordinateSafeContentIdentity closed")

	// Seed FileMetaRow + node directly (so Index() never runs the command either)
	// and verify search_text withholds symbol enrichment without executing the command.
	seedTestFileMeta(t, cmdGraph, "", "x.go", cmdSrc)
	cmdGraph.AddNode(&graph.Node{
		ID: "x.go::CmdFn", Name: "CmdFn", Kind: graph.KindFunction,
		FilePath: "x.go", Language: "go", StartLine: 3, EndLine: 5,
	})
	cmdSrv := NewServer(query.NewEngine(cmdGraph), cmdGraph, cmdIdx, nil, zap.NewNop(), nil)
	enr, _ := cmdSrv.enrichTextMatchesContext(t.Context(), []trigram.Match{
		{Path: "x.go", Line: 4, Text: "\treturn \"CMD_TRANSFORM_TOKEN\""},
	}, query.QueryOptions{})
	require.Len(t, enr, 1)
	require.Empty(t, enr[0].SymbolID)
	require.Empty(t, enr[0].SymbolName)
	_, statErr := os.Stat(markerFile)
	require.True(t, os.IsNotExist(statErr), "command transform must never execute during verification")
}

func gitMutationSearchFixture(t *testing.T) (*Server, *store_sqlite.Store, context.Context, string, func(...string)) {
	t.Helper()
	selectedProjectionRegistry(t)
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_PROJECTION", "1")
	root, runGit, writeFile := initDiffBudgetRepo(t)
	writeFile("main.go", "package sample\n\nfunc ExistingFn() string {\n\treturn \"EXISTING\"\n}\n")
	runGit("add", ".")
	runGit("commit", "-m", "base")

	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "local-ack-git.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	idx := indexer.New(store, testRegistry(), config.Default().Index, zap.NewNop())
	t.Cleanup(idx.Close)
	_, err = idx.Index(root)
	require.NoError(t, err)
	backend := search.NewSymbolSearcherBackend(store)
	engine := query.NewEngine(store)
	engine.SetSearch(backend)
	s := NewServer(engine, store, idx, nil, zap.NewNop(), nil, MultiRepoOptions{EditAckMode: config.EditAckLocal})
	pending := make(chan indexer.MutationResult)
	t.Cleanup(func() { close(pending) })
	s.SetWatcher(mutationTestWatcher{done: pending})
	const session = "agent-loop-local-ack"
	require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { s.DisconnectSession(session) })
	ctx := s.WithClientSession(WithSessionID(t.Context(), session), session)
	s.NoteSessionToolPolicy(session, "full", "defer")
	require.NotNil(t, s.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"agent-loop-test","version":"1"}}}`)))
	s.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	return s, store, ctx, root, runGit
}

func TestAgentLoopLocalAckEditAttributedInDiffContextPRReviewAndSearchText(t *testing.T) {
	t.Run("canonical_edit_and_new_file", func(t *testing.T) {
		s, store, ctx, root, runGit := gitMutationSearchFixture(t)
		mainPath := filepath.Join(root, "main.go")

		// Local-ack edit_file adds LocalAckAdded while publication is blocked.
		editRes := snapshotRegisteredCall(t, s, ctx, 10, "edit_file", map[string]any{
			"path":       mainPath,
			"old_string": "func ExistingFn() string {\n\treturn \"EXISTING\"\n}\n",
			"new_string": "func ExistingFn() string {\n\treturn \"EXISTING\"\n}\n\nfunc LocalAckAdded() string {\n\treturn \"LOCAL_ACK_BODY_TOKEN\"\n}\n",
			"format":     "json",
		})
		require.False(t, editRes.IsError, resultText(editRes))
		editBody := extractTextResult(t, editRes)
		require.Equal(t, "local", editBody["ack_mode"])
		require.Equal(t, "committed", editBody["disk_status"])
		require.Equal(t, "pending", editBody["graph_status"])
		// Confirm the backing store does NOT yet contain the new symbol.
		require.Nil(t, store.GetNode("main.go::LocalAckAdded"))

		// 1. Immediate search_text attributes LocalAckAdded during publication lag.
		searchRes := snapshotRegisteredCall(t, s, ctx, 11, "search_text", map[string]any{
			"query": "LOCAL_ACK_BODY_TOKEN", "format": "json",
		})
		require.False(t, searchRes.IsError, resultText(searchRes))
		var stOut attrSearchTextResponse
		require.NoError(t, json.Unmarshal([]byte(resultText(searchRes)), &stOut))
		require.Len(t, stOut.Matches, 1)
		require.Equal(t, "main.go::LocalAckAdded", stOut.Matches[0].SymbolID)
		require.Equal(t, "LocalAckAdded", stOut.Matches[0].SymbolName)

		// 2. Immediate diff_context attributes LocalAckAdded with complete=true and matching source.
		dcRes := snapshotRegisteredCall(t, s, ctx, 12, "diff_context", map[string]any{
			"scope": "unstaged", "format": "json",
		})
		require.False(t, dcRes.IsError, resultText(dcRes))
		var dcOut diffContextResponse
		require.NoError(t, json.Unmarshal([]byte(resultText(dcRes)), &dcOut))
		require.NotNil(t, dcOut.Complete)
		require.True(t, *dcOut.Complete)
		require.Empty(t, dcOut.UnverifiedFiles)
		require.Len(t, dcOut.Files, 1)
		var foundAdded *diffSymbolInfo
		for i := range dcOut.Files[0].Symbols {
			if dcOut.Files[0].Symbols[i].Name == "LocalAckAdded" {
				foundAdded = &dcOut.Files[0].Symbols[i]
			}
		}
		require.NotNil(t, foundAdded, "diff_context must attribute LocalAckAdded during publication lag")
		require.Contains(t, foundAdded.Source, "LOCAL_ACK_BODY_TOKEN")

		// 3. Immediate pr_review_context attributes LocalAckAdded with complete=true and verdict=PASS.
		prRes := snapshotRegisteredCall(t, s, ctx, 13, "pr_review_context", map[string]any{
			"scope": "unstaged", "audit_config": false, "format": "json",
		})
		prOut := decodePRReviewFull(t, prRes)
		require.True(t, prOut.Complete)
		require.Equal(t, prReviewPass, prOut.Verdict)
		require.Empty(t, prOut.UnverifiedFiles)
		require.Positive(t, prOut.ChangedSymbols)
		var prFound bool
		for _, sym := range prOut.DiffContext {
			if sym.Name == "LocalAckAdded" {
				prFound = true
			}
		}
		require.True(t, prFound, "pr_review_context must attribute LocalAckAdded during publication lag")

		// 4. Local-ack write_file creating a brand-new file -> immediate search_text
		// attribution, and after `git add -N` -> immediate diff_context attribution.
		newPath := filepath.Join(root, "brand_new.go")
		writeRes := snapshotRegisteredCall(t, s, ctx, 14, "write_file", map[string]any{
			"path":    newPath,
			"content": "package sample\n\nfunc BrandNewLocalAck() string {\n\treturn \"BRAND_NEW_LOCAL_ACK_TOKEN\"\n}\n",
			"format":  "json",
		})
		require.False(t, writeRes.IsError, resultText(writeRes))
		require.Nil(t, store.GetNode("brand_new.go::BrandNewLocalAck"))

		newSearch := snapshotRegisteredCall(t, s, ctx, 15, "search_text", map[string]any{
			"query": "BRAND_NEW_LOCAL_ACK_TOKEN", "format": "json",
		})
		require.False(t, newSearch.IsError, resultText(newSearch))
		var newST attrSearchTextResponse
		require.NoError(t, json.Unmarshal([]byte(resultText(newSearch)), &newST))
		require.Len(t, newST.Matches, 1)
		require.Equal(t, "brand_new.go::BrandNewLocalAck", newST.Matches[0].SymbolID)
		require.Equal(t, "BrandNewLocalAck", newST.Matches[0].SymbolName)

		runGit("add", "-N", "brand_new.go")
		newDCRes := snapshotRegisteredCall(t, s, ctx, 16, "diff_context", map[string]any{
			"scope": "unstaged", "format": "json",
		})
		require.False(t, newDCRes.IsError, resultText(newDCRes))
		var newDC diffContextResponse
		require.NoError(t, json.Unmarshal([]byte(resultText(newDCRes)), &newDC))
		require.NotNil(t, newDC.Complete)
		require.True(t, *newDC.Complete)
		require.Empty(t, newDC.UnverifiedFiles)
		var foundBrandNew bool
		for _, grp := range newDC.Files {
			for _, sym := range grp.Symbols {
				if sym.Name == "BrandNewLocalAck" && strings.Contains(sym.Source, "BRAND_NEW_LOCAL_ACK_TOKEN") {
					foundBrandNew = true
				}
			}
		}
		require.True(t, foundBrandNew, "diff_context must attribute new write_file symbol after git add -N")
	})

	t.Run("linked_worktree_blocked_publication", func(t *testing.T) {
		t.Setenv("GORTEX_TOOLS", "full")
		t.Setenv("GORTEX_PROJECTION", "1")
		t.Setenv("GORTEX_QUERY_LOG_DISABLE", "1")
		selectedProjectionRegistry(t)

		f, blocker := newBlockedLifecycleFixture(t)
		const (
			path      = "repo/edit.go"
			oldSource = "func New() {}"
			newSource = "func LifecycleBlocked() {}"
		)
		ctx := WithSessionCWD(guardE2ESession(t, f.srv, "wt-attr-blocked"), f.worktree)
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		written := guardE2ECall(t, f.srv, ctx, 2, "edit_file", map[string]any{
			"path": path, "old_string": oldSource, "new_string": newSource, "format": "json",
		})
		ack := lifecycleResultPayload(t, written)
		require.Equal(t, "applied", ack["status"])
		require.Equal(t, "pending", ack["graph_status"])

		select {
		case <-blocker.entered:
		case <-ctx.Done():
			t.Fatal("linked worktree refresh did not reach blocked parser")
		}
		route, found, err := f.store.Catalog().GetCheckoutRoute(ctx, f.checkoutID)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, store_sqlite.RoutePending, route.State)

		// diff_context must diff the edited linked worktree (NEVER primary!) and
		// attribute LifecycleBlocked through its live pending projection.
		dcRes := guardE2ECall(t, f.srv, ctx, 3, "diff_context", map[string]any{
			"scope": "unstaged", "format": "json",
		})
		require.False(t, dcRes.IsError, resultText(dcRes))
		var dcOut diffContextResponse
		require.NoError(t, json.Unmarshal([]byte(resultText(dcRes)), &dcOut))
		require.NotNil(t, dcOut.Complete)
		require.True(t, *dcOut.Complete)
		require.Empty(t, dcOut.UnverifiedFiles)
		var foundWT bool
		for _, grp := range dcOut.Files {
			for _, sym := range grp.Symbols {
				if sym.Name == "LifecycleBlocked" && strings.Contains(sym.Source, newSource) {
					foundWT = true
				}
			}
		}
		require.True(t, foundWT, "diff_context on RoutePending linked worktree must attribute LifecycleBlocked")

		// search_text on RoutePending linked worktree preserves the documented
		// lexical source-only lane (symbols_enriched: false).
		stRes := guardE2ECall(t, f.srv, ctx, 4, "search_text", map[string]any{
			"query": "LifecycleBlocked", "format": "json",
		})
		require.False(t, stRes.IsError, resultText(stRes))
		stPayload := lifecycleResultPayload(t, stRes)
		require.Equal(t, false, stPayload["symbols_enriched"])
		rawMatches, ok := stPayload["matches"].([]any)
		require.True(t, ok)
		require.NotEmpty(t, rawMatches)
	})

	t.Run("pending_entry_superseded_mid_request_fails_closed", func(t *testing.T) {
		s, store, ctx, root, _ := gitMutationSearchFixture(t)
		mainPath := filepath.Join(root, "main.go")

		editRes := snapshotRegisteredCall(t, s, ctx, 20, "edit_file", map[string]any{
			"path":       mainPath,
			"old_string": "func ExistingFn() string {\n\treturn \"EXISTING\"\n}\n",
			"new_string": "func ExistingFn() string {\n\treturn \"EXISTING\"\n}\n\nfunc LocalAckV1() string {\n\treturn \"V1_TOKEN\"\n}\n",
			"format":     "json",
		})
		require.False(t, editRes.IsError, resultText(editRes))

		// Hook readReviewFileVersions to supersede main.go's live pending entry
		// with a newer entry right after the initial Phase-3 metadata batch,
		// before reverifyDiffFiles runs.
		var supersedeOnce sync.Once
		supersedeReader := &selectiveLateDriftReader{
			Reader: store,
			onVersionCall: func(call int32) {
				if call != 1 {
					return
				}
				supersedeOnce.Do(func() {
					v2Bytes := []byte("package sample\n\nfunc ExistingFn() string {\n\treturn \"EXISTING\"\n}\n\nfunc LocalAckV2() string {\n\treturn \"V2_TOKEN\"\n}\n")
					require.NoError(t, os.WriteFile(mainPath, v2Bytes, 0o644))
					stamp, err := statDiskStamp(mainPath)
					require.NoError(t, err)
					proj, err := s.indexer.ProjectSource(context.Background(), mainPath, v2Bytes)
					require.NoError(t, err)
					// Allocate a real newer write sequence even after other tests have committed writes.
					v2Entry := newProjectionEntry(mainPath, s.indexer.RepoPrefix(), proj, v2Bytes, mutationDiskCommitSequence.Add(1), stamp)
					require.NoError(t, pendingFileProjections.publish(v2Entry))
				})
			},
		}

		prCtx := withRequestView(ctx, &requestView{
			kind:         requestViewKindBase,
			reader:       supersedeReader,
			baseNarrowed: true,
		})
		prOut := decodePRReviewFull(t, callPRReviewContext(t, s, prCtx, map[string]any{
			"scope": "unstaged", "audit_config": false,
		}))
		require.False(t, prOut.Complete, "superseded pending entry must fail closed")
		require.Equal(t, prReviewWarn, prOut.Verdict)
		require.Contains(t, prOut.UnverifiedFiles, "main.go")
		require.Empty(t, prOut.DiffContext, "stale LocalAckV1 must not be returned after mid-request supersession")
	})
}

func TestConcurrentUnrelatedPublicationKeepsUnchangedFileAttributed(t *testing.T) {
	selectedProjectionRegistry(t)
	dir, runGit, writeFile := initDiffBudgetRepo(t)
	writeFile("pkg/target.go", "package pkg\n\nfunc TargetFn() string {\n\treturn \"TARGET_UNRELATED_PUB_TOKEN\"\n}\n")
	writeFile("pkg/other.go", "package pkg\n\nfunc OtherFn() int {\n\treturn 1\n}\n")
	runGit("add", ".")
	runGit("commit", "-m", "base")

	writeFile("pkg/target.go", "package pkg\n\nfunc TargetFn() string {\n\treturn \"TARGET_UNRELATED_PUB_TOKEN\" // edited\n}\n")
	srv, g, idx := indexSingleRepoServer(t, dir, config.Default().Index)

	otherAbs := filepath.Join(dir, "pkg", "other.go")
	targetAbs := filepath.Join(dir, "pkg", "target.go")

	// 1. Hold an active per-file replacement on pkg/other.go (FileReplaceEpoch("pkg/other.go").InFlight == true)
	// AND publish + drop an unrelated pending entry on pkg/other.go while
	// target.go stays attributed in both search_text and diff_context.
	writeFile("pkg/other.go", "package pkg\n\nfunc OtherFn() int {\n\treturn 2\n}\n\nfunc OtherAdded() int {\n\treturn 3\n}\n")
	otherEntered := make(chan struct{})
	otherRelease := make(chan struct{})
	var otherOnce sync.Once
	restoreOther := indexer.SetStructuralReplaceHookForTest(func(writer string, paths []string) {
		if (writer == "indexFile" || writer == "structuralBatch") && len(paths) > 0 && strings.HasSuffix(paths[0], "pkg/other.go") {
			otherOnce.Do(func() { close(otherEntered) })
			<-otherRelease
		}
	})
	otherDone := make(chan error, 1)
	go func() { otherDone <- idx.IndexFile(otherAbs) }()
	t.Cleanup(func() {
		releaseOnce(otherRelease)
		restoreOther()
	})
	<-otherEntered
	require.True(t, idx.FileReplaceEpoch("pkg/other.go").InFlight)
	require.False(t, idx.FileReplaceEpoch("pkg/target.go").InFlight)

	// Also publish and drop an unrelated pending entry on pkg/other.go.
	otherBytes, err := os.ReadFile(otherAbs)
	require.NoError(t, err)
	otherStamp, err := statDiskStamp(otherAbs)
	require.NoError(t, err)
	otherProj, err := idx.ProjectSource(t.Context(), otherAbs, otherBytes)
	require.NoError(t, err)
	otherEntry := newProjectionEntry(otherAbs, idx.RepoPrefix(), otherProj, otherBytes, 99, otherStamp)
	require.NoError(t, pendingFileProjections.publish(otherEntry))
	pendingFileProjections.drop(otherEntry)

	st := runSearchTextCtx(t, srv, t.Context(), "TARGET_UNRELATED_PUB_TOKEN")
	require.Len(t, st.Matches, 1)
	require.Equal(t, "TargetFn", st.Matches[0].SymbolName)

	dc := runDiffContextCtx(t, srv, t.Context(), map[string]any{"scope": "unstaged", "format": "json"})
	require.NotEmpty(t, dc.Files)
	require.Equal(t, "pkg/target.go", dc.Files[0].FilePath)
	require.Equal(t, "TargetFn", dc.Files[0].Symbols[0].Name)

	releaseOnce(otherRelease)
	require.NoError(t, <-otherDone)
	restoreOther()

	// 2. Hold an active per-file replacement on pkg/target.go itself (at
	// structuralBatchAdded, after new nodes are added, with FileMetaRow matching
	// disk) -> FileReplaceEpoch.InFlight alone must withhold attribution in BOTH
	// search_text and diff_context until replacement completes.
	targetV2 := "package pkg\n\nfunc TargetFn() string {\n\treturn \"TARGET_UNRELATED_PUB_TOKEN\" // edited\n}\n\nfunc TargetAdded() {}\n"
	writeFile("pkg/target.go", targetV2)
	targetEntered := make(chan struct{})
	targetRelease := make(chan struct{})
	var targetOnce sync.Once
	restoreTarget := indexer.SetStructuralReplaceHookForTest(func(writer string, paths []string) {
		if (writer == "indexFile" || writer == "structuralBatchAdded") && len(paths) > 0 && strings.HasSuffix(paths[0], "pkg/target.go") {
			targetOnce.Do(func() { close(targetEntered) })
			<-targetRelease
		}
	})
	targetDone := make(chan error, 1)
	go func() { targetDone <- idx.IndexFile(targetAbs) }()
	t.Cleanup(func() {
		releaseOnce(targetRelease)
		restoreTarget()
	})
	<-targetEntered
	require.True(t, idx.FileReplaceEpoch("pkg/target.go").InFlight)
	// Seed matching FileMetaRow so ONLY FileReplaceEpoch.InFlight causes rejection.
	seedTestFileMeta(t, g, "", "pkg/target.go", targetV2)

	duringST := runSearchTextCtx(t, srv, t.Context(), "TARGET_UNRELATED_PUB_TOKEN")
	require.Len(t, duringST.Matches, 1)
	require.Empty(t, duringST.Matches[0].SymbolID, "in-flight replacement on target.go must withhold attribution")

	duringDC := runDiffContextCtx(t, srv, t.Context(), map[string]any{"scope": "unstaged", "format": "json"})
	requireCompleteFalse(t, duringDC.Complete)
	require.Contains(t, duringDC.UnverifiedFiles, "pkg/target.go")

	releaseOnce(targetRelease)
	require.NoError(t, <-targetDone)
	restoreTarget()

	afterST := runSearchTextCtx(t, srv, t.Context(), "TARGET_UNRELATED_PUB_TOKEN")
	require.Len(t, afterST.Matches, 1)
	require.Equal(t, "TargetFn", afterST.Matches[0].SymbolName)

	// 3. MultiIndexer whole-repo rebuild (RepositoryReindexState) withholds target.go
	// while rebuilding and resumes once rebuild completes.
	miDir := t.TempDir()
	miFile := filepath.Join(miDir, "pkg", "mi.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(miFile), 0o755))
	require.NoError(t, os.WriteFile(miFile, []byte("package pkg\n\nfunc MIFn() string {\n\treturn \"MI_REBUILD_TOKEN\"\n}\n"), 0o644))
	miStore, err := store_sqlite.Open(filepath.Join(t.TempDir(), "mi-rebuild.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = miStore.Close() })
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: miDir, Name: "mirepo"}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	mi := indexer.NewMultiIndexer(miStore, testRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	_, err = mi.TrackRepoCtx(t.Context(), gc.Repos[0])
	require.NoError(t, err)
	miSrv := NewServer(query.NewEngine(miStore), miStore, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm, MultiIndexer: mi,
	})

	repoEntered := make(chan struct{})
	repoRelease := make(chan struct{})
	var repoOnce sync.Once
	restoreRepo := indexer.SetStructuralReplaceHookForTest(func(writer string, paths []string) {
		if writer == "repository" {
			repoOnce.Do(func() { close(repoEntered) })
			<-repoRelease
		}
	})
	repoDone := make(chan error, 1)
	go func() {
		_, reErr := mi.IndexRepoCtx(context.Background(), "mirepo")
		repoDone <- reErr
	}()
	t.Cleanup(func() {
		releaseOnce(repoRelease)
		restoreRepo()
	})
	<-repoEntered
	_, rebuilding := mi.RepositoryReindexState()
	require.Contains(t, rebuilding, "mirepo")

	duringMI := runSearchTextCtx(t, miSrv, t.Context(), "MI_REBUILD_TOKEN")
	require.Len(t, duringMI.Matches, 1)
	require.Empty(t, duringMI.Matches[0].SymbolID, "whole-repo rebuild must withhold attribution")

	releaseOnce(repoRelease)
	require.NoError(t, <-repoDone)
	restoreRepo()

	afterMI := runSearchTextCtx(t, miSrv, t.Context(), "MI_REBUILD_TOKEN")
	require.Len(t, afterMI.Matches, 1)
	require.Equal(t, "MIFn", afterMI.Matches[0].SymbolName)
}

// selectiveLateDriftReader drops dropPath on the second (and later) file-version
// batch, or cumulatively drops paths configured in dropByCall (keyed by 1-based
// call number), and optionally stalls impact edge walks or runs hooks for
// deterministic concurrency tests.
type selectiveLateDriftReader struct {
	graph.Reader
	dropPath             string
	dropByCall           map[int32][]string
	onVersionCall        func(call int32)
	onFirstImpact        func()
	firstImpactOnce      sync.Once
	versionCall          atomic.Int32
	stallAt              int64
	stallOnRecomputeCall int64
	impactCalls          atomic.Int64
	recomputeImpactCalls atomic.Int64
	stalled              atomic.Bool
}

func (r *selectiveLateDriftReader) readReviewFileVersions(ctx context.Context, keys []graph.ConstantFileKey) (map[graph.ConstantFileKey]graph.FileMetaRow, bool) {
	rows, ok := readSelectedReviewFileVersions(ctx, r.Reader, keys)
	call := r.versionCall.Add(1)
	if r.onVersionCall != nil {
		r.onVersionCall(call)
	}
	if !ok || call == 1 {
		return rows, ok
	}
	dropped := make(map[string]bool)
	if r.dropPath != "" {
		dropped[r.dropPath] = true
	}
	for c, paths := range r.dropByCall {
		if c <= call {
			for _, p := range paths {
				dropped[p] = true
			}
		}
	}
	if len(dropped) == 0 {
		return rows, true
	}
	filtered := make(map[graph.ConstantFileKey]graph.FileMetaRow, len(rows))
	for k, v := range rows {
		if dropped[k.FilePath] {
			continue
		}
		filtered[k] = v
	}
	return filtered, true
}

func (r *selectiveLateDriftReader) GetInEdgesByNodeIDsContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	if r.onFirstImpact != nil {
		r.firstImpactOnce.Do(r.onFirstImpact)
	}
	n := r.impactCalls.Add(1)
	if r.versionCall.Load() >= 2 {
		rc := r.recomputeImpactCalls.Add(1)
		if r.stallOnRecomputeCall > 0 && rc >= r.stallOnRecomputeCall {
			r.stalled.Store(true)
			<-ctx.Done()
			return nil, true, ctx.Err()
		}
	}
	if r.stallAt > 0 && n >= r.stallAt {
		r.stalled.Store(true)
		<-ctx.Done()
		return nil, true, ctx.Err()
	}
	all := r.GetInEdgesByNodeIDs(ids)
	out := make(map[string][]*graph.Edge, len(all))
	count := 0
	for _, id := range ids {
		for _, edge := range all[id] {
			if count >= limit {
				return out, true, nil
			}
			out[id] = append(out[id], edge)
			count++
		}
	}
	return out, false, nil
}

func TestPRReviewContextPreservesBlockOnPartialLateDrift(t *testing.T) {
	t.Run("guard_block_preserved_when_sibling_symbol_file_drifts", func(t *testing.T) {
		dir, runGit, writeFile := initDiffBudgetRepo(t)
		writeFile("internal/infra/db.go", "package infra\n\nfunc Query() int { return 1 }\n")
		writeFile("internal/domain/a.go", "package domain\n\nimport \"example.com/internal/infra\"\n\nfunc DomainFn() int {\n\treturn infra.Query()\n}\n")
		writeFile("pkg/b.go", "package pkg\n\nfunc SiblingFn() int {\n\treturn 1\n}\n")
		runGit("add", ".")
		runGit("commit", "-m", "base")

		writeFile("internal/domain/a.go", "package domain\n\nimport \"example.com/internal/infra\"\n\nfunc DomainFn() int {\n\treturn infra.Query() + 1\n}\n")
		writeFile("pkg/b.go", "package pkg\n\nfunc SiblingFn() int {\n\treturn 2\n}\n")

		srv, g, _ := indexSingleRepoServer(t, dir, config.Default().Index)
		// Ensure the domain -> infra call edge exists for EvaluateArchitecture.
		g.AddEdge(&graph.Edge{
			From: "internal/domain/a.go::DomainFn",
			To:   "internal/infra/db.go::Query",
			Kind: graph.EdgeCalls,
		})
		srv.SetArchitecture(config.ArchitectureConfig{
			Layers: map[string]config.LayerRule{
				"domain": {Paths: []string{"internal/domain/**"}, Deny: []string{"*"}},
				"infra":  {Paths: []string{"internal/infra/**"}, Allow: []string{"domain"}},
			},
		})

		driftReader := &selectiveLateDriftReader{Reader: g, dropPath: "pkg/b.go"}
		ctx := withRequestView(t.Context(), &requestView{kind: requestViewKindBase, reader: driftReader, baseNarrowed: true})
		out := decodePRReviewFull(t, callPRReviewContext(t, srv, ctx, map[string]any{
			"scope": "unstaged", "audit_config": false,
		}))

		require.False(t, out.Complete)
		require.Equal(t, prReviewBlock, out.Verdict, "verified BLOCK from internal/domain/a.go must never downgrade to WARN when pkg/b.go drifts late")
		require.Equal(t, []string{"pkg/b.go"}, out.UnverifiedFiles)
		st, ok := attrGateStatus(out, "guards")
		require.True(t, ok)
		require.Equal(t, prReviewBlock, st)
	})

	t.Run("critical_impact_preserved_when_comment_only_file_drifts_with_expired_budget", func(t *testing.T) {
		dir, runGit, writeFile := initDiffBudgetRepo(t)
		writeFile("pkg/a.go", "package pkg\n\nfunc CoreHub() int {\n\treturn 1\n}\n")
		writeFile("pkg/b.go", "package pkg\n\n// comment-v1\nfunc Helper() int {\n\treturn 1\n}\n")
		runGit("add", ".")
		runGit("commit", "-m", "base")

		// Edit CoreHub in pkg/a.go and only a comment outside functions in pkg/b.go.
		writeFile("pkg/a.go", "package pkg\n\nfunc CoreHub() int {\n\treturn 2\n}\n")
		writeFile("pkg/b.go", "package pkg\n\n// comment-v2\nfunc Helper() int {\n\treturn 1\n}\n")

		srv, g, _ := indexSingleRepoServer(t, dir, config.Default().Index)
		// Give CoreHub 25 direct callers so AnalyzeImpact scores CRITICAL.
		for i := 0; i < 25; i++ {
			cid := fmt.Sprintf("pkg/caller_%02d.go::Call%02d", i, i)
			g.AddNode(&graph.Node{
				ID: cid, Name: fmt.Sprintf("Call%02d", i), Kind: graph.KindFunction,
				FilePath: fmt.Sprintf("pkg/caller_%02d.go", i), Language: "go", StartLine: 1, EndLine: 3,
			})
			g.AddEdge(&graph.Edge{From: cid, To: "pkg/a.go::CoreHub", Kind: graph.EdgeCalls})
		}
		// Tight impact budget: allow initial composite + per-file walks, then stall
		// any subsequent impact walk to prove expired-budget recompute cannot downgrade BLOCK.
		srv.diffImpactBudget = 120 * time.Millisecond
		driftReader := &selectiveLateDriftReader{Reader: g, dropPath: "pkg/b.go", stallAt: 6}
		ctx := withRequestView(t.Context(), &requestView{kind: requestViewKindBase, reader: driftReader, baseNarrowed: true})
		out := decodePRReviewFull(t, callPRReviewContext(t, srv, ctx, map[string]any{
			"scope": "unstaged", "audit_config": false,
		}))

		require.False(t, out.Complete)
		require.Equal(t, prReviewBlock, out.Verdict, "CRITICAL impact BLOCK from pkg/a.go must survive comment-only late drift in pkg/b.go")
		require.Equal(t, []string{"pkg/b.go"}, out.UnverifiedFiles)
		require.NotNil(t, out.Impact)
		require.Equal(t, string(analysis.RiskCritical), out.Impact.Risk)
		st, ok := attrGateStatus(out, "impact")
		require.True(t, ok)
		require.Equal(t, prReviewBlock, st)
	})

	t.Run("critical_impact_preserved_when_symbol_bearing_sibling_drifts_with_midwalk_budget_expiry", func(t *testing.T) {
		dir, runGit, writeFile := initDiffBudgetRepo(t)
		writeFile("pkg/a.go", "package pkg\n\nfunc CoreHub() int {\n\treturn 1\n}\n")
		writeFile("pkg/b.go", "package pkg\n\nfunc SiblingFn() int {\n\treturn 1\n}\n")
		runGit("add", ".")
		runGit("commit", "-m", "base")

		// Edit symbols in both pkg/a.go and pkg/b.go so dropping pkg/b.go late
		// leaves 0 < len(keptIDs) < len(ids) and enters the recompute branch.
		writeFile("pkg/a.go", "package pkg\n\nfunc CoreHub() int {\n\treturn 2\n}\n")
		writeFile("pkg/b.go", "package pkg\n\nfunc SiblingFn() int {\n\treturn 2\n}\n")

		srv, g, _ := indexSingleRepoServer(t, dir, config.Default().Index)
		// 5 direct callers + 25 depth-2 callers: full walk scores CRITICAL
		// (d1=5, d2=25), whereas mid-walk expiry at depth-2 returns a partial
		// HIGH result (d1=5, d2=0, truncated=true) instead of UNKNOWN.
		for i := 0; i < 5; i++ {
			d1ID := fmt.Sprintf("pkg/d1_%02d.go::CallD1_%02d", i, i)
			g.AddNode(&graph.Node{
				ID: d1ID, Name: fmt.Sprintf("CallD1_%02d", i), Kind: graph.KindFunction,
				FilePath: fmt.Sprintf("pkg/d1_%02d.go", i), Language: "go", StartLine: 1, EndLine: 3,
			})
			g.AddEdge(&graph.Edge{From: d1ID, To: "pkg/a.go::CoreHub", Kind: graph.EdgeCalls, Confidence: 1.0})
			for j := 0; j < 5; j++ {
				d2ID := fmt.Sprintf("pkg/d2_%02d_%02d.go::CallD2_%02d_%02d", i, j, i, j)
				g.AddNode(&graph.Node{
					ID: d2ID, Name: fmt.Sprintf("CallD2_%02d_%02d", i, j), Kind: graph.KindFunction,
					FilePath: fmt.Sprintf("pkg/d2_%02d_%02d.go", i, j), Language: "go", StartLine: 1, EndLine: 3,
				})
				g.AddEdge(&graph.Edge{From: d2ID, To: d1ID, Kind: graph.EdgeCalls, Confidence: 1.0})
			}
		}

		// Allow depth-1 of recompute (call 1) to succeed and stall depth-2 (call 2)
		// until impactCtx expires, proving mid-walk partial HIGH cannot downgrade
		// the surviving verified CRITICAL BLOCK to WARN.
		srv.diffImpactBudget = 120 * time.Millisecond
		driftReader := &selectiveLateDriftReader{
			Reader:               g,
			dropPath:             "pkg/b.go",
			stallOnRecomputeCall: 2,
		}
		ctx := withRequestView(t.Context(), &requestView{kind: requestViewKindBase, reader: driftReader, baseNarrowed: true})
		out := decodePRReviewFull(t, callPRReviewContext(t, srv, ctx, map[string]any{
			"scope": "unstaged", "audit_config": false,
		}))

		require.True(t, driftReader.stalled.Load(), "recompute must hit mid-walk impactCtx expiry")
		require.GreaterOrEqual(t, driftReader.recomputeImpactCalls.Load(), int64(2))
		require.False(t, out.Complete)
		require.Equal(t, prReviewBlock, out.Verdict, "verified CRITICAL BLOCK from pkg/a.go must survive partial-drift mid-walk impact expiry")
		require.Equal(t, []string{"pkg/b.go"}, out.UnverifiedFiles)
		require.NotNil(t, out.Impact)
		require.Equal(t, string(analysis.RiskCritical), out.Impact.Risk)
		st, ok := attrGateStatus(out, "impact")
		require.True(t, ok)
		require.Equal(t, prReviewBlock, st)
		require.Len(t, out.DiffContext, 1)
		require.Equal(t, "pkg/a.go", out.DiffContext[0].File)
		require.Equal(t, "CoreHub", out.DiffContext[0].Name)
		require.Equal(t, string(analysis.RiskCritical), out.DiffContext[0].Risk)
	})

	t.Run("two_consecutive_drifts_preserve_block_to_fixed_point", func(t *testing.T) {
		dir, runGit, writeFile := initDiffBudgetRepo(t)
		writeFile("internal/infra/db.go", "package infra\n\nfunc Query() int { return 1 }\n")
		writeFile("internal/domain/a.go", "package domain\n\nimport \"example.com/internal/infra\"\n\nfunc DomainFn() int {\n\treturn infra.Query()\n}\n")
		writeFile("pkg/b.go", "package pkg\n\nfunc SiblingB() int { return 1 }\n")
		writeFile("pkg/c.go", "package pkg\n\nfunc SiblingC() int { return 1 }\n")
		runGit("add", ".")
		runGit("commit", "-m", "base")

		writeFile("internal/domain/a.go", "package domain\n\nimport \"example.com/internal/infra\"\n\nfunc DomainFn() int {\n\treturn infra.Query() + 1\n}\n")
		writeFile("pkg/b.go", "package pkg\n\nfunc SiblingB() int { return 2 }\n")
		writeFile("pkg/c.go", "package pkg\n\nfunc SiblingC() int { return 2 }\n")

		srv, g, _ := indexSingleRepoServer(t, dir, config.Default().Index)
		g.AddEdge(&graph.Edge{
			From: "internal/domain/a.go::DomainFn",
			To:   "internal/infra/db.go::Query",
			Kind: graph.EdgeCalls,
		})
		srv.SetArchitecture(config.ArchitectureConfig{
			Layers: map[string]config.LayerRule{
				"domain": {Paths: []string{"internal/domain/**"}, Deny: []string{"*"}},
				"infra":  {Paths: []string{"internal/infra/**"}, Allow: []string{"domain"}},
			},
		})

		// Call 2 drops pkg/b.go (first drift), call 3 drops pkg/c.go (second drift
		// during recompute), call 4 sees fixed point on internal/domain/a.go.
		driftReader := &selectiveLateDriftReader{
			Reader: g,
			dropByCall: map[int32][]string{
				2: {"pkg/b.go"},
				3: {"pkg/c.go"},
			},
		}
		ctx := withRequestView(t.Context(), &requestView{kind: requestViewKindBase, reader: driftReader, baseNarrowed: true})
		out := decodePRReviewFull(t, callPRReviewContext(t, srv, ctx, map[string]any{
			"scope": "unstaged", "audit_config": false,
		}))

		require.False(t, out.Complete)
		require.Equal(t, prReviewBlock, out.Verdict, "verified BLOCK on internal/domain/a.go must survive two consecutive drifts")
		require.Equal(t, []string{"pkg/b.go", "pkg/c.go"}, out.UnverifiedFiles)
		st, ok := attrGateStatus(out, "guards")
		require.True(t, ok)
		require.Equal(t, prReviewBlock, st)
		require.Len(t, out.DiffContext, 1)
		require.Equal(t, "internal/domain/a.go", out.DiffContext[0].File)
	})

	t.Run("revalidation_round_cap_exhaustion_preserves_block", func(t *testing.T) {
		origRounds := maxPRReviewRecomputeRounds
		maxPRReviewRecomputeRounds = 1
		t.Cleanup(func() { maxPRReviewRecomputeRounds = origRounds })

		dir, runGit, writeFile := initDiffBudgetRepo(t)
		writeFile("internal/infra/db.go", "package infra\n\nfunc Query() int { return 1 }\n")
		writeFile("internal/domain/a.go", "package domain\n\nimport \"example.com/internal/infra\"\n\nfunc DomainFn() int {\n\treturn infra.Query()\n}\n")
		writeFile("pkg/b.go", "package pkg\n\nfunc SiblingB() int { return 1 }\n")
		writeFile("pkg/c.go", "package pkg\n\nfunc SiblingC() int { return 1 }\n")
		runGit("add", ".")
		runGit("commit", "-m", "base")

		writeFile("internal/domain/a.go", "package domain\n\nimport \"example.com/internal/infra\"\n\nfunc DomainFn() int {\n\treturn infra.Query() + 1\n}\n")
		writeFile("pkg/b.go", "package pkg\n\nfunc SiblingB() int { return 2 }\n")
		writeFile("pkg/c.go", "package pkg\n\nfunc SiblingC() int { return 2 }\n")

		srv, g, _ := indexSingleRepoServer(t, dir, config.Default().Index)
		g.AddEdge(&graph.Edge{
			From: "internal/domain/a.go::DomainFn",
			To:   "internal/infra/db.go::Query",
			Kind: graph.EdgeCalls,
		})
		srv.SetArchitecture(config.ArchitectureConfig{
			Layers: map[string]config.LayerRule{
				"domain": {Paths: []string{"internal/domain/**"}, Deny: []string{"*"}},
				"infra":  {Paths: []string{"internal/infra/**"}, Allow: []string{"domain"}},
			},
		})

		driftReader := &selectiveLateDriftReader{
			Reader: g,
			dropByCall: map[int32][]string{
				2: {"pkg/b.go"},
				3: {"pkg/c.go"},
			},
		}
		ctx := withRequestView(t.Context(), &requestView{kind: requestViewKindBase, reader: driftReader, baseNarrowed: true})
		out := decodePRReviewFull(t, callPRReviewContext(t, srv, ctx, map[string]any{
			"scope": "unstaged", "audit_config": false,
		}))

		require.False(t, out.Complete)
		require.Equal(t, prReviewBlock, out.Verdict, "BLOCK must survive even when maxPRReviewRecomputeRounds is exhausted")
		require.Equal(t, []string{"pkg/b.go", "pkg/c.go"}, out.UnverifiedFiles)
		st, ok := attrGateStatus(out, "guards")
		require.True(t, ok)
		require.Equal(t, prReviewBlock, st)
		var sawExhaustedNote bool
		for _, gate := range out.Gates {
			if strings.Contains(gate.Detail, "revalidation limit reached") {
				sawExhaustedNote = true
			}
		}
		require.True(t, sawExhaustedNote, "exhaustion fallback must disclose revalidation limit in gate detail")
	})

	t.Run("verify_change_runs_once_before_meta_mutation_and_survives_recompute", func(t *testing.T) {
		dir, runGit, writeFile := initDiffBudgetRepo(t)
		writeFile("pkg/a.go", "package pkg\n\ntype Runner interface { Run(x int) }\ntype ImplA struct{}\nfunc (ImplA) Run(x int) {}\n")
		writeFile("pkg/implb.go", "package pkg\n\ntype ImplB struct{}\nfunc (ImplB) Run(x int, y string) {}\n")
		writeFile("pkg/b.go", "package pkg\n\nfunc SiblingFn() int { return 1 }\n")
		runGit("add", ".")
		runGit("commit", "-m", "base")

		writeFile("pkg/a.go", "package pkg\n\ntype Runner interface { Run(x int) }\ntype ImplA struct{}\nfunc (ImplA) Run(x int) { _ = x }\n")
		writeFile("pkg/b.go", "package pkg\n\nfunc SiblingFn() int { return 2 }\n")

		srv, g, _ := indexSingleRepoServer(t, dir, config.Default().Index)
		// Wire interface implementor edges and signatures so VerifyChanges finds an
		// interface_violation BLOCK on ImplA.Run against ImplB.Run.
		var methodA, typeA, iface, typeB, methodB *graph.Node
		for _, n := range g.GetFileNodes("pkg/a.go") {
			switch n.Name {
			case "Run":
				methodA = n
			case "ImplA":
				typeA = n
			case "Runner":
				iface = n
			}
		}
		for _, n := range g.GetFileNodes("pkg/implb.go") {
			switch n.Name {
			case "ImplB":
				typeB = n
			case "Run":
				methodB = n
			}
		}
		require.NotNil(t, methodA)
		require.NotNil(t, typeA)
		require.NotNil(t, iface)
		require.NotNil(t, typeB)
		require.NotNil(t, methodB)
		if methodA.Meta == nil {
			methodA.Meta = map[string]any{}
		}
		methodA.Meta["signature"] = "func(x int)"
		if methodB.Meta == nil {
			methodB.Meta = map[string]any{}
		}
		methodB.Meta["signature"] = "func(x int, y string)"
		g.AddEdge(&graph.Edge{From: methodA.ID, To: typeA.ID, Kind: graph.EdgeMemberOf})
		g.AddEdge(&graph.Edge{From: typeA.ID, To: iface.ID, Kind: graph.EdgeImplements})
		g.AddEdge(&graph.Edge{From: typeB.ID, To: iface.ID, Kind: graph.EdgeImplements})
		g.AddEdge(&graph.Edge{From: methodB.ID, To: typeB.ID, Kind: graph.EdgeMemberOf})

		// Simulate Pass 1's AnalyzeImpact/brief query emptying node.Meta in place
		// before pkg/b.go drifts and triggers recomputation.
		driftReader := &selectiveLateDriftReader{
			Reader:   g,
			dropPath: "pkg/b.go",
			onFirstImpact: func() {
				delete(methodA.Meta, "signature")
				delete(methodB.Meta, "signature")
			},
		}
		ctx := withRequestView(t.Context(), &requestView{kind: requestViewKindBase, reader: driftReader, baseNarrowed: true})
		out := decodePRReviewFull(t, callPRReviewContext(t, srv, ctx, map[string]any{
			"scope": "unstaged", "audit_config": false,
		}))

		require.False(t, out.Complete)
		require.Equal(t, prReviewBlock, out.Verdict, "precomputed verify_change BLOCK must survive recompute after node.Meta mutation")
		require.Equal(t, []string{"pkg/b.go"}, out.UnverifiedFiles)
		require.NotNil(t, out.Verify)
		require.NotEmpty(t, out.Verify.Violations)
		st, ok := attrGateStatus(out, "verify_change")
		require.True(t, ok)
		require.Equal(t, prReviewBlock, st)
	})

	t.Run("critical_impact_preserved_without_diff_context_section_when_budget_expired", func(t *testing.T) {
		dir, runGit, writeFile := initDiffBudgetRepo(t)
		writeFile("pkg/a.go", "package pkg\n\nfunc CoreHub() int {\n\treturn 1\n}\n")
		writeFile("pkg/b.go", "package pkg\n\nfunc SiblingFn() int {\n\treturn 1\n}\n")
		runGit("add", ".")
		runGit("commit", "-m", "base")

		writeFile("pkg/a.go", "package pkg\n\nfunc CoreHub() int {\n\treturn 2\n}\n")
		writeFile("pkg/b.go", "package pkg\n\nfunc SiblingFn() int {\n\treturn 2\n}\n")

		srv, g, _ := indexSingleRepoServer(t, dir, config.Default().Index)
		for i := 0; i < 25; i++ {
			cid := fmt.Sprintf("pkg/caller_%02d.go::Call%02d", i, i)
			g.AddNode(&graph.Node{
				ID: cid, Name: fmt.Sprintf("Call%02d", i), Kind: graph.KindFunction,
				FilePath: fmt.Sprintf("pkg/caller_%02d.go", i), Language: "go", StartLine: 1, EndLine: 3,
			})
			g.AddEdge(&graph.Edge{From: cid, To: "pkg/a.go::CoreHub", Kind: graph.EdgeCalls})
		}

		// Allow Pass 1 composite impact walk (call 1) to score CRITICAL, then
		// stall subsequent impact walks (call 2+) until impactCtx expires while
		// sections="verify" omits diff_context completely.
		srv.diffImpactBudget = 120 * time.Millisecond
		driftReader := &selectiveLateDriftReader{
			Reader:   g,
			dropPath: "pkg/b.go",
			stallAt:  2,
		}
		ctx := withRequestView(t.Context(), &requestView{kind: requestViewKindBase, reader: driftReader, baseNarrowed: true})
		out := decodePRReviewFull(t, callPRReviewContext(t, srv, ctx, map[string]any{
			"scope": "unstaged", "sections": "verify", "audit_config": false,
		}))

		require.True(t, driftReader.stalled.Load())
		require.Nil(t, out.DiffContext)
		require.False(t, out.Complete)
		require.Equal(t, prReviewBlock, out.Verdict, "CRITICAL impact BLOCK must be preserved even when sections omits diff_context and budget expires")
		require.Equal(t, []string{"pkg/b.go"}, out.UnverifiedFiles)
		require.NotNil(t, out.Impact)
		require.Equal(t, string(analysis.RiskCritical), out.Impact.Risk)
		st, ok := attrGateStatus(out, "impact")
		require.True(t, ok)
		require.Equal(t, prReviewBlock, st)
	})
}

func TestLargeFilesBudgetAndWorktreeSecretCacheMiss(t *testing.T) {
	t.Run("oversized_go_file_over_4MiB_attributed_in_search_and_diff", func(t *testing.T) {
		dir, runGit, writeFile := initDiffBudgetRepo(t)
		var baseBuf strings.Builder
		baseBuf.WriteString("package pkg\n\n")
		padding := "// " + strings.Repeat("a", 120) + "\n"
		for baseBuf.Len() < (4<<20)+128<<10 {
			baseBuf.WriteString(padding)
		}
		baseSrc := baseBuf.String() + "func BigGenerated() string {\n\treturn \"BIG_GEN_V1\"\n}\n"
		writeFile("pkg/biggen.go", baseSrc)
		runGit("add", ".")
		runGit("commit", "-m", "base-big")

		editedSrc := baseBuf.String() + "func BigGenerated() string {\n\treturn \"BIG_GEN_VERIFIED_TOKEN\"\n}\n"
		require.Greater(t, len(editedSrc), astquery.DefaultMaxFileSize)
		writeFile("pkg/biggen.go", editedSrc)

		cfg := config.Default().Index
		cfg.MaxFileSize = 0
		srv, _, _ := indexSingleRepoServer(t, dir, cfg)

		st := runSearchTextCtx(t, srv, t.Context(), "BIG_GEN_VERIFIED_TOKEN")
		require.Len(t, st.Matches, 1)
		require.Equal(t, "BigGenerated", st.Matches[0].SymbolName, ">4 MiB file must be attributed in search_text without errOversized")

		dc := runDiffContextCtx(t, srv, t.Context(), map[string]any{"scope": "unstaged", "format": "json"})
		require.NotNil(t, dc.Complete)
		require.True(t, *dc.Complete, ">4 MiB file must be verified in diff_context without errOversized")
		require.Empty(t, dc.UnverifiedFiles)
		require.Len(t, dc.Files, 1)
		require.Equal(t, "BigGenerated", dc.Files[0].Symbols[0].Name)
		require.Contains(t, dc.Files[0].Symbols[0].Source, "BIG_GEN_VERIFIED_TOKEN")
	})

	t.Run("saturated_paths_beyond_localization_budget_not_opened_on_fallback", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "pkg"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "pkg/f1.go"), []byte("package pkg\n\nfunc F1() {}\nfunc F2() {}\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "pkg/f2.go"), []byte("package pkg\n\nfunc G1() {}\nfunc G2() {}\n"), 0o644))

		srv, g, _ := indexSingleRepoServer(t, dir, config.Default().Index)

		// Install a tight request budget with only 3 nodes remaining so pkg/f1.go
		// consumes it and pkg/f2.go is marked saturated before disk checks run.
		ctx := context.WithValue(t.Context(), localizationFileRequestBudgetContextKey{}, &localizationFileRequestBudget{remaining: 3})
		var checked []string
		idxs := srv.verifyFileIndexesWithCheck(ctx, g, []string{"pkg/f1.go", "pkg/f2.go"}, query.QueryOptions{}, func(path string, _ []byte) bool {
			checked = append(checked, path)
			return true
		})
		require.NotNil(t, idxs["pkg/f1.go"])
		require.False(t, idxs["pkg/f1.go"].saturated)
		require.NotNil(t, idxs["pkg/f2.go"])
		require.True(t, idxs["pkg/f2.go"].saturated)
		require.Equal(t, []string{"pkg/f1.go"}, checked, "saturated path beyond localization budget must not be opened on disk")
	})

	t.Run("worktree_secret_whole_file_redaction_holds_on_cache_miss", func(t *testing.T) {
		origCap := diffCacheMaxBytes
		diffCacheMaxBytes = 1 // Force cache-miss hydration path deterministically.
		t.Cleanup(func() { diffCacheMaxBytes = origCap })

		cfgDir, runCfgGit, writeCfg := initDiffBudgetRepo(t)
		writeCfg("config.yaml", "service:\n  api_key:\n    canonical-secret-aaa\n")
		runCfgGit("add", ".")
		runCfgGit("commit", "-m", "base-cfg")

		wt := filepath.Join(t.TempDir(), "wt-cfg-miss")
		runGitT(t, cfgDir, "worktree", "add", "--detach", wt, "HEAD")
		wtYAML := "service:\n  api_key:\n    worktree-cache-miss-secret-777\n"
		require.NoError(t, os.WriteFile(filepath.Join(wt, "config.yaml"), []byte(wtYAML), 0o644))

		canonSrv, _, _ := indexSingleRepoServer(t, cfgDir, config.Default().Index)
		wtGraph := graph.New()
		wtIdx := indexer.New(wtGraph, testRegistry(), config.Default().Index, zap.NewNop())
		t.Cleanup(wtIdx.Close)
		_, err := wtIdx.Index(wt)
		require.NoError(t, err)

		wtCtx := withRequestView(t.Context(), &requestView{
			kind:         requestViewKindWorktree,
			viewRoot:     wt,
			reader:       wtGraph,
			materialized: &graphview.RepoView{},
		})
		wtRes := runDiffContextCtx(t, canonSrv, wtCtx, map[string]any{"scope": "unstaged", "format": "json"})
		require.NotNil(t, wtRes.Complete)
		require.True(t, *wtRes.Complete)
		wtJSON, _ := json.Marshal(wtRes)
		require.NotContains(t, string(wtJSON), "worktree-cache-miss-secret-777",
			"whole-file secret redaction must still hold on cache-miss hydration")
		require.NotContains(t, string(wtJSON), "canonical-secret-aaa")
	})

	t.Run("oversized_json_config_over_4MiB_searchable_and_redacted_in_search_text", func(t *testing.T) {
		dir := t.TempDir()
		var buf strings.Builder
		buf.WriteString("{\n  \"name\": \"big-lock\",\n  \"packages\": {\n")
		entry := "    \"pkg\": \"" + strings.Repeat("a", 1000) + "\",\n"
		for buf.Len() < (4<<20)+128<<10 {
			buf.WriteString(entry)
		}
		buf.WriteString("    \"target\": \"BENIGN_LOCKFILE_MARKER_999\"\n  },\n")
		buf.WriteString("  \"client_secret\": [\n    \"super-secret-lock-token-xyz\"\n  ]\n}\n")
		require.Greater(t, buf.Len(), astquery.DefaultMaxFileSize)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte(buf.String()), 0o644))

		cfg := config.Default().Index
		cfg.MaxFileSize = 0
		srv, _, _ := indexSingleRepoServer(t, dir, cfg)

		// Benign hits in >4 MiB package-lock.json must be returned (not dropped).
		benign := runSearchTextCtx(t, srv, t.Context(), "BENIGN_LOCKFILE_MARKER_999")
		require.Len(t, benign.Matches, 1)
		require.Equal(t, "package-lock.json", benign.Matches[0].Path)
		require.Contains(t, benign.Matches[0].Text, "BENIGN_LOCKFILE_MARKER_999")

		// Multi-line secret in >4 MiB package-lock.json must still be withheld.
		secret := runSearchTextCtx(t, srv, t.Context(), "super-secret-lock-token-xyz")
		require.Empty(t, secret.Matches, "multi-line secret in >4 MiB JSON must remain redacted")

		// Files exceeding maxConfigRedactionFileSize still fail closed safely.
		origCap := maxConfigRedactionFileSize
		maxConfigRedactionFileSize = 1 << 20
		t.Cleanup(func() { maxConfigRedactionFileSize = origCap })
		capped := runSearchTextCtx(t, srv, t.Context(), "BENIGN_LOCKFILE_MARKER_999")
		require.Empty(t, capped.Matches, "config file above maxConfigRedactionFileSize must fail closed")
	})

	t.Run("pem_block_redacted_on_oversized_streaming_diff_hydration", func(t *testing.T) {
		dir, runGit, writeFile := initDiffBudgetRepo(t)
		var pad strings.Builder
		pad.WriteString("package pkg\n\n")
		line := "// " + strings.Repeat("p", 120) + "\n"
		for pad.Len() < (4<<20)+128<<10 {
			pad.WriteString(line)
		}
		baseSrc := pad.String() + "func BigWithPEM() string {\n\treturn \"v1\"\n}\n"
		writeFile("pkg/bigpem.go", baseSrc)
		runGit("add", ".")
		runGit("commit", "-m", "base-pem")

		const pemSecretLine = "MIIEvAIBADANBgkqhkiG9w0BAQEFAASCBK999SECRET"
		editedSrc := pad.String() + strings.Join([]string{
			"func BigWithPEM() string {",
			"\treturn `",
			"-----BEGIN PRIVATE KEY-----",
			pemSecretLine,
			"-----END PRIVATE KEY-----",
			"`",
			"}",
			"",
		}, "\n")
		require.Greater(t, len(editedSrc), astquery.DefaultMaxFileSize)
		writeFile("pkg/bigpem.go", editedSrc)

		cfg := config.Default().Index
		cfg.MaxFileSize = 0
		srv, _, _ := indexSingleRepoServer(t, dir, cfg)

		dc := runDiffContextCtx(t, srv, t.Context(), map[string]any{"scope": "unstaged", "format": "json"})
		require.NotNil(t, dc.Complete)
		require.True(t, *dc.Complete)
		require.Empty(t, dc.UnverifiedFiles)
		require.Len(t, dc.Files, 1)
		require.Len(t, dc.Files[0].Symbols, 1)
		require.Equal(t, "BigWithPEM", dc.Files[0].Symbols[0].Name)
		require.Contains(t, dc.Files[0].Symbols[0].Source, secretredact.Placeholder)
		require.NotContains(t, dc.Files[0].Symbols[0].Source, pemSecretLine,
			"PEM body in >4 MiB streaming diff hydration must be redacted")
	})
}

func TestDiffContextSubmodulePathlessMalformedAndAbsentDelete(t *testing.T) {
	t.Run("submodule_160000_pointer_bump_exempt", func(t *testing.T) {
		subDir, runSubGit, writeSub := initDiffBudgetRepo(t)
		writeSub("sub.txt", "v1\n")
		runSubGit("add", ".")
		runSubGit("commit", "-m", "sub-v1")

		mainDir, runMainGit, writeMain := initDiffBudgetRepo(t)
		writeMain("pkg/app.go", "package pkg\n\nfunc App() int {\n\treturn 1\n}\n")
		runMainGit("add", ".")
		runMainGit("commit", "-m", "init")
		runMainGit("-c", "protocol.file.allow=always", "submodule", "add", subDir, "deps/sub")
		runMainGit("commit", "-m", "add-submodule")

		// Advance submodule commit and bump pointer in main repo.
		writeSub("sub.txt", "v2\n")
		runSubGit("add", ".")
		runSubGit("commit", "-m", "sub-v2")
		runGitT(t, filepath.Join(mainDir, "deps", "sub"), "pull", "origin", "main")
		writeMain("pkg/app.go", "package pkg\n\nfunc App() int {\n\treturn 2\n}\n")

		srv, _, _ := indexSingleRepoServer(t, mainDir, config.Default().Index)
		dc := runDiffContextCtx(t, srv, t.Context(), map[string]any{"scope": "unstaged", "format": "json"})
		require.NotNil(t, dc.Complete)
		require.True(t, *dc.Complete, "submodule 160000 pointer bump must remain exempt")
		require.Empty(t, dc.UnverifiedFiles)
		require.Len(t, dc.Files, 1)
		require.Equal(t, "App", dc.Files[0].Symbols[0].Name)
	})

	t.Run("pathless_malformed_diff_skips_and_reports_incomplete", func(t *testing.T) {
		dir, runGit, writeFile := initDiffBudgetRepo(t)
		writeFile("pkg/a.go", "package pkg\n\nfunc A() {}\n")
		runGit("add", ".")
		runGit("commit", "-m", "init")
		srv, _, _ := indexSingleRepoServer(t, dir, config.Default().Index)

		rawPathless := "diff --git \n--- \"\"\n+++ \"\"\n@@ -1 +1 @@\n-old\n+new\n"
		parsedCheck := analysis.ParseUnifiedDiff(rawPathless)
		require.Len(t, parsedCheck, 1)
		require.True(t, parsedCheck[0].Malformed)
		require.Empty(t, parsedCheck[0].Path())

		origRun := runVerifiedGitDiff
		runVerifiedGitDiff = func(context.Context, string, ...string) ([]byte, error) {
			return []byte(rawPathless), nil
		}
		t.Cleanup(func() { runVerifiedGitDiff = origRun })

		dc := runDiffContextCtx(t, srv, t.Context(), map[string]any{"scope": "unstaged", "format": "json"})
		requireCompleteFalse(t, dc.Complete)
		require.True(t, dc.MalformedDiffEntries)
		require.NotEqual(t, "no changes detected", dc.Message, "pathless malformed diff must bypass no-changes early return")

		compactReq := mcplib.CallToolRequest{}
		compactReq.Params.Name = "diff_context"
		compactReq.Params.Arguments = map[string]any{"scope": "unstaged", "compact": true}
		compactRes, err := srv.handleDiffContext(t.Context(), compactReq)
		require.NoError(t, err)
		require.False(t, compactRes.IsError)
		require.Contains(t, toolText(compactRes), "malformed diff entries skipped")

		prOut := decodePRReviewFull(t, callPRReviewContext(t, srv, t.Context(), map[string]any{
			"scope": "unstaged", "audit_config": false,
		}))
		require.False(t, prOut.Complete)
		require.True(t, prOut.MalformedDiffEntries)
		require.Equal(t, prReviewWarn, prOut.Verdict)
	})

	t.Run("absent_deleted_file_exempt_without_tombstone_pollution", func(t *testing.T) {
		selectedProjectionRegistry(t)
		dir, runGit, writeFile := initDiffBudgetRepo(t)
		writeFile("pkg/keep.go", "package pkg\n\nfunc Keep() int { return 1 }\n")
		writeFile("pkg/gone.go", "package pkg\n\nfunc Gone() int { return 2 }\n")
		runGit("add", ".")
		runGit("commit", "-m", "init")

		srv, _, _ := indexSingleRepoServer(t, dir, config.Default().Index)

		// Delete pkg/gone.go on disk WITHOUT reindexing (old FileMetaRow and
		// graph nodes remain in the store).
		require.NoError(t, os.Remove(filepath.Join(dir, "pkg", "gone.go")))
		require.Empty(t, pendingFileProjections.snap.Load().entries)

		dc := runDiffContextCtx(t, srv, t.Context(), map[string]any{"scope": "unstaged", "format": "json"})
		require.Empty(t, dc.UnverifiedFiles, "deleted file confirmed absent on disk must stay exempt")
		require.Empty(t, dc.Files, "SkipGraphJoin must prevent joining deleted symbols")
		require.Equal(t, "no changes detected", dc.Message)
		require.Empty(t, pendingFileProjections.snap.Load().entries, "diff_context must never create read-built tombstones in pendingFileProjections")
	})

	t.Run("diff_attempt_cap_overflow_prioritizes_pending_and_reports_unverified", func(t *testing.T) {
		origMax := maxVerifiedDiffFiles
		maxVerifiedDiffFiles = 2
		t.Cleanup(func() { maxVerifiedDiffFiles = origMax })

		s, _, ctx, root, runGit := gitMutationSearchFixture(t)
		for _, name := range []string{"a.go", "b.go", "c.go", "z_pending.go"} {
			p := filepath.Join(root, name)
			require.NoError(t, os.WriteFile(p, fmt.Appendf(nil, "package sample\n\nfunc Fn_%s() int { return 1 }\n", strings.TrimSuffix(name, ".go")), 0o644))
		}
		runGit("add", ".")
		runGit("commit", "-m", "four-files")

		// Edit a.go, b.go, c.go on disk and index them into the base store.
		for _, name := range []string{"a.go", "b.go", "c.go"} {
			p := filepath.Join(root, name)
			require.NoError(t, os.WriteFile(p, fmt.Appendf(nil, "package sample\n\nfunc Fn_%s() int { return 2 }\n", strings.TrimSuffix(name, ".go")), 0o644))
			require.NoError(t, s.indexer.IndexFile(p))
		}
		// Edit z_pending.go (lexicographically last) via local-ack edit_file while
		// publication is blocked so it has a live pending entry.
		zPath := filepath.Join(root, "z_pending.go")
		editRes := snapshotRegisteredCall(t, s, ctx, 30, "edit_file", map[string]any{
			"path":       zPath,
			"old_string": "func Fn_z_pending() int { return 1 }\n",
			"new_string": "func Fn_z_pending() int { return 2 }\n",
			"format":     "json",
		})
		require.False(t, editRes.IsError, resultText(editRes))

		dcRes := snapshotRegisteredCall(t, s, ctx, 31, "diff_context", map[string]any{
			"scope": "unstaged", "format": "json",
		})
		require.False(t, dcRes.IsError, resultText(dcRes))
		var dc diffContextResponse
		require.NoError(t, json.Unmarshal([]byte(resultText(dcRes)), &dc))
		requireCompleteFalse(t, dc.Complete)
		require.Len(t, dc.UnverifiedFiles, 2, "4 modified files with cap=2 must place 2 overflow files in unverified_files")
		require.Len(t, dc.Files, 2)
		var sawPending bool
		for _, grp := range dc.Files {
			if grp.FilePath == "z_pending.go" {
				sawPending = true
			}
		}
		require.True(t, sawPending, "live pending file must be prioritized ahead of the diff attempt cap")
		require.NotContains(t, dc.UnverifiedFiles, "z_pending.go")
	})
}

func TestSearchASTMinFanInAndReviewGroundingWithheld(t *testing.T) {
	t.Run("search_ast_min_fan_in_drops_withheld_and_keeps_top_level", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "pkg"), 0o755))
		stalePath := filepath.Join(dir, "pkg/stale.go")
		topPath := filepath.Join(dir, "pkg/top.go")

		require.NoError(t, os.WriteFile(stalePath, []byte("package pkg\n\nfunc LowFanIn() {\n\tpanic(\"stale\")\n}\n"), 0o644))
		require.NoError(t, os.WriteFile(topPath, []byte("package pkg\n\nvar topVal = initCall()\n\nfunc initCall() int { return 1 }\n"), 0o644))

		srv, _, _ := indexSingleRepoServer(t, dir, config.Default().Index)

		// Drift pkg/stale.go on disk without reindexing -> AttributionWithheld=true.
		require.NoError(t, os.WriteFile(stalePath, []byte("package pkg\n\n// drifted\nfunc LowFanIn() {\n\tpanic(\"stale\")\n}\n"), 0o644))

		staleOut := callSearchAST(t, srv, map[string]any{
			"pattern":                      `((call_expression function: (identifier) @fn) @match (#eq? @fn "panic"))`,
			"language":                     "go",
			"min_fan_in_of_enclosing_func": float64(1),
		})
		require.Equal(t, float64(0), staleOut["total"], "withheld match must be dropped by min_fan_in instead of bypassing filter")
		require.Equal(t, float64(1), staleOut["attribution_withheld"])
		require.Equal(t, false, staleOut["complete"])

		// Genuine top-level match (verified file, no enclosing symbol) is preserved.
		topOut := callSearchAST(t, srv, map[string]any{
			"pattern":                      `((call_expression function: (identifier) @fn) @match (#eq? @fn "initCall"))`,
			"language":                     "go",
			"min_fan_in_of_enclosing_func": float64(5),
		})
		require.Equal(t, float64(1), topOut["total"], "verified top-level match must be preserved by min_fan_in")
		require.Nil(t, topOut["attribution_withheld"])
		require.Nil(t, topOut["complete"])
	})

	t.Run("analyze_review_and_review_diff_report_incomplete_grounding", func(t *testing.T) {
		dir, runGit, writeFile := initDiffBudgetRepo(t)
		// Function with NO loop calling db.Query inside a range-less body would
		// normally be refuted by graph grounding; when file bytes drift on disk
		// (AttributionWithheld=true), grounding is withheld and reported incomplete.
		loopQuerySrc := strings.Join([]string{
			"package pkg",
			"",
			"type DB struct{}",
			"func (DB) Query(string) {}",
			"",
			"func Fetch(db DB, ids []string) {",
			"	for _, id := range ids {",
			"		db.Query(id)",
			"	}",
			"}",
			"",
		}, "\n")
		writeFile("pkg/q.go", "package pkg\n\nfunc Base() {}\n")
		runGit("add", ".")
		runGit("commit", "-m", "base")

		writeFile("pkg/q.go", loopQuerySrc)
		srv, _, _ := indexSingleRepoServer(t, dir, config.Default().Index)

		// Drift pkg/q.go on disk without reindexing -> attribution withheld.
		driftedSrc := "// drifted\n" + loopQuerySrc
		writeFile("pkg/q.go", driftedSrc)

		// 1. analyze kind=review reports grounding_withheld and complete=false.
		analyzeOut := callAnalyzeReview(t, srv, map[string]any{"detector": "go-loop-query-call"})
		require.GreaterOrEqual(t, analyzeOut["grounding_withheld"], float64(1))
		require.Equal(t, false, analyzeOut["complete"])

		// 2. prepareReviewChangeset downgrades rulepack check status to CheckPartial.
		req := mcplib.CallToolRequest{}
		req.Params.Name = "review"
		req.Params.Arguments = map[string]any{"scope": "unstaged"}
		prep, err := srv.prepareReviewChangeset(t.Context(), req, reviewChangesetOpts{
			repoRoot:   dir,
			scope:      "unstaged",
			needImpact: false,
		})
		require.NoError(t, err)
		require.NotNil(t, prep.checks)
		require.Equal(t, review.CheckPartial, prep.checks.Rulepack.Status)
		require.Contains(t, prep.checks.Rulepack.Reason, "graph grounding incomplete: attribution withheld")
	})
}
