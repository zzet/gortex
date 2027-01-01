//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func TestRefLiteralSearch(t *testing.T) {
	stack := newRefStack(t)
	const ref = "refs/remotes/origin/feature"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	stack.dirty(t, "added.go", "package repo\nfunc LocalOnly() {}\n")

	for _, tc := range []struct {
		query, filter string
		paths         []string
	}{
		{"func Fresh", "", []string{"repo/added.go"}},
		{"func Old", "", nil},
		{"LocalOnly", "", nil},
		{"func ", "edit.go", []string{"repo/edit.go"}},
		{"func ", "repo/keep.go", []string{"repo/keep.go"}},
		{"func ", "edit", nil},
	} {
		t.Run(tc.query+tc.filter, func(t *testing.T) {
			res, err := stack.call(t, "search_text", refSelector("git_ref", ref),
				map[string]any{"query": tc.query, "path": tc.filter, "limit": 1}, stack.srv.handleSearchText)
			require.NoError(t, err)
			require.False(t, res.IsError, viewResultText(t, res))
			require.ElementsMatch(t, tc.paths, searchTextMatchPaths(t, res))
			answer := refResultObject(t, res)
			rider := resultFreshness(t, res)
			require.Equal(t, true, rider["exact"])
			require.Equal(t, stack.featureCommit, rider["resolved_commit"])
			require.Equal(t, false, answer["symbols_enriched"])
			require.Equal(t, len(tc.paths) == 1, answer["incomplete"])
			if len(tc.paths) == 1 {
				require.Equal(t, false, answer["count_is_exact"])
			}
		})
	}
}

func TestRefLiteralSearchBoundedAnswerRepeats(t *testing.T) {
	stack := newRefStack(t)
	const ref = "refs/remotes/origin/feature"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	var first []string
	for range 20 {
		res, err := stack.call(t, "search_text", refSelector("git_ref", ref),
			map[string]any{"query": "func ", "limit": 1}, stack.srv.handleSearchText)
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		paths := searchTextMatchPaths(t, res)
		require.Len(t, paths, 1)
		if first == nil {
			first = paths
		}
		require.Equal(t, first, paths)
	}
}

func TestRefLiteralSearchHonorsTextFormat(t *testing.T) {
	stack := newRefStack(t)
	const ref = "refs/remotes/origin/feature"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	res, err := stack.call(t, "search_text", refSelector("git_ref", ref),
		map[string]any{"query": "func Fresh", "format": "text"}, stack.srv.handleSearchText)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	text := viewResultText(t, res)
	require.False(t, json.Valid([]byte(text)), text)
	require.Contains(t, text, "func Fresh")
	require.Contains(t, text, "coverage=complete")
	require.NotContains(t, text, "partial_reason=")
	require.NotContains(t, text, "%!")

	res, err = stack.call(t, "search_text", refSelector("git_ref", ref),
		map[string]any{"query": "func ", "format": "text", "limit": 1}, stack.srv.handleSearchText)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Contains(t, viewResultText(t, res), "coverage=limit_reached")
}

func TestRefLiteralSearchPartialTextExplainsZeroMatches(t *testing.T) {
	stack := newRefStack(t)
	const ref = "refs/heads/main"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	res, err := stack.call(t, "search_text", refSelector("git_ref", ref),
		map[string]any{"query": "func Old", "format": "text"},
		func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			usage := sourceTextUsage{bytes: sourceSearchMaxBytes - 1}
			return stack.srv.searchRefLiteral(ctx, req, requestViewFromContext(ctx), "func Old", 10, 10, ResolvedScope{}, []string{"edit.go"}, usage)
		})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	text := viewResultText(t, res)
	require.Contains(t, text, "coverage=partial partial_reason=oversized_file")
	require.Contains(t, text, "partial coverage: oversized_file; count_is_exact=false; zero matches does not establish absence")
	require.NotContains(t, text, "%!")
}

