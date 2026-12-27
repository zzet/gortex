//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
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

	"github.com/zzet/gortex/internal/review"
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
	red := srv.redactDiff(t.Context(), dir, raw)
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
	require.Equal(t, plain, srv.redactDiff(t.Context(), dir, plain))

	raw := gitDiffText(t, dir, "--cached", "-M")
	require.Contains(t, raw, "@@ DB_PASSWORD=made-up-2")
	red := srv.redactDiff(t.Context(), dir, raw)
	for _, secret := range []string{"made-up-1", "made-up-2", "bWFkZS11cA"} {
		require.NotContains(t, red, secret)
	}
	require.Contains(t, red, "+port: 2")
	require.Contains(t, red, "-var n = 1\n+var n = 2\n")
	require.Equal(t, strings.Count(raw, "\n"), strings.Count(red, "\n"))

	off := false
	srv.operatorRedactConfigSecrets = &off
	require.Equal(t, raw, srv.redactDiff(t.Context(), dir, raw))
}

// TestRedactDiffMergeConflict: the merge diff of a config file is withheld, that
// of a source file has its values withheld line by line, in the hunk header too.
func TestRedactDiffMergeConflict(t *testing.T) {
	files := func(n string) map[string]string {
		return map[string]string{".env": "DB_PASSWORD=made-up-" + n + "\n",
			"a.go": "var k = \"" + diffTestToken + "\"\n\t// 1\n\t// 2\n\t// 3\n\t// 4\n\tf(" + n + ", \"" + diffTestToken + "\")\n"}
	}
	dir := initReviewDiffGitRepo(t, files("1"))
	change := func(n string) {
		for name, text := range files(n) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644))
		}
		runGitT(t, dir, "commit", "-am", n)
	}
	runGitT(t, dir, "switch", "-c", "other")
	change("2")
	runGitT(t, dir, "switch", "main")
	change("3")
	require.Error(t, exec.Command("git", "-C", dir, "merge", "other").Run())
	raw := gitDiffText(t, dir)
	require.Contains(t, raw, "made-up-2")
	require.Contains(t, raw, "@@@ var k = \"ghp_")
	red := (&Server{}).redactDiff(t.Context(), dir, raw)
	require.NotRegexp(t, "made-up|ghp_", red)
	require.Contains(t, red, "  \t// 4\n++<<<<<<< HEAD\n +\tf(3, \"«redacted»\")\n++=======\n+ \tf(2, \"«redacted»\")\n")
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
			red := (&Server{}).redactDiff(t.Context(), dir, raw)
			if name == "end is removed" {
				// The new version has no markers, so read_file serves it too.
				red = regexp.MustCompile(`(?m)^[+ ].*$`).ReplaceAllString(red, "")
			}
			require.NotContains(t, strings.ToLower(red), "bwfkzs11cc1rzxktbgluzs0")
			require.Equal(t, strings.Count(raw, "\n"), strings.Count(red, "\n"))
			if name == "middle" {
				require.Contains(t, red, "\n-«redacted»\n+«redacted»\n")
			}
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
	red := indexedSiblingServer(t, dir).redactDiff(t.Context(), dir, gitDiffText(t, dir))
	require.Equal(t, len(names), strings.Count(red, "diff --git "))
	require.NotContains(t, red, "made-up")
}

// TestRedactDiffUnreadableOldVersion: without the old version it is unknown
// what a hunk holds.
func TestRedactDiffUnreadableOldVersion(t *testing.T) {
	dir := initReviewDiffGitRepo(t, map[string]string{"a.go": "package a\n"})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.go"), []byte("package b\n"), 0o644))
	raw := gitDiffText(t, dir)
	red := (&Server{}).redactDiff(t.Context(), t.TempDir(), raw)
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
	require.Equal(t, diff.String(), (&Server{}).redactDiff(t.Context(), "", diff.String()))
	runtime.ReadMemStats(&after)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(200*diff.Len()))
}

const diffTestToken = "ghp_0123456789abcdefghijklmnopqrstuvwxyz"

