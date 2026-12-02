package mcp

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graphview"
)

func configureTestFileGrants(t *testing.T, server *Server, repo, prefix string, grants []config.FileGrant) func([]config.FileGrant) {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	write := func(grants []config.FileGrant) {
		t.Helper()
		body, err := yaml.Marshal(map[string]any{"repos": []config.RepoEntry{{
			Name: prefix, Path: repo, FileGrants: grants,
		}}})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(configPath, body, 0600))
	}
	write(grants)
	manager, err := config.NewConfigManager(configPath)
	require.NoError(t, err)
	server.configManager = manager
	return func(grants []config.FileGrant) {
		write(grants)
		require.NoError(t, manager.Reload())
	}
}

func checkFileGrantSurfaces(t *testing.T, server *Server, ctx context.Context, path, phrase string, visible bool) {
	t.Helper()
	run := func(name string, args map[string]any) *mcp.CallToolResult {
		res, err := findAndCallHandler(server, name, ctx, makeReq(name, args))
		require.NoError(t, err)
		return res
	}
	read := run("read_file", map[string]any{"path": path})
	require.Equal(t, visible, !read.IsError, "%s", toolResultText(read))
	if visible {
		require.Contains(t, decodeFileOpsResult(t, read)["content"], phrase)
	}
	found := run("find_files", map[string]any{"query": filepath.Base(path)})
	require.False(t, found.IsError, "%s", toolResultText(found))
	files := decodeFindFiles(t, found)
	if visible {
		require.Len(t, files.Files, 1)
		require.Equal(t, filepath.ToSlash(path), files.Files[0].Path)
		require.False(t, run("read_file", map[string]any{"path": files.Files[0].Path}).IsError)
	} else {
		require.Zero(t, files.Count)
	}
	matches := run("search_text", map[string]any{"query": phrase})
	require.False(t, matches.IsError, "%s", toolResultText(matches))
	got := decodeFileOpsResult(t, matches)
	require.Equal(t, visible, got["count"].(float64) > 0, "%v", got)
}

func TestIndividualFileGrant(t *testing.T) {
	server, repo := setupTestServer(t)
	dir := t.TempDir()
	path, sibling := filepath.Join(dir, "selected-note.md"), filepath.Join(dir, "adjacent-note.md")
	require.NoError(t, os.WriteFile(path, []byte("selected phrase\n"), 0600))
	require.NoError(t, os.WriteFile(sibling, []byte("adjacent phrase\n"), 0600))
	grant, err := config.InspectFileGrant(path)
	require.NoError(t, err)
	reload := configureTestFileGrants(t, server, repo, "notes", []config.FileGrant{grant})
	ctx := t.Context()
	checkFileGrantSurfaces(t, server, ctx, path, "selected phrase", true)
	checkFileGrantSurfaces(t, server, ctx, sibling, "adjacent phrase", false)
	require.True(t, callTool(t, server, "write_file", map[string]any{"path": path, "content": "denied"}).IsError)
	require.True(t, callTool(t, server, "edit_file", map[string]any{"path": path, "old_string": "selected", "new_string": "denied"}).IsError)
	require.NoError(t, os.WriteFile(path, []byte("updated marker phrase\n"), 0600))
	checkFileGrantSurfaces(t, server, ctx, path, "updated marker phrase", true)
	matched := callTool(t, server, "search_text", map[string]any{"query": "updated.*phrase", "regexp": true})
	require.Equal(t, float64(1), decodeFileOpsResult(t, matched)["count"])
	reload(nil)
	checkFileGrantSurfaces(t, server, ctx, path, "updated marker phrase", false)
	reload([]config.FileGrant{grant})
	replacement := filepath.Join(dir, "replacement")
	require.NoError(t, os.WriteFile(replacement, []byte("replacement marker phrase\n"), 0600))
	require.NoError(t, os.Rename(path, filepath.Join(dir, "moved-note.md")))
	require.NoError(t, os.Rename(replacement, path))
	checkFileGrantSurfaces(t, server, ctx, path, "replacement marker phrase", false)
	checkFileGrantSurfaces(t, server, ctx, filepath.Join(dir, "moved-note.md"), "updated marker phrase", false)
}