func TestRefLiteralSearchPreservesScopeAndRedaction(t *testing.T) {
	stack := newRefStack(t)
	refWriteFiles(t, stack.repo, map[string]string{
		"note.yaml": "title: publicmarker\npassword: |\n  SyntheticFixture1\n",
		"data.go":   "package repo\n// binarymarker\x00\n",
	})
	refGit(t, stack.repo, "add", "-A")
	refGit(t, stack.repo, "commit", "-m", "committed config")
	const ref = "refs/heads/main"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	stack.dirty(t, "note.yaml", "title: working-copy\n")
	for _, tc := range []struct {
		query string
		count int
	}{
		{"publicmarker", 1},
		{"SyntheticFixture1", 0},
		{"redacted", 0},
		{"binarymarker", 0},
		{"working-copy", 0},
	} {
		res, err := stack.call(t, "search_text", refSelector("git_ref", ref),
			map[string]any{"query": tc.query}, stack.srv.handleSearchText)
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		require.Len(t, searchTextMatchPaths(t, res), tc.count, tc.query)
	}
}

func TestRefLiteralSearchSkipsLinksAndExcludedFiles(t *testing.T) {
	stack := newRefStack(t)
	refWriteFiles(t, stack.repo, map[string]string{
		".gortex.yaml": "workspace: main-ws\nindex:\n  max_file_size: 128\n  content:\n    max_document_bytes: 4\n  exclude:\n    - excluded.go\n",
		"excluded.go":  "package repo\n// guide.md",
		"guide.md":     "guide.md",
		"large.go":     "package repo\n// guide.md" + strings.Repeat("x", 128),
		"note.txt":     "guide.md",
	})
	stack.srv.configManager.LoadWorkspaceConfig(refTestPrefix, stack.repo)
	refGit(t, stack.repo, "add", "-A")
	// Stage a link to guide.md without requiring filesystem symlink privileges.
	blob := refGit(t, stack.repo, "rev-parse", ":guide.md")
	refGit(t, stack.repo, "update-index", "--add", "--cacheinfo", "120000,"+blob+",alias.md")
	refGit(t, stack.repo, "commit", "-m", "add link and files over the configured limits")
	const ref = "refs/heads/main"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	for _, tc := range []struct {
		filter string
		paths  []string
	}{
		{"alias.md,excluded.go,guide.md,large.go,note.txt", []string{"repo/guide.md"}},
		{"excluded.go", nil},
		{"alias.md", nil},
		{"large.go,note.txt", nil},
	} {
		res, err := stack.call(t, "search_text", refSelector("git_ref", ref),
			map[string]any{"query": "guide.md", "path": tc.filter}, stack.srv.handleSearchText)
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		require.ElementsMatch(t, tc.paths, searchTextMatchPaths(t, res), tc.filter)
		answer := refResultObject(t, res)
		require.Equal(t, false, answer["incomplete"])
		require.Equal(t, float64(len(tc.paths)), answer["source_evidence"].(map[string]any)["files_scanned"], tc.filter)
	}
}

func TestRefLiteralSearchDoesNotCountBinaryAsScanned(t *testing.T) {
	stack := newRefStack(t)
	refWriteFiles(t, stack.repo, map[string]string{"binary.go": "marker\x00"})
	refGit(t, stack.repo, "add", "binary.go")
	refGit(t, stack.repo, "commit", "-m", "add binary with a known extension")
	const ref = "refs/heads/main"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	res, err := stack.call(t, "search_text", refSelector("git_ref", ref),
		map[string]any{"query": "marker", "path": "binary.go"}, stack.srv.handleSearchText)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Empty(t, searchTextMatchPaths(t, res))
	require.Equal(t, float64(0), refResultObject(t, res)["source_evidence"].(map[string]any)["files_scanned"])
}