// TestDiffToolsKeepDiffNextToOddNames: a file whose name a strict reader
// refuses changes nothing for the diff, neither for its own part nor for that
// of the other files.
func TestDiffToolsKeepDiffNextToOddNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("these names are not allowed there")
	}
	old := map[string]string{
		"z.go": "package a\n\nfunc N() int {\n\treturn 1\n}\n", "a:b.txt": "x\n", "p q\".txt": "x\n", "c:d.env": "DB_PASSWORD=made-up-1\nPORT=1\n",
	}
	dir := initReviewDiffGitRepo(t, old)
	for name, text := range map[string]string{
		"z.go": strings.Replace(old["z.go"], "return 1", "return 2", 1), "a:b.txt": "y\n", "p q\".txt": "y\n", "c:d.env": "DB_PASSWORD=made-up-2\nPORT=2\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644))
	}
	srv := indexedSiblingServer(t, dir)
	want := strings.NewReplacer("made-up-1", "«redacted»", "made-up-2", "«redacted»").Replace(gitDiffText(t, dir))
	require.Equal(t, want, srv.redactDiff(t.Context(), dir, gitDiffText(t, dir)))
	pack := callReviewPack(t, srv, map[string]any{"scope": "unstaged", "include_pack": true, "format": "json"})
	require.Contains(t, pack.Content[0].(mcp.TextContent).Text, `+\treturn 2\n-\treturn 1\n`)

	// A name that is not text cannot be written on every file system.
	raw := func(value string) string {
		cmd := exec.Command("git", "-C", dir, "hash-object", "-w", "--stdin")
		cmd.Stdin = strings.NewReader(value)
		id, err := cmd.Output()
		require.NoError(t, err)
		return strings.TrimSpace(string(id))
	}
	runGitT(t, dir, "update-index", "--add", "--cacheinfo", "100644,"+raw("x\n")+",caf\xe9.txt")
	runGitT(t, dir, "commit", "-qm", "name")
	runGitT(t, dir, "update-index", "--cacheinfo", "100644,"+raw("y\n")+",caf\xe9.txt")
	runGitT(t, dir, "add", "z.go")
	for _, quote := range []string{"true", "false"} {
		runGitT(t, dir, "config", "core.quotePath", quote)
		staged := gitDiffText(t, dir, "--cached")
		require.Contains(t, staged, "caf")
		require.Equal(t, staged, srv.redactDiff(t.Context(), dir, staged))
		pack = callReviewPack(t, srv, map[string]any{"scope": "staged", "include_pack": true, "format": "json"})
		require.Contains(t, pack.Content[0].(mcp.TextContent).Text, `+\treturn 2\n-\treturn 1\n`)
	}
}

// TestRedactDiffCutSection: git cuts the text in a hunk header, and a cut
// token no longer looks like one.
func TestRedactDiffCutSection(t *testing.T) {
	long := "var aVeryLongVariableNameForTheProductionDeployment = "
	body := "\t// 1\n\t// 2\n\t// 3\n\t// 4\n\t// 5\n\t// 6\n\t// 7\n\t// 8\n\t// 9\n"
	before := "package a\n\n" + long + `"` + diffTestToken + "\"\n" + body + "func ordinary() {}\n" + body + "\t// last\n"
	dir := initReviewDiffGitRepo(t, map[string]string{"t.go": before})
	after := strings.Replace(strings.Replace(before, "// 5", "// five", 1), "// last", "// end", 1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "t.go"), []byte(after), 0o644))
	for _, context := range []string{"-U3", "-U0"} {
		raw := gitDiffText(t, dir, context)
		require.Contains(t, raw, "@@ "+long+`"ghp_0123`)
		require.Contains(t, raw, "@@ func ordinary() {}\n")
		cut := regexp.MustCompile(`"ghp_[0-9a-z]*\n`)
		require.Equal(t, cut.ReplaceAllString(raw, "\"«redacted»\n"), (&Server{}).redactDiff(t.Context(), dir, raw), context)
	}
}

