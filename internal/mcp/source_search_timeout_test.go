//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

// TestSourceSearchTimeoutPendingAutomaticCheckoutLiteralRequest is the
// original case through the real handler: a literal unscoped query on a
// pending automatic checkout answers from the working copy without waiting
// for relationship publication.
func TestSourceSearchTimeoutPendingAutomaticCheckoutLiteralRequest(t *testing.T) {
	stack := newViewStack(t)
	dir := filepath.Join(stack.worktreeRoot, "bench", "load")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"),
		[]byte("package benchmark\n// see bench/load/README.md for the benchmark procedure\n"), 0o644))
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
	stack.srv.freshnessWaiter = &fakeFreshnessWaiter{answer: func(int, string, string) (*indexer.CheckoutRefreshTicket, error) {
		t.Fatal("literal text search waited for graph publication")
		return nil, nil
	}}

	res, err := stack.callHandler(t, stack.worktreeRoot, "search_text",
		map[string]any{"query": "bench/load/README.md"}, stack.srv.handleSearchText)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	got := resultJSON(t, res)
	require.Equal(t, float64(1), got["count"])
	matches := got["matches"].([]any)
	require.Len(t, matches, 1)
	match := matches[0].(map[string]any)
	require.Equal(t, "repo/bench/load/README.md", match["path"])
	require.Equal(t, float64(2), match["line"])
	require.Equal(t, "// see bench/load/README.md for the benchmark procedure", match["text"])
	evidence := got["source_evidence"].(map[string]any)
	require.Equal(t, true, evidence["verified"])
	require.Equal(t, "complete", evidence["coverage"])
	require.Equal(t, true, evidence["corpus_complete"])
	require.Equal(t, float64(1), evidence["files_scanned"])

	res, err = stack.callHandler(t, stack.worktreeRoot, "search_text",
		map[string]any{"query": "bench/load/README.md", "path": "bench"}, stack.srv.handleSearchText)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{"repo/bench/load/README.md"}, searchTextMatchPaths(t, res))

	res, err = stack.callHandler(t, stack.worktreeRoot, "search_text",
		map[string]any{"query": "absent_literal_here"}, stack.srv.handleSearchText)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	missing := resultJSON(t, res)
	require.Equal(t, float64(0), missing["count"])
	missingEvidence := missing["source_evidence"].(map[string]any)
	require.Equal(t, "complete", missingEvidence["coverage"])
	require.Equal(t, true, missingEvidence["corpus_complete"])
}