func TestIndividualFileGrantSymlinkAndView(t *testing.T) {
	server, repo := setupTestServer(t)
	dir := t.TempDir()
	alias, first, second := filepath.Join(dir, "selected.md"), filepath.Join(dir, "first.md"), filepath.Join(dir, "second.md")
	require.NoError(t, os.WriteFile(first, []byte("first marker phrase"), 0600))
	require.NoError(t, os.WriteFile(second, []byte("second marker phrase"), 0600))
	if err := os.Symlink(first, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	grant, err := config.InspectFileGrant(alias)
	require.NoError(t, err)
	configureTestFileGrants(t, server, repo, "notes", []config.FileGrant{grant})
	checkFileGrantSurfaces(t, server, t.Context(), alias, "first marker phrase", true)
	require.True(t, callTool(t, server, "read_file", map[string]any{"path": first}).IsError)
	for _, kind := range []graphview.SelectorKind{graphview.SelectorWorktree, graphview.SelectorGitRef, graphview.SelectorCommit, graphview.SelectorBase} {
		ctx := withRequestView(t.Context(), &requestView{rider: graphview.NewViewRider(graphview.Selector{Kind: kind})})
		checkFileGrantSurfaces(t, server, ctx, alias, "first marker phrase", false)
	}
	require.NoError(t, os.Remove(alias))
	require.NoError(t, os.Symlink(second, alias))
	checkFileGrantSurfaces(t, server, t.Context(), alias, "second marker phrase", false)
}

func TestIndividualFileGrantSessionScope(t *testing.T) {
	server, _ := newExploreSourceLiteralMultiRepoTestServer(t)
	repo, ok := server.multiIndexer.RepoRoot("target")
	require.True(t, ok)
	path := filepath.Join(t.TempDir(), "scope-granted.md")
	require.NoError(t, os.WriteFile(path, []byte("scoped marker phrase"), 0600))
	grant, err := config.InspectFileGrant(path)
	require.NoError(t, err)
	configureTestFileGrants(t, server, repo, "target", []config.FileGrant{grant})
	checkFileGrantSurfaces(t, server, WithSessionCWD(t.Context(), repo), path, "scoped marker phrase", true)
	checkFileGrantSurfaces(t, server, WithSessionCWD(t.Context(), t.TempDir()), path, "scoped marker phrase", false)
	checkFileGrantSurfaces(t, server, t.Context(), path, "scoped marker phrase", false)
	server.scopesOnce.Do(func() { server.scopes = &scopeStore{byName: map[string]SavedScope{}} })
	require.NoError(t, server.scopes.put(SavedScope{Name: "repo-subtree", Repos: []string{"target"}, Paths: []string{"docs"}}))
	ctx := WithSessionCWD(t.Context(), repo)
	for _, filter := range []struct{ key, value string }{{"scope", "repo-subtree"}, {"repo", "other"}} {
		for _, name := range []string{"find_files", "search_text", "read_file"} {
			args := map[string]any{filter.key: filter.value}
			switch name {
			case "read_file":
				args["path"] = path
			case "search_text":
				args["query"] = "scoped marker phrase"
			case "find_files":
				args["query"] = "scope-granted"
			}
			res, err := findAndCallHandler(server, name, ctx, makeReq(name, args))
			require.NoError(t, err)
			if name == "read_file" {
				require.True(t, res.IsError)
			} else {
				require.Zero(t, decodeFileOpsResult(t, res)["count"])
			}
		}
	}
}

func TestIndividualFileGrantTextViewsAndRedaction(t *testing.T) {
	server, repo := setupTestServer(t)
	path := filepath.Join(t.TempDir(), "note.yaml")
	source := "title: review note\npassword: |\n  SyntheticFixture1\n"
	bytes := []byte{0xff, 0xfe}
	for i := 0; i < len(source); i++ {
		bytes = append(bytes, source[i], 0)
	}
	require.NoError(t, os.WriteFile(path, bytes, 0600))
	grant, err := config.InspectFileGrant(path)
	require.NoError(t, err)
	configureTestFileGrants(t, server, repo, "notes", []config.FileGrant{grant})
	result := callTool(t, server, "read_file", map[string]any{"path": path, "offset": 3, "limit": 1})
	require.False(t, result.IsError)
	require.NotContains(t, toolResultText(result), "SyntheticFixture1")
	require.True(t, decodeFileOpsResult(t, result)["secrets_redacted"].(bool))
	for _, term := range []string{"review note", "SyntheticFixture1"} {
		found := callTool(t, server, "search_text", map[string]any{"query": term})
		require.Equal(t, term == "review note", decodeFileOpsResult(t, found)["count"].(float64) > 0)
	}
	result = callTool(t, server, "read_file", map[string]any{"path": path, "physical_evidence": true})
	require.True(t, result.IsError)
	require.True(t, callTool(t, server, "read_file", map[string]any{"path": ""}).IsError)
	result = callTool(t, server, "search_text", map[string]any{"query": "review note", "path": strings.TrimLeft(filepath.ToSlash(path), "/")})
	if filepath.Separator == '/' {
		require.Zero(t, decodeFileOpsResult(t, result)["count"])
	}
}

func TestIndividualFileGrantDescriptorIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "note.md")
	require.NoError(t, os.WriteFile(path, []byte("first"), 0600))
	grant, err := config.InspectFileGrant(path)
	require.NoError(t, err)
	require.NoError(t, os.Rename(path, path+".moved"))
	require.NoError(t, os.WriteFile(path, []byte("second"), 0600))
	raw, _, err := (scopedFileGrant{FileGrant: grant}).read(100)
	require.Error(t, err)
	require.Empty(t, raw)
}