// TestRedactDiffPartialOldVersion: git can succeed and still return less than
// the file.
func TestRedactDiffPartialOldVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for git is a shell script")
	}
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	key := "// k\n-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("bWFkZS11cC1rZXktbGluZQ\n", 9) + "-----END PRIVATE KEY-----\n"
	dir := initReviewDiffGitRepo(t, map[string]string{"k.go": key, "b.go": "package b\n"})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "k.go"), []byte(strings.Replace(key, "// k", "// j", 1)), 0o644))
	raw := gitDiffText(t, dir)
	require.Contains(t, raw, "bWFkZS11cC1rZXktbGluZQ")
	for _, bytes := range []string{"0", "120"} {
		bin := t.TempDir()
		script := `#!/bin/sh
case "$*" in *cat-file*) ;; *) exec "` + git + `" "$@";; esac
while read -r id; do
	echo "$id blob ` + bytes + `"
	case "$*" in *--batch-check*) ;; *) "` + git + `" -C "` + dir + `" cat-file blob "$id" | head -c ` + bytes + `; echo;; esac
done
`
		require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755))
		t.Run(bytes, func(t *testing.T) {
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			red := (&Server{}).redactDiff(t.Context(), dir, raw)
			require.NotContains(t, red, "bWFkZS11cC1rZXktbGluZQ")
			require.Contains(t, red, "+«redacted»\n", "the withheld lines are marked")
			require.Equal(t, strings.Count(raw, "\n"), strings.Count(red, "\n"))
		})
	}
}

// TestReviewPackWithholdsInCallerSource: the pack also shows the source of
// callers, which is not in the diff.
func TestReviewPackWithholdsInCallerSource(t *testing.T) {
	dir := initReviewDiffGitRepo(t, map[string]string{
		"a.go": "package a\n\nfunc A() int {\n\treturn 1\n}\n",
		"b.go": "package a\n\nfunc B() int {\n\t_ = \"" + diffTestToken + "\"\n\treturn A()\n}\n",
	})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n\nfunc A() int {\n\treturn 2\n}\n"), 0o644))
	pack := callReviewPack(t, indexedSiblingServer(t, dir), map[string]any{"scope": "unstaged", "include_pack": true, "format": "json"})
	text := pack.Content[0].(mcp.TextContent).Text
	require.Contains(t, text, `_ = \"«redacted»\"\n\treturn A()`)
	require.NotContains(t, text, diffTestToken)
}

// TestReviewFindingWithholdsMatchedSource: the message of a rule finding is the
// source it matched.
func TestReviewFindingWithholdsMatchedSource(t *testing.T) {
	const code = "package a\n\nfunc F(err error) error {\n\tif err == nil {\n\t\t// %s\n\t\treturn err\n\t}\n\treturn nil\n}\n"
	dir := initReviewDiffGitRepo(t, map[string]string{"a.go": "package a\n"})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.go"), fmt.Appendf(nil, code, strings.Repeat("-", 150)+" "+diffTestToken), 0o644))
	pack := callReviewPack(t, indexedSiblingServer(t, dir), map[string]any{"scope": "unstaged", "include_pack": true, "format": "json"})
	text := pack.Content[0].(mcp.TextContent).Text
	require.Contains(t, text, `"rule":"go-inverted-err-check"`)
	require.NotContains(t, text, diffTestToken[:8], "the match text is cut within the token")
}

// TestReviewPatchMatchesSymbolsOnOriginalLines: withheld lines do not stop a
// patch from being matched with the indexed file, and pages together hold the
// same text as one answer.
func TestReviewPatchMatchesSymbolsOnOriginalLines(t *testing.T) {
	source := "package a\n\nfunc A() string {\n\treturn \"" + diffTestToken + "\"\n}\n"
	dir := initReviewDiffGitRepo(t, map[string]string{"a.go": source, ".env": "PORT=1\n"})
	srv := indexedSiblingServer(t, dir)
	call := func(args map[string]any) patchPage {
		var req mcp.CallToolRequest
		req.Params.Name, req.Params.Arguments = "review_patch", args
		res, err := srv.handleReviewPatch(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, "%v", res.Content)
		var page patchPage
		require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcp.TextContent).Text), &page))
		return page
	}
	page := call(map[string]any{"format": "json", "include_symbols": true,
		"diff": "--- /dev/null\n+++ b/a.go\n@@ -0,0 +1,5 @@\n+" + strings.ReplaceAll(strings.TrimSuffix(source, "\n"), "\n", "\n+") + "\n"})
	require.Equal(t, "complete", page.Graph.Status, page.Graph.Reasons)
	require.Contains(t, page.Patch.Files[0].Hunks[0].Symbols, "a.go::A")
	require.Contains(t, page.Patch.Files[0].Hunks[0].Diff, "+\treturn \"«redacted»\"\n")

	for i := range 70 {
		name := filepath.Join(dir, fmt.Sprintf("n%02d.env", i))
		require.NoError(t, os.WriteFile(name, fmt.Appendf(nil, "PORT=%d\nDB_PASSWORD=made-up-%d\n", i, i), 0o644))
	}
	runGitT(t, dir, "add", ".")
	text := func(args map[string]any) (all string) {
		args["scope"], args["format"] = "staged", "json"
		for {
			page := call(args)
			for _, f := range page.Patch.Files {
				for _, h := range f.Hunks {
					all += h.Diff
				}
			}
			if page.NextCursor == "" {
				return all
			}
			args["cursor"] = page.NextCursor
		}
	}
	whole := text(map[string]any{})
	require.Equal(t, 70, strings.Count(whole, "+DB_PASSWORD=«redacted»\n"))
	require.NotContains(t, whole, "made-up")
	require.Equal(t, whole, text(map[string]any{"max_bytes": 1500}))
}

