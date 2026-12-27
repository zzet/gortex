//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func gitDiffText(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir, "diff", "-U3"}, args...)...).Output()
	require.NoError(t, err)
	return string(out)
}

// TestDiffToolsWithholdConfigSecrets: a tool that serves a diff withholds what
// read_file withholds, also when the key of a value is outside the hunk, and
// serves everything else as git printed it.
func TestDiffToolsWithholdConfigSecrets(t *testing.T) {
	list := func(first, last string) string {
		return "name: demo\npasswords:\n  - made-up-" + first + "\n  - made-up-b\n  - made-up-c\n  - made-up-d\n  - made-up-e\n  - made-up-" + last + "\nport: 1\n"
	}
	const code = "package a\n\nfunc A() string {\n\tpassword := \"%s\"\n\treturn password\n}\n"
	dir := initReviewDiffGitRepo(t, map[string]string{
		".env":        "NAME=demo\nDB_PASSWORD=made-up-old\n",
		"config.yaml": list("a", "f"),
		"a.go":        fmt.Sprintf(code, "one"),
	})
	for name, content := range map[string]string{
		".env": "NAME=other\nDB_PASSWORD=made-up-new", "config.yaml": list("a", "g"), "a.go": fmt.Sprintf(code, "two"),
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	srv := indexedSiblingServer(t, dir)
	raw := gitDiffText(t, dir)
	require.Contains(t, raw, "made-up-g")

	var siblings strings.Builder
	for _, row := range decodeSiblingDiff(t, callSiblingDiff(t, srv, map[string]any{"scope": "unstaged"})).Siblings {
		siblings.WriteString(row.Diff)
	}
	var req mcp.CallToolRequest
	req.Params.Name = "review_patch"
	req.Params.Arguments = map[string]any{"scope": "unstaged", "format": "json"}
	patch, err := srv.handleReviewPatch(t.Context(), req)
	require.NoError(t, err)
	pack := callReviewPack(t, srv, map[string]any{"scope": "unstaged", "include_pack": true, "format": "json"})
	for tool, text := range map[string]string{
		"sibling_diff_context": siblings.String(),
		"review_patch":         patch.Content[0].(mcp.TextContent).Text,
		"review_pack":          pack.Content[0].(mcp.TextContent).Text,
	} {
		require.NotContains(t, text, "made-up-", tool)
		require.Contains(t, text, "  - «redacted»", tool)
		require.Contains(t, text, `password := `, "%s: code stays readable", tool)
	}

	ranges := regexp.MustCompile(`(?m)^@@ [^@]* @@`)
	red := srv.redactDiff(t.Context(), dir, raw, false)
	require.Equal(t, ranges.FindAllString(raw, -1), ranges.FindAllString(red, -1))
	require.Equal(t, strings.Count(raw, "\n"), strings.Count(red, "\n"))
	require.Contains(t, red, "+NAME=other\n+DB_PASSWORD=«redacted»\n\\ No newline at end of file\n")
	require.Contains(t, red, gitDiffText(t, dir, "a.go"))
}

func TestRedactDiffKeepsOtherText(t *testing.T) {
	const key = "-----BEGIN RSA PRIVATE KEY-----\nbWFkZS11cA==\n-----END RSA PRIVATE KEY-----"
	dir := initReviewDiffGitRepo(t, map[string]string{
		"crlf.txt": "a\r\nb\r\nc\r\n", "latin.txt": "caf\xe9\n", "end.go": "package a", "gone.md": "x\n", "old.yaml": "name: demo\npassword: made-up-1\nport: 1\n",
		"far.env": "DB_PASSWORD=made-up-2\n1\n2\n3\n4\n5\n", "key.go": "package a\n\nconst k = `" + key + "`\nvar n = 1\n",
	})
	runGitT(t, dir, "mv", "old.yaml", "new.txt")
	require.NoError(t, os.Remove(filepath.Join(dir, "gone.md")))
	for name, content := range map[string]string{
		"crlf.txt": "a\r\nB\r\nc\r\n", "latin.txt": "caf\xe9s\n", "end.go": "package b", "new.go": "package c\n",
		"new.txt": "name: demo\npassword: made-up-1\nport: 2\n", "far.env": "DB_PASSWORD=made-up-2\n1\n2\n3\n4\n6\n", "key.go": "package a\n\nconst k = `" + key + "`\nvar n = 2\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	runGitT(t, dir, "add", "-A")
	srv := &Server{}
	plain := gitDiffText(t, dir, "--cached", "-M", "--", "crlf.txt", "latin.txt", "end.go", "gone.md", "new.go")
	require.Equal(t, plain, srv.redactDiff(t.Context(), dir, plain, false))

	raw := gitDiffText(t, dir, "--cached", "-M")
	require.Contains(t, raw, "@@ DB_PASSWORD=made-up-2")
	red := srv.redactDiff(t.Context(), dir, raw, false)
	for _, secret := range []string{"made-up-1", "made-up-2", "bWFkZS11cA"} {
		require.NotContains(t, red, secret)
	}
	require.Contains(t, red, "+port: 2")
	require.Contains(t, red, "-var n = 1\n+var n = 2\n")
	require.Equal(t, strings.Count(raw, "\n"), strings.Count(red, "\n"))

	off := false
	srv.operatorRedactConfigSecrets = &off
	require.Equal(t, raw, srv.redactDiff(t.Context(), dir, raw, false))
}

// TestRedactDiffMergeConflict: a combined diff has no hunks to redact.
func TestRedactDiffMergeConflict(t *testing.T) {
	dir := initReviewDiffGitRepo(t, map[string]string{".env": "DB_PASSWORD=made-up-1\n"})
	runGitT(t, dir, "switch", "-c", "other")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("DB_PASSWORD=made-up-2\n"), 0o644))
	runGitT(t, dir, "commit", "-am", "other")
	runGitT(t, dir, "switch", "main")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("DB_PASSWORD=made-up-3\n"), 0o644))
	runGitT(t, dir, "commit", "-am", "main")
	require.Error(t, exec.Command("git", "-C", dir, "merge", "other").Run())
	raw := gitDiffText(t, dir)
	require.Contains(t, raw, "made-up-2")
	require.NotContains(t, (&Server{}).redactDiff(t.Context(), dir, raw, false), "made-up")
}

