//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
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

func TestIndividualFileGrantRegisteredWorktree(t *testing.T) {
	primary := filepath.Join(t.TempDir(), "sample")
	gitInitWorktreeRepo(t, primary)
	checkout := filepath.Join(t.TempDir(), "sample")
	gitInit(t, primary, "worktree", "add", "-q", "-b", "task", checkout)
	require.NoError(t, os.WriteFile(filepath.Join(checkout, ".gortex.yaml"), []byte("workspace: task-ws\n"), 0600))
	server, owners := newWorktreeMCPServer(t, config.RepoEntry{Path: primary}, config.RepoEntry{Path: checkout})
	require.Equal(t, "sample@task-ws", owners.RepoForFile(checkout))
	path := filepath.Join(t.TempDir(), "task-notes.md")
	require.NoError(t, os.WriteFile(path, []byte("task note marker"), 0600))
	grant, err := config.InspectFileGrant(path)
	require.NoError(t, err)
	// Stay on the fixture's volume so filepath.Rel succeeds on Windows when the
	// checkout and %TEMP% live on different drives.
	t.Chdir(t.TempDir())
	cwd, err := os.Getwd()
	require.NoError(t, err)
	relative, err := filepath.Rel(cwd, checkout)
	require.NoError(t, err)
	require.False(t, filepath.IsAbs(relative))
	server.configManager.Global().ReplaceRepos([]config.RepoEntry{{Path: primary}, {Path: relative, FileGrants: []config.FileGrant{grant}}})
	checkFileGrantSurfaces(t, server, WithSessionCWD(t.Context(), checkout), path, "task note marker", true)
	checkFileGrantSurfaces(t, server, WithSessionCWD(t.Context(), primary), path, "task note marker", false)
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
	require.NoError(t, server.scopes.put(SavedScope{Name: "owning-repo", Repos: []string{"target"}}))
	ctx := WithSessionCWD(t.Context(), repo)
	for _, filter := range []struct {
		key, value string
		allowed    bool
	}{{"scope", "repo-subtree", false}, {"scope", " repo-subtree ", false}, {"repo", "other", false}, {"scope", " owning-repo ", true}} {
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
				require.Equal(t, filter.allowed, !res.IsError, "%s %s", name, filter.value)
			} else {
				require.Equal(t, filter.allowed, decodeFileOpsResult(t, res)["count"].(float64) > 0, "%s %s", name, filter.value)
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

func TestIndividualFileGrantUnstableSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "note.md")
	require.NoError(t, os.WriteFile(path, []byte("marker before"), 0600))
	grant, err := config.InspectFileGrant(path)
	require.NoError(t, err)
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	_, _, _, err = readPhysicalEvidenceDescriptor(f, func() {
		require.NoError(t, os.WriteFile(path, []byte("marker after"), 0600))
	}, 100, nil)
	require.ErrorIs(t, err, errPhysicalFileMoved)
	file := scopedFileGrant{FileGrant: grant}
	require.False(t, file.revokedAfterReadError(err), "an in-place edit must return the verification error")
	raw, _, err := file.read(100)
	require.NoError(t, err)
	require.Equal(t, "marker after", string(raw))
}

func TestIndividualFileGrantRepeatedPaths(t *testing.T) {
	server, _ := newExploreSourceLiteralMultiRepoTestServer(t)
	path := filepath.Join(t.TempDir(), "shared-note.md")
	require.NoError(t, os.WriteFile(path, []byte("shared note marker"), 0600))
	grant, err := config.InspectFileGrant(path)
	require.NoError(t, err)
	var repos []config.RepoEntry
	for _, prefix := range []string{"target", "other"} {
		root, ok := server.multiIndexer.RepoRoot(prefix)
		require.True(t, ok)
		repos = append(repos, config.RepoEntry{Name: prefix, Path: root, Workspace: "workspace", Project: "project", FileGrants: []config.FileGrant{grant, grant}})
	}
	server.configManager.Global().ReplaceRepos(repos)
	ctx := WithSessionCWD(t.Context(), repos[0].Path)
	for _, args := range []map[string]any{
		{"query": "shared note marker", "workspace": "workspace"},
		{"query": "shared note marker", "repo": "other"},
	} {
		result, err := server.handleSearchText(ctx, makeReq("search_text", args))
		require.NoError(t, err)
		require.False(t, result.IsError, toolResultText(result))
		require.Equal(t, []string{filepath.ToSlash(path)}, searchTextMatchPaths(t, result))
	}
}