func TestRefLiteralSearchQualifiedPathSelectsOnlyOneFile(t *testing.T) {
	stack := newRefStack(t)
	require.NoError(t, os.Mkdir(filepath.Join(stack.repo, "repo"), 0755))
	refWriteFiles(t, stack.repo, map[string]string{"repo/keep.go": "package nested\nfunc NestedMarker() {}\n"})
	refGit(t, stack.repo, "add", "repo/keep.go")
	refGit(t, stack.repo, "commit", "-m", "add a path starting with the repository prefix")
	const ref = "refs/heads/main"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	for _, tc := range []struct {
		filter string
		paths  []string
	}{
		{"repo/keep.go", nil},
		{"repo/*.go", []string{"repo/repo/keep.go"}},
		{"repo/**/*.go", []string{"repo/repo/keep.go"}},
		{"repo/repo/keep.go", []string{"repo/repo/keep.go"}},
		{"repo", []string{"repo/repo/keep.go"}},
	} {
		res, err := stack.call(t, "search_text", refSelector("git_ref", ref),
			map[string]any{"query": "NestedMarker", "path": tc.filter, "limit": 1}, stack.srv.handleSearchText)
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		require.ElementsMatch(t, tc.paths, searchTextMatchPaths(t, res), tc.filter)
	}
}

func TestRefLiteralSearchThroughFacade(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	stack := newRefStack(t)
	const ref = "refs/remotes/origin/feature"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)

	view := refSelector("git_ref", ref)
	view["graph_id"] = stack.graphID
	res, err := stack.call(t, "search", view, map[string]any{
		"operation": "text", "query": "func New",
	}, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		return stack.srv.handleFacade(ctx, "search", req)
	})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{"repo/edit.go"}, searchTextMatchPaths(t, res))
}

func TestRefLiteralSearchPrunedBlobWithdrawsSource(t *testing.T) {
	stack := newRefStack(t)
	const ref = "refs/heads/feature"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	id := stack.refViewGeneration(t)
	before := refProducerStates(t, stack, id)
	blob := refGit(t, stack.repo, "rev-parse", ref+":edit.go")
	if err := os.Remove(filepath.Join(stack.repo, ".git", "objects", blob[:2], blob[2:])); err != nil {
		t.Skipf("fixture requires a loose blob: %v", err)
	}
	res, err := stack.call(t, "search_text", refSelector("git_ref", ref),
		map[string]any{"query": "func New", "path": "edit.go"}, stack.srv.handleSearchText)
	require.NoError(t, err)
	assertToolError(t, res, graphview.CodeSourceObjectMissing)
	before[string(graphview.CapSourceSnapshot)] = store_sqlite.ProducerStateUnavailable
	require.Equal(t, before, refProducerStates(t, stack, id))
}

func TestRefLiteralSearchPreservesBackslashOnPOSIX(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("backslash is a path separator")
	}
	stack := newRefStack(t)
	require.NoError(t, os.Mkdir(filepath.Join(stack.repo, "a"), 0755))
	refWriteFiles(t, stack.repo, map[string]string{
		"a\\b.go": "package repo\nfunc BackslashMarker() {}\n",
		"a/b.go":  "package nested\nfunc SlashMarker() {}\n",
	})
	refGit(t, stack.repo, "add", "-A")
	refGit(t, stack.repo, "commit", "-m", "add distinct paths")
	const ref = "refs/heads/main"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	for _, tc := range []struct{ query, file string }{
		{"BackslashMarker", "a\\b.go"}, {"SlashMarker", "a/b.go"},
	} {
		for _, filter := range []string{"", "repo/" + tc.file} {
			res, err := stack.call(t, "search_text", refSelector("git_ref", ref),
				map[string]any{"query": tc.query, "path": filter}, stack.srv.handleSearchText)
			require.NoError(t, err)
			require.False(t, res.IsError, viewResultText(t, res))
			require.Equal(t, []string{"repo/" + tc.file}, searchTextMatchPaths(t, res))
		}
	}
}