// TestRedactDiffPrivateKeyOutsideHunk: the lines of a private key are withheld
// in any file, also when its first or last line is not in the hunk.
func TestRedactDiffPrivateKeyOutsideHunk(t *testing.T) {
	var body []string
	for i := range 6 {
		body = append(body, fmt.Sprintf("bWFkZS11cC1rZXktbGluZS0%d", i))
	}
	key := "-----BEGIN PRIVATE KEY-----\n" + strings.Join(body, "\n") + "\n-----END PRIVATE KEY-----\n"
	middle := strings.Replace(key, body[3], strings.ToLower(body[3]), 1)
	for name, tc := range map[string]struct{ file, before, after string }{
		"below":          {"k.go", "package a\n\nconst k = `" + key + "`\nvar n = 1\n", "package a\n\nconst k = `" + key + "`\nvar n = 2\n"},
		"middle":         {"k.go", "package a\n\nconst k = `" + key + "`\n", "package a\n\nconst k = `" + middle + "`\n"},
		"hunk header":    {"k.md", key + "\n1\n2\n3\n4\nn = 1\n", key + "\n1\n2\n3\n4\nn = 2\n"},
		"key is new":     {"k.go", "package a\n", "package a\n\nconst k = `" + key + "`\n"},
		"end is removed": {"k.go", "package a\n\nconst k = `" + key + "`\n", "package a\n\nconst k = `" + strings.Join(body, "\n") + "`\n"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := initReviewDiffGitRepo(t, map[string]string{tc.file: tc.before})
			require.NoError(t, os.WriteFile(filepath.Join(dir, tc.file), []byte(tc.after), 0o644))
			raw := gitDiffText(t, dir)
			require.Contains(t, strings.ToLower(raw), "bwfkzs11cc1rzxktbgluzs0")
			red := (&Server{}).redactDiff(t.Context(), dir, raw, false)
			if name == "end is removed" {
				// The new version has no markers, so read_file serves it too.
				red = regexp.MustCompile(`(?m)^[+ ].*$`).ReplaceAllString(red, "")
			}
			require.NotContains(t, strings.ToLower(red), "bwfkzs11cc1rzxktbgluzs0")
			require.Equal(t, strings.Count(raw, "\n"), strings.Count(red, "\n"))
		})
	}
}

// TestRedactDiffConfigByLanguage: a file is a config file here when it is one
// for read_file, which also goes by its language.
func TestRedactDiffConfigByLanguage(t *testing.T) {
	names := []string{"a.jsonc", "b.json5", "c.json", "Kustomization"}
	write := func(dir, value string) map[string]string {
		files := map[string]string{}
		for _, name := range names {
			files[name] = "{\n  \"port\": 1,\n  \"password\": \"made-up-" + value + "\"\n}\n"
			if name == "Kustomization" {
				files[name] = "port: 1\npassword: made-up-" + value + "\n"
			}
			if dir != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(files[name]), 0o644))
			}
		}
		return files
	}
	dir := initReviewDiffGitRepo(t, write("", "one"))
	write(dir, "two")
	red := indexedSiblingServer(t, dir).redactDiff(t.Context(), dir, gitDiffText(t, dir), false)
	require.Equal(t, len(names), strings.Count(red, "diff --git "))
	require.NotContains(t, red, "made-up")
}

// TestRedactDiffUnreadableOldVersion: without the old version it is unknown
// what a hunk holds.
func TestRedactDiffUnreadableOldVersion(t *testing.T) {
	dir := initReviewDiffGitRepo(t, map[string]string{"a.go": "package a\n"})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.go"), []byte("package b\n"), 0o644))
	raw := gitDiffText(t, dir)
	red := (&Server{}).redactDiff(t.Context(), t.TempDir(), raw, false)
	require.NotContains(t, red, "package")
	require.Equal(t, strings.Count(raw, "\n"), strings.Count(red, "\n"))
}

// TestRedactDiffManyFiles: the work grows with the size of the diff, not with
// its square.
func TestRedactDiffManyFiles(t *testing.T) {
	var diff strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&diff, "diff --git a/f%d.go b/f%d.go\nindex 1111111..2222222 100644\n--- a/f%d.go\n+++ b/f%d.go\n@@ -1 +1 @@\n-package a\n+package b\n", i, i, i, i)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	require.Equal(t, diff.String(), (&Server{}).redactDiff(t.Context(), "", diff.String(), false))
	runtime.ReadMemStats(&after)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(200*diff.Len()))
}
