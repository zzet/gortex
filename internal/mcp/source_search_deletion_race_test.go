//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestSourceSearchSnapshotRetriesWrappedDeletion(t *testing.T) {
	for _, mutateOnVerify := range []bool{false, true} {
		name := "provisional_read"
		if mutateOnVerify {
			name = "verification_read"
		}
		t.Run(name, func(t *testing.T) {
			stack := newViewStack(t)
			dir := filepath.Join(stack.worktreeRoot, "retry")
			require.NoError(t, os.MkdirAll(dir, 0755))
			survivor, deleted := filepath.Join(dir, "a.go"), filepath.Join(dir, "z.go")
			before := []byte("package retry\nfunc BeforeNeedle() {}\n")
			after := []byte("package retry\nfunc SurvivingNeedle() {}\n")
			require.NoError(t, os.WriteFile(survivor, before, 0644))
			require.NoError(t, os.WriteFile(deleted, []byte("package retry\nfunc DeletedNeedle() {}\n"), 0644))
			view := &requestView{sourceScope: "declarations", sourceRepoPrefix: "repo", viewRoot: stack.worktreeRoot}
			ctx := withRequestView(t.Context(), view)
			mutated := false
			provisionalSurvivorReads, verifySurvivorReads := 0, 0
			hook := func(stage sourceSearchStage, target string) error {
				switch stage {
				case sourceSearchStageBeforeProvisionalRead:
					if target == "retry/a.go" {
						provisionalSurvivorReads++
					}
					if !mutateOnVerify && !mutated && target == "retry/z.go" {
						mutated = true
						require.NoError(t, os.WriteFile(survivor, after, 0644))
						require.NoError(t, os.Remove(deleted))
					}
				case sourceSearchStageBeforeVerifyRead:
					if target == "retry/a.go" {
						verifySurvivorReads++
					}
					if mutateOnVerify && !mutated && target == "retry/z.go" {
						mutated = true
						require.NoError(t, os.WriteFile(survivor, after, 0644))
						require.NoError(t, os.Remove(deleted))
					}
				}
				return nil
			}
			ctx = withSourceSearchHook(ctx, hook)
			corpus, err := stack.srv.sourceSearchSnapshot(ctx, view, []string{"retry"}, ResolvedScope{})
			require.NoError(t, err)
			require.Len(t, corpus.files, 1)
			require.Equal(t, "retry/a.go", corpus.files[0].path)
			require.Equal(t, after, corpus.files[0].content, "retry must resample earlier files, not omit only the disappeared path")
			require.True(t, corpus.files[0].verified)
			require.Equal(t, 2, provisionalSurvivorReads, "one provisional read per attempt")
			require.GreaterOrEqual(t, verifySurvivorReads, 1)
			require.True(t, mutated)
			var req mcplib.CallToolRequest
			req.Params.Arguments = map[string]any{"query": "Needle", "path": "retry"}
			res, err := stack.srv.handleSourceSearchSymbols(ctx, req, view, "Needle", pathFilterResult{paths: []string{"retry"}}, ResolvedScope{})
			require.NoError(t, err)
			require.False(t, res.IsError, viewResultText(t, res))
			require.Contains(t, viewResultText(t, res), "repo/retry/a.go::SurvivingNeedle")
			require.NotContains(t, viewResultText(t, res), "DeletedNeedle")
			require.NotContains(t, viewResultText(t, res), "BeforeNeedle")
		})
	}
}

func TestSourceSearchSnapshotDoesNotRetryOtherReadFailures(t *testing.T) {
	for _, failure := range []string{"permission", "nonregular", "escape"} {
		t.Run(failure, func(t *testing.T) {
			srv, root := setupTestServer(t)
			path := filepath.Join(root, "target.go")
			require.NoError(t, os.WriteFile(path, []byte("package target\n"), 0644))
			outside := filepath.Join(t.TempDir(), "outside.go")
			require.NoError(t, os.WriteFile(outside, []byte("package outside\nfunc PrivateNeedle() {}\n"), 0644))
			if failure == "escape" {
				probe := filepath.Join(root, "symlink-probe")
				if err := os.Symlink(outside, probe); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				require.NoError(t, os.Remove(probe))
			}
			view := &requestView{sourceScope: "declarations", viewRoot: root}
			calls := 0
			hook := func(stage sourceSearchStage, target string) error {
				if stage != sourceSearchStageBeforeProvisionalRead || target != "target.go" {
					return nil
				}
				calls++
				switch failure {
				case "permission":
					return fmt.Errorf("physical read: %w", &os.PathError{Op: "open", Path: path, Err: os.ErrPermission})
				case "nonregular":
					require.NoError(t, os.Remove(path))
					require.NoError(t, os.Mkdir(path, 0755))
				case "escape":
					require.NoError(t, os.Remove(path))
					require.NoError(t, os.Symlink(outside, path))
				}
				return nil
			}
			ctx := withSourceSearchHook(withRequestView(t.Context(), view), hook)
			files, err := srv.sourceSearchSnapshot(ctx, view, []string{"target.go"}, ResolvedScope{})
			require.Error(t, err)
			require.Nil(t, files)
			require.Equal(t, 1, calls, "non-ENOENT and confinement failures must not become retry success")
			require.NotErrorIs(t, err, errSourceSnapshotMoved)
			if failure == "permission" {
				require.ErrorIs(t, err, os.ErrPermission)
			}
		})
	}
}

func TestSourceSearchSnapshotDeletionRetriesKeepOriginalDeadline(t *testing.T) {
	t.Run("expired_original_deadline", func(t *testing.T) {
		srv, root := setupTestServer(t)
		deadline := time.Now().Add(-time.Second)
		view := &requestView{sourceScope: "declarations", viewRoot: root, freshness: &requestFreshnessOutcome{deadline: deadline}}
		calls := 0
		ctx := withRequestView(t.Context(), view)
		ctx = withSourceSearchHook(ctx, func(sourceSearchStage, string) error {
			calls++
			return nil
		})
		files, err := srv.sourceSearchSnapshot(ctx, view, nil, ResolvedScope{})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, files)
		require.Zero(t, calls, "expired original budget was replaced before a physical read")
		require.Equal(t, deadline, view.freshness.deadline)
	})
	t.Run("canceled_deletion_retry", func(t *testing.T) {
		srv, root := setupTestServer(t)
		path := filepath.Join(root, "target.go")
		content := []byte("package target\nfunc MovingNeedle() {}\n")
		require.NoError(t, os.WriteFile(path, content, 0644))
		view := &requestView{sourceScope: "declarations", viewRoot: root}
		ctx, cancel := context.WithCancel(withRequestView(t.Context(), view))
		defer cancel()
		reads := 0
		ctx = withSourceSearchHook(ctx, func(stage sourceSearchStage, target string) error {
			if stage != sourceSearchStageBeforeProvisionalRead || target != "target.go" {
				return nil
			}
			reads++
			require.NoError(t, os.Remove(path))
			cancel()
			return &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist}
		})
		files, err := srv.sourceSearchSnapshot(ctx, view, []string{"target.go"}, ResolvedScope{})
		require.ErrorIs(t, err, context.Canceled, "wrapped deletion must reach the cancelable resample wait")
		require.Nil(t, files)
		require.Equal(t, 1, reads)
	})
}