func TestRefLiteralSearchReportsDecodedByteBound(t *testing.T) {
	stack := newRefStack(t)
	const ref = "refs/heads/main"
	body := "package repo\n// " + strings.Repeat("中", 32) + "\n"
	raw := string(utf16LEWithBOM(t, body))
	require.Greater(t, len(body), len(raw))
	refWriteFiles(t, stack.repo, map[string]string{"wide.go": raw})
	refGit(t, stack.repo, "add", "wide.go")
	refGit(t, stack.repo, "commit", "-m", "add UTF-16 source")
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	for _, tc := range []struct {
		remaining  int64
		incomplete bool
		count      float64
	}{
		{int64(len(raw)), true, 0},
		{int64(len(body)), false, 1},
	} {
		res, err := stack.call(t, "search_text", refSelector("git_ref", ref), map[string]any{"query": "中"}, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			usage := sourceTextUsage{bytes: sourceSearchMaxBytes - tc.remaining}
			return stack.srv.searchRefLiteral(ctx, req, requestViewFromContext(ctx), "中", 10, 10, ResolvedScope{}, []string{"wide.go"}, usage)
		})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		answer := refResultObject(t, res)
		require.Equal(t, tc.count, answer["count"])
		require.Equal(t, tc.incomplete, answer["incomplete"])
		evidence := answer["source_evidence"].(map[string]any)
		require.Equal(t, !tc.incomplete, evidence["corpus_complete"])
		require.Equal(t, tc.count, evidence["files_scanned"])
		if tc.incomplete {
			require.Equal(t, false, answer["count_is_exact"])
		}
	}
}

func TestRefLiteralSearchListsTheCommittedTree(t *testing.T) {
	stack := newRefStack(t)
	const ref = "refs/heads/main"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	primary := stack.srv.multiIndexer.GetIndexer(refTestPrefix)
	// The primary's graph holds an untracked file and no longer holds a committed one.
	stack.dirty(t, "scratch.go", "package repo\nfunc Scratch() {}\n")
	require.NoError(t, primary.IndexFile(filepath.Join(stack.repo, "scratch.go")))
	require.NoError(t, os.Remove(filepath.Join(stack.repo, "keep.go")))
	primary.EvictFile(filepath.Join(stack.repo, "keep.go"))
	require.NotEmpty(t, stack.store.GetFileNodes("repo/scratch.go"))
	require.Empty(t, stack.store.GetFileNodes("repo/keep.go"))

	res, err := stack.call(t, "search_text", refSelector("git_ref", ref),
		map[string]any{"query": "func "}, stack.srv.handleSearchText)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{"repo/edit.go", "repo/keep.go"}, searchTextMatchPaths(t, res))
	require.Equal(t, false, refResultObject(t, res)["incomplete"])
}

func TestRefLiteralSearchContinuesPastAnOversizedFile(t *testing.T) {
	stack := newRefStack(t)
	refWriteFiles(t, stack.repo, map[string]string{
		"aaa.go": "package repo\n// func " + strings.Repeat("x", 128) + "\n",
	})
	refGit(t, stack.repo, "add", "aaa.go")
	refGit(t, stack.repo, "commit", "-m", "add a file over the remaining allowance")
	const ref = "refs/heads/main"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	res, err := stack.call(t, "search_text", refSelector("git_ref", ref), map[string]any{"query": "func "},
		func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			usage := sourceTextUsage{bytes: sourceSearchMaxBytes - 100}
			return stack.srv.searchRefLiteral(ctx, req, requestViewFromContext(ctx), "func ", 10, 10, ResolvedScope{}, []string{"aaa.go", "edit.go"}, usage)
		})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{"repo/edit.go"}, searchTextMatchPaths(t, res))
	require.Equal(t, true, refResultObject(t, res)["incomplete"])
}