func TestSourceSearchTimeoutBoundaryInterruptions(t *testing.T) {
	writeFiles := func(t *testing.T, root string, files map[string]string) {
		t.Helper()
		for name, body := range files {
			path := filepath.Join(root, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
		}
	}

	t.Run("initial inventory", func(t *testing.T) {
		srv, root := setupTestServer(t)
		writeFiles(t, root, map[string]string{"a.go": "package a\n// needle here\n"})
		hook := func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeInventory {
				return errSourceSearchCutoff
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Empty(t, got["matches"])
		require.Equal(t, false, got["count_is_exact"])
		require.Contains(t, got["partial_note"], "does not establish absence")
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, false, evidence["verified"])
		require.Equal(t, float64(0), evidence["files_scanned"])
		require.Equal(t, "partial", evidence["coverage"])
		require.Equal(t, "deadline_exceeded", evidence["partial_reason"])
		require.Equal(t, false, evidence["corpus_complete"])

		res, err = callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "text"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		text := viewResultText(t, res)
		require.Contains(t, text, "partial coverage: deadline_exceeded; count_is_exact=false; zero matches does not establish absence")
		require.Contains(t, text, "source_evidence: verified=false corpus_complete=false files_scanned=0 coverage=partial partial_reason=deadline_exceeded")
	})

	t.Run("second file after first hit", func(t *testing.T) {
		srv, root := setupTestServer(t)
		writeFiles(t, root, map[string]string{
			"a.go": "package a\n// needle alpha\n",
			"b.go": "package b\n// needle beta\n",
		})
		hook := func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeScanFile && target == "b.go" {
				return errSourceSearchCutoff
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Equal(t, float64(1), got["count"])
		matches := got["matches"].([]any)
		require.Equal(t, "a.go", matches[0].(map[string]any)["path"])
		require.Equal(t, false, got["count_is_exact"])
		require.NotContains(t, got, "_truncated_by_limit")
		require.Contains(t, got["partial_note"], "verified prefix")
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, true, evidence["verified"])
		require.Equal(t, float64(1), evidence["files_scanned"])
		require.Equal(t, "partial", evidence["coverage"])
		require.Equal(t, "deadline_exceeded", evidence["partial_reason"])
	})

	t.Run("no hit scan", func(t *testing.T) {
		srv, root := setupTestServer(t)
		writeFiles(t, root, map[string]string{
			"a.go": "package a\n// ordinary\n",
			"b.go": "package b\n// ordinary\n",
		})
		hook := func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeScanFile && target == "b.go" {
				return errSourceSearchCutoff
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Empty(t, got["matches"])
		require.Equal(t, false, got["count_is_exact"])
		require.Contains(t, got["partial_note"], "does not establish absence")
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, false, evidence["verified"])
		require.Equal(t, float64(1), evidence["files_scanned"])
		require.Equal(t, "partial", evidence["coverage"])
		require.Equal(t, "deadline_exceeded", evidence["partial_reason"])
	})

	t.Run("second inventory", func(t *testing.T) {
		srv, root := setupTestServer(t)
		require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
		writeFiles(t, root, map[string]string{"a.go": "package a\n// needle alpha\n"})
		hook := func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeSecondInventory {
				return errSourceSearchCutoff
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Equal(t, float64(1), got["count"])
		require.Equal(t, "a.go", got["matches"].([]any)[0].(map[string]any)["path"])
		require.Equal(t, false, got["count_is_exact"])
		require.Contains(t, got["partial_note"], "verified prefix")
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, true, evidence["verified"])
		require.Equal(t, float64(1), evidence["files_scanned"])
		require.Equal(t, "partial", evidence["coverage"])
		require.Equal(t, "deadline_exceeded", evidence["partial_reason"])
	})

	t.Run("changed hit is not returned", func(t *testing.T) {
		srv, root := setupTestServer(t)
		require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
		writeFiles(t, root, map[string]string{"a.go": "package a\n// needle alpha\n"})
		mutated := false
		hook := func(stage sourceSearchStage, target string) error {
			switch stage {
			case sourceSearchStageBeforeFileAdmission:
				if target == "a.go" && !mutated {
					mutated = true
					require.NoError(t, os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n// ordinary\n"), 0o644))
				}
			case sourceSearchStageBeforeSecondInventory:
				return errSourceSearchCutoff
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.True(t, mutated)
		require.Empty(t, got["matches"])
		require.Contains(t, got["partial_note"], "does not establish absence")
	})

	t.Run("removed hit is not returned", func(t *testing.T) {
		srv, root := setupTestServer(t)
		require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
		writeFiles(t, root, map[string]string{"a.go": "package a\n// needle alpha\n"})
		removed := false
		hook := func(stage sourceSearchStage, target string) error {
			switch stage {
			case sourceSearchStageBeforeFileAdmission:
				if target == "a.go" && !removed {
					removed = true
					require.NoError(t, os.Remove(filepath.Join(root, "a.go")))
				}
			case sourceSearchStageBeforeSecondInventory:
				return errSourceSearchCutoff
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.True(t, removed)
		require.Empty(t, got["matches"])
		require.Contains(t, got["partial_note"], "does not establish absence")
	})

	t.Run("nested ignore excludes hit", func(t *testing.T) {
		srv, root := setupTestServer(t)
		require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
		writeFiles(t, root, map[string]string{"nested/a.go": "package a\n// needle alpha\n"})
		ignored := false
		hook := func(stage sourceSearchStage, target string) error {
			switch stage {
			case sourceSearchStageBeforeFileAdmission:
				if target == "nested/a.go" && !ignored {
					ignored = true
					require.NoError(t, os.WriteFile(filepath.Join(root, "nested", ".ignore"), []byte("a.go\n"), 0o644))
				}
			case sourceSearchStageBeforeSecondInventory:
				return errSourceSearchCutoff
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.True(t, ignored)
		require.Empty(t, got["matches"])
		require.Contains(t, got["partial_note"], "does not establish absence")
	})

	t.Run("root ignore excludes hit", func(t *testing.T) {
		srv, root := setupTestServer(t)
		require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
		writeFiles(t, root, map[string]string{"a.go": "package a\n// needle alpha\n"})
		ignored := false
		hook := func(stage sourceSearchStage, target string) error {
			switch stage {
			case sourceSearchStageBeforeFileAdmission:
				if target == "a.go" && !ignored {
					ignored = true
					require.NoError(t, os.WriteFile(filepath.Join(root, ".ignore"), []byte("a.go\n"), 0o644))
				}
			case sourceSearchStageBeforeSecondInventory:
				return errSourceSearchCutoff
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.True(t, ignored)
		require.Empty(t, got["matches"])
		require.Contains(t, got["partial_note"], "does not establish absence")
	})

	t.Run("symlink escaping checkout excludes hit", func(t *testing.T) {
		probeDir := t.TempDir()
		probeTarget := filepath.Join(probeDir, "target")
		require.NoError(t, os.WriteFile(probeTarget, nil, 0o644))
		if err := os.Symlink(probeTarget, filepath.Join(probeDir, "probe")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		srv, root := setupTestServer(t)
		require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
		writeFiles(t, root, map[string]string{"a.go": "package a\n// needle alpha\n"})
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "outside.go")
		require.NoError(t, os.WriteFile(outsideFile, []byte("package outside\n// needle outside\n"), 0o644))
		replaced := false
		hook := func(stage sourceSearchStage, target string) error {
			switch stage {
			case sourceSearchStageBeforeFileAdmission:
				if target == "a.go" && !replaced {
					replaced = true
					require.NoError(t, os.Remove(filepath.Join(root, "a.go")))
					require.NoError(t, os.Symlink(outsideFile, filepath.Join(root, "a.go")))
				}
			case sourceSearchStageBeforeSecondInventory:
				return errSourceSearchCutoff
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.True(t, replaced)
		require.Empty(t, got["matches"])
		require.Contains(t, got["partial_note"], "does not establish absence")
	})

	t.Run("hit verification prefix", func(t *testing.T) {
		srv, root := setupTestServer(t)
		writeFiles(t, root, map[string]string{
			"a.go": "package a\n// needle alpha\n",
			"b.go": "package b\n// needle beta\n",
		})
		hook := func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeVerifyRead && target == "b.go" {
				return errSourceSearchCutoff
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "limit": 2, "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Equal(t, float64(1), got["count"])
		require.Equal(t, "a.go", got["matches"].([]any)[0].(map[string]any)["path"])
		require.Equal(t, false, got["count_is_exact"])
		require.NotContains(t, got, "_truncated_by_limit", "an unverified page must not be reported as a limit hit")
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, true, evidence["verified"])
		require.Equal(t, float64(2), evidence["files_scanned"])
		require.Equal(t, "partial", evidence["coverage"])
		require.Equal(t, "deadline_exceeded", evidence["partial_reason"])
	})

	t.Run("non hit verification", func(t *testing.T) {
		srv, root := setupTestServer(t)
		require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
		writeFiles(t, root, map[string]string{
			"a.go": "package a\n// needle alpha\n",
			"b.go": "package b\n// ordinary\n",
		})
		hook := func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeVerifyRead && target == "b.go" {
				return errSourceSearchCutoff
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Equal(t, float64(1), got["count"])
		require.Equal(t, "a.go", got["matches"].([]any)[0].(map[string]any)["path"])
		require.Equal(t, false, got["count_is_exact"])
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, true, evidence["verified"])
		require.Equal(t, float64(2), evidence["files_scanned"])
		require.Equal(t, "partial", evidence["coverage"])
		require.Equal(t, "deadline_exceeded", evidence["partial_reason"])
	})

	t.Run("moving retry runs out of time", func(t *testing.T) {
		srv, root := setupTestServer(t)
		writeFiles(t, root, map[string]string{"a.go": "package a\n// needle alpha\n"})
		mutated := false
		inventories := 0
		hook := func(stage sourceSearchStage, target string) error {
			switch stage {
			case sourceSearchStageBeforeInventory:
				inventories++
				if inventories >= 2 {
					return errSourceSearchCutoff
				}
			case sourceSearchStageBeforeSecondInventory:
				if !mutated {
					mutated = true
					require.NoError(t, os.WriteFile(filepath.Join(root, "b.go"), []byte("package b\n// needle beta\n"), 0o644))
				}
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Empty(t, got["matches"], "rows from an invalidated attempt must never be returned")
		require.Equal(t, false, got["count_is_exact"])
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, false, evidence["verified"])
		require.Equal(t, float64(0), evidence["files_scanned"])
		require.Equal(t, "partial", evidence["coverage"])
		require.Equal(t, "deadline_exceeded", evidence["partial_reason"])
		require.True(t, mutated)
	})

	t.Run("expired parent propagates", func(t *testing.T) {
		srv, root := setupTestServer(t)
		writeFiles(t, root, map[string]string{"a.go": "package a\n// needle alpha\n"})
		parent, cancel := context.WithDeadline(sourceSearchTextContext(root), time.Now().Add(-time.Second))
		defer cancel()
		res, err := callSourceSearchText(t, srv, parent, map[string]any{"query": "needle"})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, res, "an expired parent must not be downgraded to a partial result")
	})

	t.Run("caller cancellation propagates", func(t *testing.T) {
		srv, root := setupTestServer(t)
		writeFiles(t, root, map[string]string{"a.go": "package a\n// needle alpha\n"})
		ctx, cancel := context.WithCancel(sourceSearchTextContext(root))
		defer cancel()
		ctx = withSourceSearchHook(ctx, func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeScanFile {
				cancel()
			}
			return nil
		})
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle"})
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, res, "parent cancellation must not be downgraded to a partial result")
	})
}

func TestSourceSearchTimeoutLimitOneSkipsLaterBodiesAndCompleteReadsOnce(t *testing.T) {
	srv, root := setupTestServer(t)
	require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
	for name, body := range map[string]string{
		"a.go": "package a\n// needle alpha\n",
		"b.go": "package b\n// needle beta\n",
		"c.go": "package c\n// ordinary\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(body), 0o644))
	}

	t.Run("complete", func(t *testing.T) {
		provisional := map[string]int{}
		verify := map[string]int{}
		secondWalks := 0
		hook := func(stage sourceSearchStage, target string) error {
			switch stage {
			case sourceSearchStageBeforeProvisionalRead:
				provisional[target]++
			case sourceSearchStageBeforeVerifyRead:
				verify[target]++
			case sourceSearchStageBeforeSecondInventory:
				secondWalks++
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Equal(t, float64(2), got["count"])
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, "complete", evidence["coverage"])
		require.Equal(t, float64(3), evidence["files_scanned"])
		require.Equal(t, true, evidence["verified"])
		for _, name := range []string{"a.go", "b.go", "c.go"} {
			require.Equal(t, 1, provisional[name], "one initial read for %s", name)
			require.Equal(t, 1, verify[name], "one independent verify for %s", name)
		}
		require.Equal(t, 1, secondWalks)
	})

	t.Run("limit one", func(t *testing.T) {
		provisional := map[string]int{}
		verify := map[string]int{}
		scanned := map[string]int{}
		secondWalks := 0
		hook := func(stage sourceSearchStage, target string) error {
			switch stage {
			case sourceSearchStageBeforeProvisionalRead:
				provisional[target]++
			case sourceSearchStageBeforeScanFile:
				scanned[target]++
			case sourceSearchStageBeforeVerifyRead:
				verify[target]++
			case sourceSearchStageBeforeSecondInventory:
				secondWalks++
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "limit": 1, "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Equal(t, float64(1), got["count"])
		require.Equal(t, "a.go", got["matches"].([]any)[0].(map[string]any)["path"])
		require.Equal(t, true, got["_truncated_by_limit"])
		require.Equal(t, float64(1), got["_limit_applied"])
		require.Equal(t, false, got["count_is_exact"])
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, "limit_reached", evidence["coverage"])
		require.Equal(t, false, evidence["corpus_complete"])
		require.Equal(t, float64(1), evidence["files_scanned"])
		require.Equal(t, true, evidence["verified"])
		require.Equal(t, 1, provisional["a.go"])
		require.Zero(t, provisional["b.go"], "later checkout bodies must not be opened after the page fills")
		require.Zero(t, provisional["c.go"])
		require.Zero(t, scanned["b.go"])
		require.Equal(t, 1, verify["a.go"])
		require.Zero(t, verify["b.go"])
		require.Zero(t, verify["c.go"])
		require.Equal(t, 1, secondWalks, "admission still runs after the page fills")
	})
}

func TestSourceSearchTimeoutInPlaceRewriteAndMovingScopeRetry(t *testing.T) {
	t.Run("equal size restored mtime rewrite", func(t *testing.T) {
		srv, root := setupTestServer(t)
		require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
		path := filepath.Join(root, "a.go")
		require.NoError(t, os.WriteFile(path, []byte("package a\n// needle oldvalue\n"), 0o644))
		info, err := os.Stat(path)
		require.NoError(t, err)
		mutated := false
		provisional, verify := 0, 0
		hook := func(stage sourceSearchStage, target string) error {
			if target != "a.go" {
				return nil
			}
			switch stage {
			case sourceSearchStageBeforeProvisionalRead:
				provisional++
			case sourceSearchStageBeforeVerifyRead:
				verify++
				if !mutated {
					mutated = true
					require.NoError(t, os.WriteFile(path, []byte("package a\n// needle newvalue\n"), 0o644))
					require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
				}
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Equal(t, float64(1), got["count"])
		text := got["matches"].([]any)[0].(map[string]any)["text"].(string)
		require.Contains(t, text, "newvalue")
		require.NotContains(t, text, "oldvalue")
		require.True(t, mutated)
		require.Equal(t, 2, provisional)
		require.Equal(t, 2, verify)
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, "complete", evidence["coverage"])
		require.Equal(t, true, evidence["verified"])
		require.Equal(t, float64(1), evidence["files_scanned"])
	})

	t.Run("moving scope retries and resets counters", func(t *testing.T) {
		srv, root := setupTestServer(t)
		require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
		require.NoError(t, os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n// needle alpha\n"), 0o644))
		mutated := false
		hook := func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeSecondInventory && !mutated {
				mutated = true
				require.NoError(t, os.WriteFile(filepath.Join(root, "b.go"), []byte("package b\n// needle beta\n"), 0o644))
			}
			return nil
		}
		ctx := withSourceSearchHook(sourceSearchTextContext(root), hook)
		res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": "json"})
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Equal(t, float64(2), got["count"])
		require.Equal(t, []string{"a.go", "b.go"}, searchTextMatchPaths(t, res))
		require.True(t, mutated)
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, "complete", evidence["coverage"])
		require.Equal(t, true, evidence["corpus_complete"])
		require.Equal(t, true, evidence["verified"])
		require.Equal(t, float64(2), evidence["files_scanned"], "counters come from the surviving attempt")
	})
}

func TestSourceSearchTimeoutRedactionPlaceholderAndGuesses(t *testing.T) {
	srv, root := setupTestServer(t)
	require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".env"),
		[]byte("DB_PASSWORD=EnvSecretValue123\nPLAIN=visible_marker\n"), 0o600))
	ctx := sourceSearchTextContext(root)

	callJSON := func(args map[string]any) map[string]any {
		t.Helper()
		args["format"] = "json"
		res, err := callSourceSearchText(t, srv, ctx, args)
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		return resultJSON(t, res)
	}

	visible := callJSON(map[string]any{"query": "DB_PASSWORD"})
	require.Equal(t, float64(1), visible["count"], "a visible key outside the placeholder still matches")
	visibleMatch := visible["matches"].([]any)[0].(map[string]any)
	require.Equal(t, ".env", visibleMatch["path"])
	require.Equal(t, "DB_PASSWORD=«redacted»", visibleMatch["text"])

	for _, query := range []string{"EnvSecretValue123", "EnvSecretValue", "redacted", "«redacted»"} {
		got := callJSON(map[string]any{"query": query})
		require.Equal(t, float64(0), got["count"], "withheld value or placeholder literal must not confirm a secret: %q", query)
	}
	for _, query := range []string{"DB_PASSWORD=Env[S]", "DB_PASSWORD=Env[X]"} {
		got := callJSON(map[string]any{"query": query, "regexp": true})
		require.Equal(t, float64(0), got["count"], "regex probing a withheld line must return no row: %q", query)
	}
	for _, pair := range [][2]map[string]any{
		{
			{"query": "DB_PASSWORD=Env[S]", "regexp": true},
			{"query": "DB_PASSWORD=Env[X]", "regexp": true},
		},
		{
			{"query": "redacted"},
			{"query": "redactex"},
		},
	} {
		right := callJSON(pair[0])
		wrong := callJSON(pair[1])
		require.Equal(t, stripQueryJSON(t, wrong), stripQueryJSON(t, right), "right and wrong withheld-value guesses must agree")
	}

	plain := callJSON(map[string]any{"query": "visible_marker"})
	require.Equal(t, float64(1), plain["count"])
	require.Equal(t, "PLAIN=visible_marker", plain["matches"].([]any)[0].(map[string]any)["text"])
}

func TestSourceSearchTimeoutOverlayBaseSHADrift(t *testing.T) {
	srv, root := setupTestServer(t)
	path := filepath.Join(root, "main.go")
	old := []byte("package main\n// needle disk old\n")
	require.NoError(t, os.WriteFile(path, old, 0o644))
	ctx := sourceSearchTextContext(root)
	ctx = withOverlayRequestSnapshot(ctx, &overlayRequestSnapshot{canonical: true, files: []daemon.OverlayFile{{
		Path: path, Content: "package editor\n// needle editor\n", BaseSHA: gitBlobSHA(old),
	}}})
	mutated := false
	ctx = withSourceSearchHook(ctx, func(stage sourceSearchStage, target string) error {
		if stage == sourceSearchStageBeforeSecondInventory && !mutated {
			mutated = true
			require.NoError(t, os.WriteFile(path, []byte("package main\n// needle disk new\n"), 0o644))
		}
		return nil
	})
	res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle"})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, viewResultText(t, res), "overlay drift")
	require.True(t, mutated)
}

func TestSourceSearchTimeoutPartialFormatsAndSmallBudget(t *testing.T) {
	for _, format := range []string{"json", "toon", "gcx"} {
		t.Run("checkout partial/"+format, func(t *testing.T) {
			srv, root := setupTestServer(t)
			require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
			require.NoError(t, os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n// needle alpha\n"), 0o644))
			ctx := withSourceSearchHook(sourceSearchTextContext(root), func(stage sourceSearchStage, target string) error {
				if stage == sourceSearchStageBeforeScanFile {
					return errSourceSearchCutoff
				}
				return nil
			})
			res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "needle", "format": format})
			require.NoError(t, err)
			require.False(t, res.IsError, viewResultText(t, res))
			text := viewResultText(t, res)
			require.Contains(t, text, "partial")
			require.Contains(t, text, "deadline_exceeded")
			require.Contains(t, text, "does not establish absence")
			if format == "json" {
				got := resultJSON(t, res)
				require.Equal(t, false, got["count_is_exact"])
			}
		})
	}

	t.Run("grant partial small text budget", func(t *testing.T) {
		server, repo := setupTestServer(t)
		configureTimeoutGrants(t, server, repo, "grant needle one\n", "grant needle two\n")
		ctx := withRequestView(context.Background(), sourceGrantView(repo))
		reads := 0
		ctx = withSourceSearchHook(ctx, func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeGrantRead {
				reads++
				if reads == 2 {
					return errSourceSearchCutoff
				}
			}
			return nil
		})
		res, err := server.handleSearchText(ctx, makeReq("search_text", map[string]any{
			"query": "grant needle", "format": "text", "max_bytes": 220,
		}))
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		text := viewResultText(t, res)
		require.Contains(t, text, "grant coverage partial: deadline_exceeded; count_is_exact=false")
		require.Contains(t, text, "grant_evidence: verified_per_file=true snapshot=false files_scanned=1 coverage=partial partial_reason=deadline_exceeded")
	})
}

func TestSourceSearchTimeoutInRootAliasesAndEscapingTarget(t *testing.T) {
	srv, root := setupTestServer(t)
	require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
	const marker = "SOURCE_ALIAS_MARKER_7f91"
	require.NoError(t, os.WriteFile(filepath.Join(root, "shared.go"),
		[]byte("package app\n// "+marker+"\nfunc Shared() {}\n"), 0o644))
	outside := filepath.Join(t.TempDir(), "outside.go")
	require.NoError(t, os.WriteFile(outside, []byte("package outside\n// "+marker+"\n"), 0o644))
	if err := os.Symlink("shared.go", filepath.Join(root, "rel.go")); err != nil {
		t.Skipf("relative symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(root, "shared.go"), filepath.Join(root, "abs.go")); err != nil {
		t.Skipf("absolute symlinks unavailable: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape.go")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	ctx := sourceSearchTextContext(root)
	res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": marker, "format": "json"})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	got := resultJSON(t, res)
	require.Equal(t, []string{"abs.go", "rel.go", "shared.go"}, searchTextMatchPaths(t, res))
	require.NotContains(t, viewResultText(t, res), "outside.go")
	evidence := got["source_evidence"].(map[string]any)
	require.Equal(t, "complete", evidence["coverage"])
	require.Equal(t, true, evidence["verified"])
	require.Equal(t, float64(3), evidence["files_scanned"])
}

func TestSourceSearchTimeoutWindowsJunctionRootAndEscape(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows junction semantics")
	}
	srv, root := setupTestServer(t)
	require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
	const marker = "JUNCTION_SOURCE_MARKER_2f71"
	realDir := filepath.Join(root, "real")
	require.NoError(t, os.MkdirAll(realDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(realDir, "inside.go"),
		[]byte("package inside\n// "+marker+"\n"), 0o644))
	external := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(external, "outside.go"),
		[]byte("package outside\n// "+marker+"\n"), 0o644))
	inLink := filepath.Join(root, "jin")
	if out, err := exec.Command("cmd", "/C", "mklink", "/J", inLink, realDir).CombinedOutput(); err != nil {
		t.Skipf("mklink /J unavailable: %v: %s", err, out)
	}
	outLink := filepath.Join(root, "jout")
	if out, err := exec.Command("cmd", "/C", "mklink", "/J", outLink, external).CombinedOutput(); err != nil {
		t.Skipf("mklink /J unavailable: %v: %s", err, out)
	}
	rootAlias := filepath.Join(t.TempDir(), "repo-alias")
	if out, err := exec.Command("cmd", "/C", "mklink", "/J", rootAlias, root).CombinedOutput(); err != nil {
		t.Skipf("mklink /J unavailable: %v: %s", err, out)
	}
	ctx := sourceSearchTextContext(rootAlias)
	res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": marker, "format": "json"})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{"real/inside.go"}, searchTextMatchPaths(t, res))
	require.NotContains(t, viewResultText(t, res), "outside.go")
	evidence := resultJSON(t, res)["source_evidence"].(map[string]any)
	require.Equal(t, "complete", evidence["coverage"])
	require.Equal(t, true, evidence["verified"])
	require.Equal(t, float64(1), evidence["files_scanned"])
}

func TestSourceSearchTimeoutRegexpPhysicalLinesAndCRLF(t *testing.T) {
	srv, root := setupTestServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "lines.go"), []byte("package lines\r\n// marker\r\n"), 0o644))
	ctx := sourceSearchTextContext(root)
	res, err := callSourceSearchText(t, srv, ctx, map[string]any{"query": "^// marker$", "regexp": true, "path": "lines.go", "format": "json"})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	got := resultJSON(t, res)
	require.Equal(t, float64(1), got["count"])
	match := got["matches"].([]any)[0].(map[string]any)
	require.Equal(t, float64(2), match["line"])
	require.Equal(t, "// marker", match["text"])
	res, err = callSourceSearchText(t, srv, ctx, map[string]any{"query": "^$", "regexp": true, "path": "lines.go", "format": "json"})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, float64(0), resultJSON(t, res)["count"], "final newline must not invent an empty line")
}
