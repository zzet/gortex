//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
)

// repoBelowTests commits a small repository at <tmp>/tests/app, then changes
// pkg/widget.go and the test helper so that both hold a rulepack finding.
func repoBelowTests(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "tests", "app")
	files := []string{"pkg/widget.go", "tests/helper/helper.go"}
	write := func(src string) {
		for _, rel := range files {
			abs := filepath.Join(dir, filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
			require.NoError(t, os.WriteFile(abs, []byte(src), 0o644))
		}
	}
	write("package pkg\n")
	runGitT(t, dir, "init", "-b", "main")
	runGitT(t, dir, "config", "user.email", "t@t")
	runGitT(t, dir, "config", "user.name", "t")
	runGitT(t, dir, "config", "diff.mnemonicPrefix", "false")
	runGitT(t, dir, "config", "diff.noprefix", "false")
	runGitT(t, dir, "add", ".")
	runGitT(t, dir, "commit", "-m", "base")
	runGitT(t, dir, "tag", "base-ref")
	write(reviewRulepackFixture)
	runGitT(t, dir, "add", ".")
	runGitT(t, dir, "commit", "-m", "change")
	return dir
}

// A checkout below a folder named tests is scanned; its own tests are not.
// The repository name is `tests` too, so the graph prefix must not count.
func TestCheckoutBelowTestsFolderIsScanned(t *testing.T) {
	const rule = "go-unchecked-type-assertion"
	dir := repoBelowTests(t)
	srv, prefix := prefixedServerOver(t, dir, "tests")
	require.Equal(t, "tests", prefix)

	t.Run("search_ast", func(t *testing.T) {
		out := callSearchAST(t, srv, map[string]any{"detector": rule})
		require.EqualValues(t, 1, out["total"], "%v", out)
	})

	t.Run("changed files", func(t *testing.T) {
		matches := srv.reviewRulepackMatches(context.Background(),
			[]string{"pkg/widget.go", "tests/helper/helper.go"}, analysis.RepoRelativePath, prefix, nil)
		require.Len(t, matches, 1)
		require.Equal(t, "pkg/widget.go", matches[0].File)
	})

	const added = "@@ -0,0 +1,6 @@\n+package pkg\n+\n+func Widen(v any) string {\n+\ts := v.(string)\n+\treturn s\n+}\n"
	pasted := "diff --git a/pkg/new.go b/pkg/new.go\nnew file mode 100644\n--- /dev/null\n+++ b/pkg/new.go\n" + added +
		"diff --git a/tests/helper/new.go b/tests/helper/new.go\nnew file mode 100644\n--- /dev/null\n+++ b/tests/helper/new.go\n" + added
	for _, c := range []struct {
		name, file string
		args       map[string]any
	}{
		{"review of a branch", "pkg/widget.go", map[string]any{"repo": dir, "base": "base-ref"}},
		{"review of a pasted diff", "pkg/new.go", map[string]any{"repo": dir, "diff": pasted}},
	} {
		t.Run(c.name, func(t *testing.T) {
			out := decodeReviewDiff(t, callReview(t, srv, c.args))
			var files []string
			for _, comment := range out.Comments {
				if comment.Rule == rule {
					files = append(files, filepath.ToSlash(comment.File))
				}
			}
			require.Equal(t, []string{c.file}, files, "%+v", out)
		})
	}
}