func TestRefLiteralSearchChargesRejectedReadsToTheByteBound(t *testing.T) {
	stack := newRefStack(t)
	body := strings.Repeat("x", 80)
	refWriteFiles(t, stack.repo, map[string]string{
		".gortex.yaml": "workspace: main-ws\nindex:\n  content:\n    max_document_bytes: 4\n",
		"a.txt":        body,
		"b.txt":        body,
	})
	stack.srv.configManager.LoadWorkspaceConfig(refTestPrefix, stack.repo)
	refGit(t, stack.repo, "add", "-A")
	refGit(t, stack.repo, "commit", "-m", "add documents over the configured limit")
	const ref = "refs/heads/main"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	res, err := stack.call(t, "search_text", refSelector("git_ref", ref), map[string]any{"query": "func "},
		func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			usage := sourceTextUsage{bytes: sourceSearchMaxBytes - 100}
			return stack.srv.searchRefLiteral(ctx, req, requestViewFromContext(ctx), "func ", 10, 10, ResolvedScope{}, []string{"a.txt", "b.txt"}, usage)
		})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	answer := refResultObject(t, res)
	require.Equal(t, true, answer["incomplete"])
	require.Equal(t, float64(0), answer["source_evidence"].(map[string]any)["files_scanned"])
}

func TestRefLiteralSearchSnapshotsIgnorePatternsDuringReload(t *testing.T) {
	stack := newRefStack(t)
	idx := stack.srv.multiIndexer.GetIndexer(refTestPrefix)
	cfg := stack.srv.configManager.GetRepoConfig(refTestPrefix)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 32 {
			idx.SetIgnorePatterns([]string{"generated"}, nil)
		}
	}()
	for range 32 {
		idx.TreeSearchAdmission(nil)
		idx.TreeSearchAdmission(&cfg.Index)
	}
	<-done
}

func TestRefLiteralSearchSkipsUnclaimedBlobsBeforeReading(t *testing.T) {
	stack := newRefStack(t)
	const ref = "refs/heads/main"
	refWriteFiles(t, stack.repo, map[string]string{
		"a.zzz":       strings.Repeat("x", 4096),
		"blank":       "",
		"chunk":       strings.Repeat("x", 4096),
		"handler.zzz": "#!/usr/bin/env python3\n# marker" + strings.Repeat(" ", 520),
		"script":      "#!/usr/bin/env python3\n# marker" + strings.Repeat(" ", 520),
	})
	refGit(t, stack.repo, "add", "-A")
	refGit(t, stack.repo, "commit", "-m", "add unsupported files and an extensionless script")
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	stack.dirty(t, "blank", "#!/bin/sh\n")
	stack.dirty(t, "script", "working copy")
	var scanned []string
	res, err := stack.call(t, "search_text", refSelector("git_ref", ref), map[string]any{"query": "marker"},
		func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			ctx = withSourceSearchHook(ctx, func(_ sourceSearchStage, target string) error {
				scanned = append(scanned, target)
				return nil
			})
			usage := sourceTextUsage{bytes: sourceSearchMaxBytes - 5000}
			return stack.srv.searchRefLiteral(ctx, req, requestViewFromContext(ctx), "marker", 10, 10, ResolvedScope{}, []string{"a.zzz", "blank", "chunk", "handler.zzz", "script"}, usage)
		})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{"a.zzz", "chunk", "handler.zzz", "script"}, scanned)
	require.Equal(t, []string{"repo/handler.zzz", "repo/script"}, searchTextMatchPaths(t, res))
	require.Equal(t, false, refResultObject(t, res)["incomplete"])
}