func TestIndividualFileGrantOriginalFilename(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("a literal backslash is only a filename character on Unix")
	}
	server, repo := setupTestServer(t)
	path := filepath.Join(t.TempDir(), `team\notes.md`)
	require.NoError(t, os.WriteFile(path, []byte("notes marker"), 0600))
	grant, err := config.InspectFileGrant(path)
	require.NoError(t, err)
	configureTestFileGrants(t, server, repo, "notes", []config.FileGrant{grant})
	checkFileGrantSurfaces(t, server, t.Context(), path, "notes marker", true)
}

func TestIndividualFileGrantPreservesRepositoryOverlay(t *testing.T) {
	server, repo := setupTestServer(t)
	path := filepath.Join(repo, "main.go")
	grant, err := config.InspectFileGrant(path)
	require.NoError(t, err)
	configureTestFileGrants(t, server, repo, "notes", []config.FileGrant{grant})
	view := &requestView{rider: graphview.NewViewRider(graphview.Selector{Kind: graphview.SelectorAuto}), selectedAutomatically: true, sourceScope: "text", viewRoot: repo}
	for _, deleted := range []bool{false, true} {
		editor := "package editor\n// unsaved marker\n"
		ctx := withOverlayRequestSnapshot(withRequestView(t.Context(), view), &overlayRequestSnapshot{canonical: true, files: []daemon.OverlayFile{{Path: path, Content: editor, Deleted: deleted}}})
		res, err := server.handleReadFile(ctx, makeReq("read_file", map[string]any{"path": path}))
		require.NoError(t, err)
		require.Equal(t, deleted, res.IsError, toolResultText(res))
		if !deleted {
			require.Equal(t, editor, decodeFileOpsResult(t, res)["content"])
		}
		for _, term := range []string{"package main", "unsaved marker"} {
			res, err := server.handleSearchText(ctx, newSearchTextRequest(term))
			require.NoError(t, err)
			require.False(t, res.IsError, toolResultText(res))
			paths := searchTextMatchPaths(t, res)
			if !deleted && term == "unsaved marker" {
				require.Equal(t, []string{"main.go"}, paths)
			} else {
				require.Empty(t, paths)
			}
		}
	}
}

func TestIndividualFileGrantInspectionFailure(t *testing.T) {
	server, repo := setupTestServer(t)
	path := filepath.Join(t.TempDir(), "unreadable.md")
	require.NoError(t, os.WriteFile(path, []byte("note marker"), 0600))
	grant, err := config.InspectFileGrant(path)
	require.NoError(t, err)
	configureTestFileGrants(t, server, repo, "notes", []config.FileGrant{grant})
	require.NoError(t, os.Chmod(path, 0))
	t.Cleanup(func() { _ = os.Chmod(path, 0600) })
	if _, err := config.InspectFileGrant(path); !errors.Is(err, os.ErrPermission) {
		t.Skip("fixture requires an account that enforces Unix mode bits")
	}
	view := &requestView{rider: graphview.NewViewRider(graphview.Selector{Kind: graphview.SelectorAuto}), selectedAutomatically: true, sourceScope: "text", viewRoot: repo}
	for _, ctx := range []context.Context{t.Context(), withRequestView(t.Context(), view)} {
		res, err := server.handleSearchText(ctx, newSearchTextRequest("note marker"))
		require.NoError(t, err)
		require.True(t, res.IsError, toolResultText(res))
		res, err = server.handleSearchText(ctx, makeReq("search_text", map[string]any{"query": "note marker", "path": "main.go"}))
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
	}
}