// TestEditPreviewsWithholdConfigSecrets: a dry run shows the changed lines, and
// withholds what read_file withholds. The edit itself writes every byte.
func TestEditPreviewsWithholdConfigSecrets(t *testing.T) {
	const env = "PORT=1\nDB_PASSWORD=made-up-1\nOTHER=1\n"
	yaml := "passwords:\n  - made-up-1\n  - made-up-2\n  - made-up-3\n  - made-up-4\nport: 1\n"
	source := "package a\n\nfunc A() string {\n\t// " + diffTestToken + "\n\treturn \"x\"\n}\n"
	dir := initReviewDiffGitRepo(t, map[string]string{".env": env, "c.yaml": yaml, "a.go": source})
	srv := indexedSiblingServer(t, dir)
	for name, tc := range map[string]struct {
		handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)
		file    string
		args    map[string]any
		want    []string
	}{
		"edit_file": {srv.handleEditFile, ".env", map[string]any{"path": ".env", "old_string": "OTHER=1", "new_string": "OTHER=2"},
			[]string{" PORT=1\n DB_PASSWORD=«redacted»\n-OTHER=1\n+OTHER=2\n"}},
		"edit_file below a list": {srv.handleEditFile, "c.yaml", map[string]any{"path": "c.yaml", "old_string": "port: 1", "new_string": "port: 2"},
			[]string{"   - «redacted»\n-port: 1\n+port: 2\n"}},
		"edit_file a value": {srv.handleEditFile, ".env", map[string]any{"path": ".env", "old_string": "made-up-1", "new_string": "made-up-2"},
			[]string{"-DB_PASSWORD=«redacted»\n+DB_PASSWORD=«redacted»\n"}},
		"write_file": {srv.handleWriteFile, ".env", map[string]any{"path": ".env", "content": "PORT=2\nAPI_TOKEN=made-up-9\n"},
			[]string{"-DB_PASSWORD=«redacted»\n", "+PORT=2\n", "+API_TOKEN=«redacted»\n"}},
		"write_file new": {srv.handleWriteFile, "new.env", map[string]any{"path": "new.env", "content": "PORT=2\nAPI_TOKEN=made-up-9\n"},
			[]string{"+PORT=2\n+API_TOKEN=«redacted»\n"}},
		"edit_symbol": {srv.handleEditSymbol, "a.go", map[string]any{"id": "a.go::A", "old_source": `return "x"`, "new_source": `return "y"`},
			[]string{" \t// «redacted»\n-\treturn \"x\"\n+\treturn \"y\"\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			tc.args["dry_run"] = true
			resp := callEditHandlerJSON(t, tc.handler, tc.args)
			diff, _ := resp["diff"].(string)
			for _, want := range tc.want {
				require.Contains(t, diff, want)
			}
			require.NotRegexp(t, "made-up|"+diffTestToken, fmt.Sprint(resp))
			require.Contains(t, fmt.Sprint(resp["omissions"]), "secrets_withheld")
		})
	}
	callEditHandlerJSON(t, srv.handleEditFile, map[string]any{"path": ".env", "old_string": "OTHER=1", "new_string": "OTHER=2"})
	written, err := os.ReadFile(filepath.Join(dir, ".env"))
	require.NoError(t, err)
	require.Equal(t, strings.Replace(env, "OTHER=1", "OTHER=2", 1), string(written))
}