func TestRefLiteralSearchChargesDecodedOverflow(t *testing.T) {
	stack := newRefStack(t)
	raw := string(utf16LEWithBOM(t, strings.Repeat("中", 64)))
	refWriteFiles(t, stack.repo, map[string]string{"a.go": raw, "b.go": "package marker\n"})
	refGit(t, stack.repo, "add", "-A")
	refGit(t, stack.repo, "commit", "-m", "add oversized decoded source before small file")
	const ref = "refs/heads/main"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	for _, files := range []int{0, sourceSearchMaxFiles - 1} {
		res, err := stack.call(t, "search_text", refSelector("git_ref", ref), map[string]any{"query": "marker"},
			func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
				remaining := len(raw)
				if files != 0 {
					remaining += 20
				}
				usage := sourceTextUsage{bytes: sourceSearchMaxBytes - int64(remaining), files: files}
				return stack.srv.searchRefLiteral(ctx, req, requestViewFromContext(ctx), "marker", 10, 10, ResolvedScope{}, []string{"a.go", "b.go"}, usage)
			})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		require.Empty(t, searchTextMatchPaths(t, res))
		require.Equal(t, true, refResultObject(t, res)["incomplete"])
	}
}

func TestRefLiteralSearchReturnsPartialMatchesOnCancellation(t *testing.T) {
	stack := newRefStack(t)
	const ref = "refs/heads/main"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	res, err := stack.call(t, "search_text", refSelector("git_ref", ref), map[string]any{"query": "func "},
		func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			ctx = withSourceSearchHook(ctx, func(_ sourceSearchStage, target string) error {
				if target == "keep.go" {
					cancel()
				}
				return nil
			})
			return stack.srv.handleSearchText(ctx, req)
		})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{"repo/edit.go"}, searchTextMatchPaths(t, res))
	answer := refResultObject(t, res)
	require.Equal(t, true, answer["incomplete"])
	require.Equal(t, false, answer["count_is_exact"])
	evidence := answer["source_evidence"].(map[string]any)
	require.Equal(t, "partial", evidence["coverage"])
	require.Equal(t, "cancelled", evidence["partial_reason"])
}

func TestRefLiteralSearchReturnsPartialMatchesBeforeTheToolDeadline(t *testing.T) {
	stack := newRefStack(t)
	const ref = "refs/heads/main"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	stack.srv.ToolCallTimeout = 5 * time.Second // a slow start must leave more than twice the finalize reserve
	bound := stack.srv.boundToolHandler(func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		scanDeadline, _ := sourceSearchPhaseDeadlines(deadline, time.Now())
		ctx = withSourceSearchHook(ctx, func(_ sourceSearchStage, target string) error {
			if target == "keep.go" { // a slow file uses the rest of the scan time
				time.Sleep(time.Until(scanDeadline) + 10*time.Millisecond)
			}
			return nil
		})
		return stack.srv.handleSearchText(ctx, req)
	})
	res, err := stack.call(t, "search_text", refSelector("git_ref", ref), map[string]any{"query": "func "}, bound)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{"repo/edit.go"}, searchTextMatchPaths(t, res))
	evidence := refResultObject(t, res)["source_evidence"].(map[string]any)
	require.Equal(t, "deadline_exceeded", evidence["partial_reason"])
}

func TestWorkingCopyLaneScanWithholdsRedactedValues(t *testing.T) {
	stack := newRefStack(t)
	idx := stack.srv.multiIndexer.GetIndexer(refTestPrefix)
	raw := []byte("DB_PASSWORD=EnvSecretValue123\nPLAIN=visible_marker\n")
	for query, rows := range map[string]int{"visible_marker": 1, "DB_PASSWORD": 1, "EnvSecretValue": 0, "redacted": 0, "absent": 0} {
		got, err := stack.srv.scanSourceSearchText(t.Context(), idx, filepath.Join(stack.repo, ".env"), ".env", raw, query, nil, 10, &sourceTextUsage{})
		require.NoError(t, err)
		require.Len(t, got, rows, query)
	}
}

func BenchmarkSourceSearchTextUnmatchedLiteral(b *testing.B) {
	srv := &Server{}
	body := []byte(strings.Repeat("name: value\n", 1<<14))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := srv.scanDecodedSourceLines(context.Background(), "a.yaml", "a.yaml", body, "absent", nil, 10); err != nil {
			b.Fatal(err)
		}
	}
}