func TestIndividualFileGrantCompactFacade(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	stack := newViewStack(t)
	path := filepath.Join(t.TempDir(), "selected-project-note.md")
	require.NoError(t, os.WriteFile(path, []byte("project note marker\n"), 0600))
	grant, err := config.InspectFileGrant(path)
	require.NoError(t, err)
	global := stack.srv.configManager.Global()
	require.True(t, global.UpdateRepoByPrefix("repo", func(entry *config.RepoEntry) {
		entry.FileGrants = []config.FileGrant{grant}
	}))
	for _, cwd := range []string{stack.repoRoot, stack.otherRoot} {
		for _, call := range []struct {
			tool, op string
			target   map[string]any
		}{
			{"read", "file", map[string]any{"file": path}},
			{"search", "files", map[string]any{"query": "selected-project-note.md"}},
			{"search", "text", map[string]any{"query": "project note marker"}},
		} {
			args := map[string]any{"operation": call.op}
			if call.tool == "read" {
				args["target"] = call.target
				args["options"] = map[string]any{"new_user_task": true}
			} else {
				args["query"] = call.target["query"]
			}
			res, err := stack.callWithView(t, cwd, call.tool, args, func(ctx context.Context) (*mcp.CallToolResult, error) {
				return stack.srv.handleFacade(ctx, call.tool, makeReq(call.tool, args))
			})
			require.NoError(t, err)
			want := cwd != stack.otherRoot
			if call.tool == "read" {
				require.Equal(t, want, !res.IsError, "%s: %s", cwd, toolResultText(res))
				if want {
					require.Equal(t, "project note marker\n", decodeFileOpsResult(t, res)["content"])
				}
			} else {
				require.False(t, res.IsError, "%s %s: %s", cwd, call.op, toolResultText(res))
				require.Equal(t, want, decodeFileOpsResult(t, res)["count"].(float64) > 0, "%s %s: %s", cwd, call.op, toolResultText(res))
			}
		}
	}
	explicit := map[string]any{"operation": "file", "target": map[string]any{"file": path}, "view": map[string]any{"kind": "worktree", "checkout_id": viewTestWorktree}}
	res, err := stack.callWithView(t, stack.worktreeRoot, "read", explicit, func(ctx context.Context) (*mcp.CallToolResult, error) {
		return stack.srv.handleFacade(ctx, "read", makeReq("read", explicit))
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
}

func TestIndividualFileGrantAutomaticWorktree(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	stack := newWorktreeSearchStack(t)
	previous := stack.dirtyGeneration(t)
	refWriteFiles(t, stack.worktree, map[string]string{"keep.go": "package repo\nfunc WorkingCopy() {}\n"})
	stack.awaitDirtyGenerationAfter(t, previous)
	path := filepath.Join(t.TempDir(), "approved-note.md")
	require.NoError(t, os.WriteFile(path, []byte("verified grant marker"), 0600))
	grant, err := config.InspectFileGrant(path)
	require.NoError(t, err)
	configureTestFileGrants(t, stack.srv, stack.primary, refTestPrefix, []config.FileGrant{grant})
	calls := []struct {
		tool string
		args map[string]any
	}{
		{"read", map[string]any{"operation": "file", "target": map[string]any{"file": path}, "options": map[string]any{"new_user_task": true}}},
		{"search", map[string]any{"operation": "files", "query": "approved-note.md"}},
		{"search", map[string]any{"operation": "text", "query": "verified grant marker"}},
	}
	ctx := WithSessionCWD(WithSessionID(t.Context(), wtSearchSession), stack.worktree)
	for _, call := range calls {
		req := makeReq(call.tool, call.args)
		handle := stack.srv.wrapToolHandler(func(hctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return stack.srv.handleFacade(hctx, call.tool, req)
		})
		res, err := handle(ctx, req)
		require.NoError(t, err)
		require.False(t, res.IsError, "%s: %s", call.args["operation"], toolResultText(res))
		got := decodeFileOpsResult(t, res)
		if call.tool == "read" {
			require.Equal(t, "verified grant marker", got["content"])
		} else {
			require.Equal(t, float64(1), got["count"], "%s: %v", call.args["operation"], got)
		}
	}
}

func TestIndividualFileGrantRedactionPolicy(t *testing.T) {
	for _, paths := range []struct{ alias, target string }{
		{"note.txt", ".pgpass"},
		{".pgpass", "note.txt"},
	} {
		t.Run(paths.alias, func(t *testing.T) {
			server, repo := setupTestServer(t)
			dir := t.TempDir()
			target, alias := filepath.Join(dir, paths.target), filepath.Join(dir, paths.alias)
			require.NoError(t, os.WriteFile(target, []byte("demo:1234:sample:reader:FixtureValueOnly\n# public entry\n"), 0600))
			if err := os.Symlink(target, alias); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
			grant, err := config.InspectFileGrant(alias)
			require.NoError(t, err)
			configureTestFileGrants(t, server, repo, "notes", []config.FileGrant{grant})
			read := callTool(t, server, "read_file", map[string]any{"path": alias})
			require.False(t, read.IsError)
			require.NotContains(t, decodeFileOpsResult(t, read)["content"], "FixtureValueOnly")
			require.Equal(t, alias, decodeFileOpsResult(t, read)["path"])
			require.True(t, callTool(t, server, "read_file", map[string]any{"path": alias, "physical_evidence": true, "offset": 2, "limit": 1}).IsError)
			for _, c := range []struct {
				term  string
				regex bool
				count float64
			}{
				{"FixtureValueOnly", false, 0}, {"reader", false, 1}, {"reader", true, 0}, {"«redacted»", false, 0}, {"reader|public", true, 1},
			} {
				result := callTool(t, server, "search_text", map[string]any{"query": c.term, "regexp": c.regex})
				require.False(t, result.IsError)
				body := decodeFileOpsResult(t, result)
				require.Equal(t, c.count, body["count"], "%s regexp=%v: %v", c.term, c.regex, body)
				require.NotContains(t, fmt.Sprint(body["matches"]), "FixtureValueOnly")
			}
		})
	}
	t.Run("both names restrict different fields", func(t *testing.T) {
		server, repo := setupTestServer(t)
		dir := t.TempDir()
		target, alias := filepath.Join(dir, ".pgpass"), filepath.Join(dir, ".htpasswd")
		require.NoError(t, os.WriteFile(target, []byte("sample:FirstFixture:sample:reader:SecondFixture\n# shared label\n"), 0600))
		if err := os.Symlink(target, alias); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		grant, err := config.InspectFileGrant(alias)
		require.NoError(t, err)
		configureTestFileGrants(t, server, repo, "notes", []config.FileGrant{grant})
		res := callTool(t, server, "read_file", map[string]any{"path": alias})
		require.False(t, res.IsError)
		content := decodeFileOpsResult(t, res)["content"].(string)
		require.NotContains(t, content, "FirstFixture")
		require.NotContains(t, content, "SecondFixture")
		require.Contains(t, content, "shared label")
	})
	t.Run("source evidence", func(t *testing.T) {
		server, repo := setupTestServer(t)
		path := filepath.Join(t.TempDir(), "fixture.go")
		fixture := "ghp_" + strings.Repeat("A", 36)
		content := "package sample\nconst example = \"" + fixture + "\"\n"
		require.NoError(t, os.WriteFile(path, []byte(content), 0600))
		grant, err := config.InspectFileGrant(path)
		require.NoError(t, err)
		configureTestFileGrants(t, server, repo, "notes", []config.FileGrant{grant})
		read := callTool(t, server, "read_file", map[string]any{"path": path, "physical_evidence": true})
		require.False(t, read.IsError, toolResultText(read))
		got := decodeFileOpsResult(t, read)
		require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(content))), got["content_sha256"])
		require.NotContains(t, got["content"], fixture)
	})
}