// TestOtherEditPreviewsWithholdSecrets: so do the previews that show lines
// without a diff.
func TestOtherEditPreviewsWithholdSecrets(t *testing.T) {
	source := "package a\n\nfunc Sign() string { return \"" + diffTestToken + "\" }\n\nfunc A() string { return Sign() + \"" + diffTestToken + "\" }\n"
	dir := initReviewDiffGitRepo(t, map[string]string{"a.go": source, "d.py": "import a\n\n@a.b\ndef f():\n    return \"" + diffTestToken + "\"\n"})
	srv := indexedSiblingServer(t, dir)
	for name, tc := range map[string]struct {
		handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)
		args    map[string]any
		want    string
	}{
		"rename_symbol": {srv.handleRenameSymbol, map[string]any{"id": "a.go::Sign", "new_name": "Seal"}, `func A() string { return Seal() + "«redacted»" }`},
		"safe_delete":   {srv.handleSafeDeleteSymbol, map[string]any{"id": "a.go::A"}, `func A() string { return Sign() + "«redacted»" }`},
		"decorated":     {srv.handleSafeDeleteSymbol, map[string]any{"id": "d.py::f"}, `return "«redacted»"`}, // refused later, with a preview
		"scaffold":      {srv.handleScaffold, map[string]any{"id": "a.go::A", "new_name": "B"}, `func B() string { return Sign() + "«redacted»" }`},
	} {
		t.Run(name, func(t *testing.T) {
			tc.args["dry_run"] = true
			text := fmt.Sprint(callEditHandlerJSON(t, tc.handler, tc.args))
			require.Contains(t, text, tc.want)
			require.NotContains(t, text, diffTestToken)
		})
	}
	callEditHandlerJSON(t, srv.handleRenameSymbol, map[string]any{"id": "a.go::Sign", "new_name": "Seal"})
	written, err := os.ReadFile(filepath.Join(dir, "a.go"))
	require.NoError(t, err)
	require.Equal(t, strings.ReplaceAll(source, "Sign()", "Seal()"), string(written))
}

// TestRenamedKeyKeepsValueWithheld: a value stays withheld when its key gets a
// name that does not call it a credential, in the preview and after the edit.
func TestRenamedKeyKeepsValueWithheld(t *testing.T) {
	files := map[string]string{
		"c.yaml": "name: demo\npassword: made-up-1\n", "c.jsonc": "{\n  // note\n  \"password\": \"made-up-2\"\n}\n",
		"secret.yaml": "apiVersion: v1\nkind: Secret\nmetadata:\n  name: s\nstringData:\n  one: made-up-3\n",
	}
	for _, dryRun := range []bool{true, false} {
		for file, line := range map[string]int{"c.yaml": 2, "c.jsonc": 3, "secret.yaml": 6} {
			for _, tool := range []string{"rename_symbol", "scaffold"} {
				t.Run(fmt.Sprint(tool, " ", file, " ", dryRun), func(t *testing.T) {
					dir := initReviewDiffGitRepo(t, files)
					srv := indexedSiblingServer(t, dir)
					id := ""
					for _, n := range srv.graph.GetFileNodes(file) {
						if n.StartLine == line {
							id = n.ID
						}
					}
					require.NotEmpty(t, id)
					handler := srv.handleRenameSymbol
					if tool == "scaffold" {
						handler = srv.handleScaffold
					}
					text := fmt.Sprint(callEditHandlerJSON(t, handler, map[string]any{"id": id, "new_name": "other", "dry_run": dryRun}))
					require.Contains(t, text, "«redacted»")
					require.Contains(t, text, "other")
					require.NotContains(t, text, "made-up")
					if !dryRun {
						written, err := os.ReadFile(filepath.Join(dir, file))
						require.NoError(t, err)
						require.Contains(t, string(written), "other")
						require.Contains(t, string(written), "made-up")
					}
				})
			}
		}
	}
}

