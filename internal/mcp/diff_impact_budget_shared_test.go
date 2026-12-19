package mcp

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// slowImpactReader wraps a graph.Reader without implementing graph.Store so
// AnalyzeImpactContext runs fillImpactLive and hits GetInEdgesByNodeIDsContext.
// When stallAt > 0, calls before stallAt return immediately and calls at or
// after stallAt block until ctx expires. Otherwise each call sleeps for delay
// (honoring ctx cancellation).
type slowImpactReader struct {
	graph.Reader
	delay   time.Duration
	stallAt int64
	calls   atomic.Int64
}

func (r *slowImpactReader) readReviewFileVersions(ctx context.Context, keys []graph.ConstantFileKey) (map[graph.ConstantFileKey]graph.FileMetaRow, bool) {
	return readSelectedReviewFileVersions(ctx, r.Reader, keys)
}

func (r *slowImpactReader) GetInEdgesByNodeIDsContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	n := r.calls.Add(1)
	if r.stallAt > 0 {
		if n >= r.stallAt {
			<-ctx.Done()
			return nil, true, ctx.Err()
		}
	} else if r.delay > 0 {
		timer := time.NewTimer(r.delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, true, ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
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

func initDiffBudgetRepo(t *testing.T) (string, func(args ...string), func(rel, src string)) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	run("config", "diff.mnemonicPrefix", "false")
	run("config", "diff.noprefix", "false")

	write := func(rel, src string) {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		require.NoError(t, os.WriteFile(abs, []byte(src), 0o644))
	}
	return dir, run, write
}

// multiFileDiffRepo creates a git repository with n changed Go files between
// tag "base-ref" and HEAD. When withCallers is true, an unchanged callers file
// adds two direct callers into File1 so File1 carries MEDIUM risk while
// Files 2..n carry LOW risk.
func multiFileDiffRepo(t *testing.T, n int, withCallers bool) (string, []string) {
	t.Helper()
	dir, run, write := initDiffBudgetRepo(t)

	files := make([]string, n)
	for i := range n {
		rel := fmt.Sprintf("pkg/f%d.go", i+1)
		files[i] = rel
		write(rel, fmt.Sprintf("package pkg\n\nfunc Fn%d() int {\n\treturn %d\n}\n", i+1, i+1))
	}
	if withCallers {
		// Two direct callers of Fn1 lift pkg/f1.go to MEDIUM risk (directDeps >= 2).
		write("pkg/callers.go", "package pkg\n\nfunc CallerA() int {\n\treturn Fn1()\n}\n\nfunc CallerB() int {\n\treturn Fn1()\n}\n")
	}
	run("add", ".")
	run("commit", "-m", "base")
	run("tag", "base-ref")

	for i, rel := range files {
		write(rel, fmt.Sprintf("package pkg\n\nfunc Fn%d() int {\n\treturn %d\n}\n", i+1, i+10))
	}
	run("add", ".")
	run("commit", "-m", "change")
	return dir, files
}

func requireCompleteFalse(t *testing.T, complete *bool, msgAndArgs ...any) {
	t.Helper()
	require.NotNil(t, complete, "expected complete field to be present in JSON")
	require.False(t, *complete, msgAndArgs...)
}