func TestIndividualFileGrantAliasUsesTargetOverlay(t *testing.T) {
	server, repo := setupTestServer(t)
	target := filepath.Join(repo, "main.go")
	alias := filepath.Join(t.TempDir(), "external-note.md")
	if err := os.Symlink(target, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	grant, err := config.InspectFileGrant(alias)
	require.NoError(t, err)
	parentAlias := filepath.Join(t.TempDir(), "external-repo")
	if err := os.Symlink(repo, parentAlias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	parentPath := filepath.Join(parentAlias, filepath.Base(target))
	parentGrant, err := config.InspectFileGrant(parentPath)
	require.NoError(t, err)
	configureTestFileGrants(t, server, repo, "notes", []config.FileGrant{grant, parentGrant})
	view := &requestView{rider: graphview.NewViewRider(graphview.Selector{Kind: graphview.SelectorAuto}), selectedAutomatically: true, sourceScope: "text", viewRoot: repo}
	for _, deleted := range []bool{false, true} {
		editor := "package editor\n// unsaved marker\n"
		ctx := withOverlayRequestSnapshot(withRequestView(t.Context(), view), &overlayRequestSnapshot{canonical: true, files: []daemon.OverlayFile{{Path: target, Content: editor, Deleted: deleted}}})
		for _, path := range []string{alias, parentPath} {
			found, err := server.handleFindFiles(ctx, makeReq("find_files", map[string]any{"query": filepath.Base(path)}))
			require.NoError(t, err)
			require.False(t, found.IsError, toolResultText(found))
			readPath := path
			var discovered bool
			for _, hit := range decodeFindFiles(t, found).Files {
				if hit.Path == filepath.ToSlash(path) {
					discovered = true
					readPath = hit.Path
				}
			}
			require.Equal(t, !deleted, discovered)
			res, err := server.handleReadFile(ctx, makeReq("read_file", map[string]any{"path": readPath, "physical_evidence": true}))
			require.NoError(t, err)
			require.Equal(t, deleted, res.IsError, toolResultText(res))
			if !deleted {
				body := decodeFileOpsResult(t, res)
				require.Equal(t, filepath.ToSlash(path), body["path"])
				require.Equal(t, editor, body["content"])
				require.Equal(t, "overlay", body["content_source"])
				require.Equal(t, "disk", body["hash_source"])
			}
		}
		for _, term := range []string{"package main", "unsaved marker"} {
			res, err := server.handleSearchText(ctx, newSearchTextRequest(term))
			require.NoError(t, err)
			require.False(t, res.IsError, toolResultText(res))
			if !deleted && term == "unsaved marker" {
				require.ElementsMatch(t, []string{"main.go", filepath.ToSlash(alias), filepath.ToSlash(parentPath)}, searchTextMatchPaths(t, res))
			} else {
				require.Empty(t, searchTextMatchPaths(t, res))
			}
		}
	}
}

func TestIndividualFileGrantSearchBudget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sizes  []int64
		query  string
		source bool
	}{
		{"oversized grant", []int64{64<<20 + 1}, "absent", true},
		{"oversized grant after a full page", []int64{64<<20 + 1}, "package", true},
		{"grants and checkout share bytes", []int64{64 << 20, 64 << 20}, "absent", true},
		{"indexed search includes grants", []int64{64<<20 + 1}, "absent", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, repo := setupTestServer(t)
			dir := t.TempDir()
			var grants []config.FileGrant
			for i, size := range tc.sizes {
				path := filepath.Join(dir, fmt.Sprintf("note-%d.md", i))
				require.NoError(t, os.WriteFile(path, nil, 0600))
				require.NoError(t, os.Truncate(path, size))
				grant, err := config.InspectFileGrant(path)
				require.NoError(t, err)
				grants = append(grants, grant)
			}
			configureTestFileGrants(t, server, repo, "notes", grants)
			ctx := t.Context()
			if tc.source {
				ctx = withRequestView(ctx, &requestView{
					rider:                 graphview.NewViewRider(graphview.Selector{Kind: graphview.SelectorAuto}),
					selectedAutomatically: true, sourceScope: "text", viewRoot: repo,
				})
			}
			req := makeReq("search_text", map[string]any{"query": tc.query, "limit": 1})
			result, err := server.handleSearchText(ctx, req)
			require.NoError(t, err)
			require.True(t, result.IsError, toolResultText(result))
			require.Contains(t, toolResultText(result), indexer.ErrSourceSearchBudget.Error())
		})
	}
}