// TestSafeDeleteWithholdsInCallerPatches: the lines of callers are shown with
// their values withheld, and the delete still finds and removes them.
func TestSafeDeleteWithholdsInCallerPatches(t *testing.T) {
	source := "package a\n\nfunc Log(s string) {}\n\nfunc Use() {\n\tLog(\"" + diffTestToken + "\")\n}\n"
	dir := initReviewDiffGitRepo(t, map[string]string{"a.go": source,
		"c.ts": "function note(s: string) {}\n\nfunction use(x: boolean) {\n  if (x)\n    note(\"" + diffTestToken + "\");\n  else use(true);\n}\n"})
	srv := indexedSiblingServer(t, dir)
	for _, tc := range []struct {
		id, key, want string
		dryRun        bool
	}{
		{"a.go::Log", "caller_patches", `Log("«redacted»")`, true},
		{"a.go::Log", "patches_applied", `Log("«redacted»")`, false},
		{"c.ts::note", "patches_failed", `note("«redacted»")`, false}, // the else would stand alone
	} {
		resp := callEditHandlerJSON(t, srv.handleSafeDeleteSymbol, map[string]any{"id": tc.id, "propagate": true, "dry_run": tc.dryRun})
		require.Contains(t, fmt.Sprint(resp[tc.key]), tc.want, "%v", resp)
		require.NotContains(t, fmt.Sprint(resp), diffTestToken)
	}
	written, err := os.ReadFile(filepath.Join(dir, "a.go"))
	require.NoError(t, err)
	require.NotContains(t, string(written), "Log(")
}

// TestPreviewDiffWithholdsWhatEitherVersionWithholds: a line that stays is
// withheld as in both versions, also when each withholds another part of it.
func TestPreviewDiffWithholdsWhatEitherVersionWithholds(t *testing.T) {
	line := "  - " + diffTestToken + " made-up\n"
	for _, keys := range [][2]string{{"names", "passwords"}, {"passwords", "names"}} {
		preview := map[string]any{}
		(&Server{}).previewDiff(preview, "c.yaml", keys[0]+":\n"+line, keys[1]+":\n"+line)
		require.Contains(t, preview["diff"], "+"+keys[1]+":\n")
		require.NotRegexp(t, "made-up|"+diffTestToken, preview["diff"])
	}
}

// TestEditPreviewKeepsOrdinaryDiff: a preview without such values is the plain
// diff.
func TestEditPreviewKeepsOrdinaryDiff(t *testing.T) {
	for _, tc := range [][2]string{
		{"", "-- a\n++ b\n"}, {"-- a\n++ b\n@@ -1 +1 @@\n", "++ b\n"}, {"a\r\nb\r\n", "a\r\nc\r\n"}, {"caf\xe9", "caf\xe9\n"}, {"port: 1\n", "port: 2\n\n\n"},
	} {
		for _, name := range []string{"a.go", "a.yaml", "a:b.env"} {
			preview := map[string]any{}
			(&Server{}).previewDiff(preview, name, tc[0], tc[1])
			require.Equal(t, map[string]any{"diff": unifiedDiff(name, tc[0], tc[1])}, preview)
		}
	}
}

// TestCritiqueReviewPromptWithholdsSecrets: the model gets the diff as the
// other tools serve it.
func TestCritiqueReviewPromptWithholdsSecrets(t *testing.T) {
	dir := initReviewDiffGitRepo(t, map[string]string{".env": "PORT=1\nDB_PASSWORD=made-up-1\n"})
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("PORT=2\nDB_PASSWORD=made-up-2\n"), 0o644))
	srv := indexedSiblingServer(t, dir)
	prompt := ""
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, text string, _ int) (string, error) {
			prompt = text
			return "[]", nil
		}
	}
	raw := gitDiffText(t, dir)
	runGitT(t, dir, "config", "color.diff", "always")
	const whole, lines = "+PORT=2\n+DB_PASSWORD=«redacted»", "+«redacted»\n+«redacted»"
	for name, tc := range map[string]struct{ diff, want string }{
		"changeset, colored":  {"", whole},
		"pasted":              {raw, whole},
		"pasted, bad range":   {strings.Replace(raw, "@@ -1,2", "@@ -1,x", 1), lines},
		"pasted, no range":    {strings.Replace(raw, "@@ -1,2 +1,2 @@\n", "", 1), lines},
		"pasted, only in git": {regexp.MustCompile(`(?m)^(---|\+\+\+) .*\n`).ReplaceAllString(raw, ""), whole},
	} {
		prompt = ""
		args := map[string]any{"findings": critiqueFindingsJSON, "scope": "unstaged"}
		if tc.diff != "" {
			args["diff"] = tc.diff
		}
		callToolByName(t, srv, t.Context(), "critique_review", args)
		require.Contains(t, prompt, tc.want, name)
		require.NotContains(t, prompt, "made-up", name)
	}
}
