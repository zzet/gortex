package mcp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/search/trigram"
)

type attrSearchTextResponse struct {
	Matches []enrichedTextMatch `json:"matches"`
	Count   int                 `json:"count"`
}

type diffContextResponse struct {
	Files           []diffFileGroup `json:"files"`
	ChangedFiles    []string        `json:"changed_files"`
	UnverifiedFiles []string        `json:"unverified_files"`
	TotalSymbols    int             `json:"total_symbols"`
	TotalFiles      int             `json:"total_files"`
	Truncated       bool            `json:"truncated"`
	Complete        *bool           `json:"complete"`
	Message         string          `json:"message"`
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

	// 4. An in-progress AcquireBaseCorpusMutation lease withholds enrichment even
	// while disk bytes and FileMetaRow match (proving ValidateAcceptedCurrent),
	// and resumes once the mutation completes.
	write, err := leases.AcquireBaseCorpusMutation(t.Context(), "repo", dir)
	require.NoError(t, err)
	duringMut := runSearchTextCtx(t, srv, baseCtx, "BASE_NARROW_TOKEN")
	require.Len(t, duringMut.Matches, 1)
	require.Empty(t, duringMut.Matches[0].SymbolID, "in-progress base mutation must withhold attribution")
	require.Empty(t, duringMut.Matches[0].SymbolName)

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

func (r *lateDriftReader) SearchMutationRevision() (uint64, bool) {
	return readerSearchMutationRevision(r.Reader)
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
	owner := strictIdx.smallestEnclosingRange(32, 34)
	require.NotNil(t, owner)
	require.Equal(t, "f::outer", owner.ID)
	// Single-line match on line 32 containing inline closure -> nil.
	require.Nil(t, strictIdx.smallestEnclosing(32))
	require.Nil(t, strictIdx.smallestEnclosingRange(32, 32))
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