func TestIndividualFileGrantSourceEvidenceExcludesGrants(t *testing.T) {
	server, repo := setupTestServer(t)
	path := filepath.Join(t.TempDir(), "note.md")
	require.NoError(t, os.WriteFile(path, []byte("granted evidence marker\n"), 0600))
	grant, err := config.InspectFileGrant(path)
	require.NoError(t, err)
	configureTestFileGrants(t, server, repo, "notes", []config.FileGrant{grant})
	ctx := withRequestView(t.Context(), &requestView{
		rider:                 graphview.NewViewRider(graphview.Selector{Kind: graphview.SelectorAuto}),
		selectedAutomatically: true, sourceScope: "text", viewRoot: repo,
	})
	result, err := server.handleSearchText(ctx, makeReq("search_text", map[string]any{"query": "granted evidence marker"}))
	require.NoError(t, err)
	require.False(t, result.IsError, toolResultText(result))
	got := decodeFileOpsResult(t, result)
	require.Equal(t, float64(1), got["count"], "%v", got)
	checkout, ok := got["source_evidence"].(map[string]any)
	require.True(t, ok, "%v", got)
	require.NotContains(t, checkout, "grant_evidence")
	scanned, ok := checkout["files_scanned"].(float64)
	require.True(t, ok, "%v", checkout)
	require.Equal(t, map[string]any{"verified_per_file": true, "snapshot": false, "files_scanned": float64(1)}, got["grant_evidence"])

	result, err = server.handleSearchText(ctx, makeReq("search_text", map[string]any{"query": "package main", "limit": 1}))
	require.NoError(t, err)
	require.False(t, result.IsError, toolResultText(result))
	got = decodeFileOpsResult(t, result)
	require.Equal(t, "limit_reached", got["source_evidence"].(map[string]any)["coverage"])
	require.Equal(t, float64(0), got["grant_evidence"].(map[string]any)["files_scanned"], "grant verification after a full checkout page is not a search")

	configureTestFileGrants(t, server, repo, "notes", nil)
	result, err = server.handleSearchText(ctx, makeReq("search_text", map[string]any{"query": "granted evidence marker"}))
	require.NoError(t, err)
	require.False(t, result.IsError, toolResultText(result))
	got = decodeFileOpsResult(t, result)
	require.NotContains(t, got, "grant_evidence")
	require.Equal(t, scanned, got["source_evidence"].(map[string]any)["files_scanned"], "the checkout claim counts only checkout files")
}

func TestIndividualFileGrantEmptyTextCoverage(t *testing.T) {
	server, repo := setupTestServer(t)
	dir := t.TempDir()
	var grants []config.FileGrant
	for name, body := range map[string]string{"empty.md": "", "binary.md": "a\x00b"} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		grant, err := config.InspectFileGrant(path)
		require.NoError(t, err)
		grants = append(grants, grant)
	}
	configureTestFileGrants(t, server, repo, "notes", grants)
	ctx := withRequestView(t.Context(), &requestView{
		rider:                 graphview.NewViewRider(graphview.Selector{Kind: graphview.SelectorAuto}),
		selectedAutomatically: true, sourceScope: "text", viewRoot: repo,
	})
	res, err := server.handleSearchText(ctx, makeReq("search_text", map[string]any{"query": "^$", "regexp": true, "path": filepath.ToSlash(dir)}))
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	got := decodeFileOpsResult(t, res)
	require.Empty(t, got["matches"])
	require.Equal(t, float64(1), got["grant_evidence"].(map[string]any)["files_scanned"])
	require.Equal(t, float64(0), got["source_evidence"].(map[string]any)["files_scanned"])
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
			require.Equal(t, filepath.ToSlash(alias), decodeFileOpsResult(t, read)["path"])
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
