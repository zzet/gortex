//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

// Keep native notifications out of these tests: the request must see changes
// even before a watcher has admitted a path or observed a new branch.
func dedicatedRelationFixture(t *testing.T) (*viewStack, *explicitTierWatcher) {
	t.Helper()
	stack := newViewStackWithRepos(t, false)
	owner := viewTestOwner()
	owner.GraphID = stack.graphID
	require.NoError(t, stack.leases.RegisterRepositoryOwner(owner))
	stack.srv.multiIndexer.SetOutputGenerationAuthority(indexer.NewOutputGenerationAuthority(stack.leases))
	stack.srv.multiIndexer.CompleteStartupRelations()
	watcher := &explicitTierWatcher{enabled: true}
	stack.srv.SetWatcher(watcher)
	return stack, watcher
}

func strictRelationArgs(wait time.Duration) map[string]any {
	return freshArgs(map[string]any{requireExactArgName: true, freshnessScopeArgName: "relations"}, wait)
}

func nativeRelationFixture(t *testing.T) (*viewStack, func(time.Duration) *mcp.CallToolResult) {
	t.Helper()
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skip("requires an ordered recursive native stream")
	}
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	stack, _ := dedicatedRelationFixture(t)
	root := stack.repoRoot
	checkoutMutationGit(t, root, "init", "--initial-branch=main")
	checkoutMutationGit(t, root, "add", "edit.go", "keep.go")
	checkoutMutationGit(t, root, "commit", "-m", "initial")
	mi := stack.srv.multiIndexer
	watcher, err := indexer.NewMultiWatcher(mi, map[string]config.WatchConfig{"repo": {Enabled: true}}, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, watcher.Start())
	t.Cleanup(func() { require.NoError(t, watcher.Stop()) })
	stack.srv.SetWatcher(watcher)
	if watcher.RepoWatchStatuses()["repo"].Mode != indexer.WatchModeLive {
		t.Skip("no native stream on this mount")
	}
	ctx := WithSessionCWD(t.Context(), root)
	call := func(wait time.Duration) *mcp.CallToolResult {
		t.Helper()
		args := map[string]any{
			"operation": "impact", "target": map[string]any{"symbol": "repo/edit.go::Old"},
			"options": strictRelationArgs(wait), "output": map[string]any{"format": "json"},
		}
		res, err := stack.srv.mcpServer.GetTool("change").Handler(ctx, makeReq("change", args))
		require.NoError(t, err)
		return res
	}
	return stack, call
}

func TestDedicatedFreshExternalHardLink(t *testing.T) {
	stack, call := nativeRelationFixture(t)
	alias := filepath.Join(filepath.Dir(stack.repoRoot), "outside.go")
	require.NoError(t, os.Link(filepath.Join(stack.repoRoot, "keep.go"), alias))
	before := call(5 * time.Second)
	require.False(t, before.IsError, resultText(before))
	require.EqualValues(t, 0, resultJSON(t, before)["total_affected"])
	require.NoError(t, os.WriteFile(alias, []byte("package repo\nfunc Keeper() { Old() }\n"), 0o644))
	after := call(5 * time.Second)
	require.False(t, after.IsError, resultText(after))
	require.Contains(t, resultText(after), "repo/keep.go::Keeper")
	require.Equal(t, true, resultFreshness(t, after)["fresh"])
}

// A held mutation lane makes a scan impossible: only an already proved
// graph can answer. A save must invalidate it even before debounce runs.
func TestDedicatedFreshNativeCertificate(t *testing.T) {
	stack, call := nativeRelationFixture(t)
	root := stack.repoRoot
	mi := stack.srv.multiIndexer
	first := call(5 * time.Second)
	require.False(t, first.IsError, resultText(first))
	require.EqualValues(t, 0, resultJSON(t, first)["total_affected"])
	func() {
		release, ok := mi.TryRepositoryMutationLanes([]string{"repo"})
		require.True(t, ok)
		defer release()
		checkWarm := func(stage string) {
			t.Helper()
			warm := call(time.Second)
			require.False(t, warm.IsError, "%s: %s", stage, resultText(warm))
			fields := resultFreshness(t, warm)
			require.Equal(t, true, fields["fresh"], stage)
			require.Equal(t, true, fields["exact"], stage)
			require.EqualValues(t, 0, resultJSON(t, warm)["total_affected"], stage)
		}
		// Prove the initial read issued a usable certificate before attributing
		// a refusal to either kind of Git notification.
		checkWarm("before Git object writes")
		// A loose object reaches our filter. A temporary object is filtered
		// by the backend first. Neither changes the indexed sources or HEAD.
		for _, name := range []string{"unreferenced", "incoming.tmp"} {
			require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "objects", name), []byte("object"), 0o644), name)
			checkWarm("after .git/objects/" + name)
		}
		require.NoError(t, os.WriteFile(filepath.Join(root, "caller.gortex-watcher-handshake-test.go"), []byte("package repo\nfunc Added() { Old() }\n"), 0o644))
		blocked := call(150 * time.Millisecond)
		assertToolError(t, blocked, graphview.CodeViewBuilding)
		require.NotContains(t, resultText(blocked), "total_affected")
	}()
	changed := call(5 * time.Second)
	require.False(t, changed.IsError, resultText(changed))
	require.Contains(t, resultText(changed), "repo/caller.gortex-watcher-handshake-test.go::Added")
	require.Equal(t, true, resultFreshness(t, changed)["fresh"])
	second := filepath.Join(root, "indirect.go")
	require.NoError(t, os.WriteFile(second, []byte("package repo\nfunc Indirect() { Added() }\n"), 0o644))
	added := call(5 * time.Second)
	require.False(t, added.IsError, resultText(added))
	require.Contains(t, resultText(added), "repo/indirect.go::Indirect")
	require.NoError(t, os.Remove(second))
	removed := call(5 * time.Second)
	require.False(t, removed.IsError, resultText(removed))
	require.EqualValues(t, 1, resultJSON(t, removed)["total_affected"])
	require.NotContains(t, resultText(removed), "repo/indirect.go::Indirect")
	// Verification after an edit must have renewed the certificate.
	release, ok := mi.TryRepositoryMutationLanes([]string{"repo"})
	require.True(t, ok)
	defer release()
	clean := call(time.Second)
	require.False(t, clean.IsError, resultText(clean))
	require.Contains(t, resultText(clean), "repo/caller.gortex-watcher-handshake-test.go::Added")
	markers, err := filepath.Glob(filepath.Join(root, ".git", ".gortex-watcher-handshake-*"))
	require.NoError(t, err)
	require.Empty(t, markers)
}

// The backend filters names beginning with ~ before the journal sees them.
// A filtered event may still represent an indexed source, not Git traffic.
func TestDedicatedFreshNativeFilteredSourceChange(t *testing.T) {
	stack, call := nativeRelationFixture(t)
	path := filepath.Join(stack.repoRoot, "~caller.go")
	require.NoError(t, os.WriteFile(path, []byte("package repo\nfunc Filtered() { Old() }\n"), 0644))
	before := call(5 * time.Second)
	require.False(t, before.IsError, resultText(before))
	require.Contains(t, resultText(before), "repo/~caller.go::Filtered")
	info, err := os.Stat(path)
	require.NoError(t, err)
	release, ok := stack.srv.multiIndexer.TryRepositoryMutationLanes([]string{"repo"})
	require.True(t, ok)
	defer release()
	require.NoError(t, os.WriteFile(path, []byte("package repo\nfunc Filtered() { New() }\n"), 0644))
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
	blocked := call(250 * time.Millisecond)
	assertToolError(t, blocked, graphview.CodeViewBuilding)
	require.NotContains(t, resultText(blocked), "total_affected")
}

func TestDedicatedFreshImpactAcrossWorkingTreeAndHEAD(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	stack, _ := dedicatedRelationFixture(t)
	root := stack.repoRoot
	stack.initWorktreeGit(t)
	git := func(args ...string) { checkoutMutationGit(t, root, args...) }
	git("add", "edit.go", "keep.go")
	git("commit", "-m", "initial")
	call := func(cwd string, base bool, want, absent string) {
		t.Helper()
		args := map[string]any{
			"operation": "impact", "target": map[string]any{"symbol": "repo/edit.go::Old"},
			"options": strictRelationArgs(10 * time.Second), "output": map[string]any{"format": "json"},
		}
		if base {
			args["view"] = map[string]any{"kind": "base", "graph_id": stack.graphID}
		}
		result, err := stack.srv.mcpServer.GetTool("change").Handler(WithSessionCWD(t.Context(), cwd), makeReq("change", args))
		require.NoError(t, err)
		body := viewResultText(t, result)
		require.False(t, result.IsError, body)
		if want != "" {
			require.Contains(t, body, want)
		} else {
			require.EqualValues(t, 0, resultJSON(t, result)["total_affected"])
		}
		require.NotContains(t, body, absent)
		for _, fields := range []map[string]any{resultFreshness(t, result), result.Meta.AdditionalFields["freshness"].(map[string]any)} {
			require.Equal(t, true, fields["exact"], body)
			require.Equal(t, true, fields["fresh"], body)
			require.Equal(t, "fresh", fields["graph_freshness"], body)
			require.Equal(t, "relations", fields["freshness_scope"])
			require.NotContains(t, fields, "fresh_reason")
			require.NotContains(t, fields, "fallback_reason")
			if base {
				require.Equal(t, stack.graphID, fields["graph_id"])
			} else {
				require.Equal(t, "auto", fields["requested_view"])
			}
		}
	}
	call(root, false, "", "Direct")
	git("switch", "-c", "next")
	caller := filepath.Join(root, "caller.go")
	require.NoError(t, os.WriteFile(caller, []byte("package repo\nfunc Direct() { Old() }\n"), 0o644))
	git("add", "caller.go")
	git("commit", "-m", "new caller")
	call(root, false, "Direct", "Indirect")
	indirect := filepath.Join(root, "second.go")
	require.NoError(t, os.WriteFile(indirect, []byte("package repo\nfunc Indirect() { Direct() }\n"), 0o644))
	call(filepath.Dir(root), false, "Indirect", "Unrelated")
	require.NoError(t, os.Remove(indirect))
	call(stack.worktreeRoot, true, "Direct", "Indirect")
	git("switch", "main")
	call(root, false, "", "Direct")
}

func TestDedicatedFreshRelationsRefuseUnprovedData(t *testing.T) {
	stack, watcher := dedicatedRelationFixture(t)
	path := filepath.Join(stack.repoRoot, "keep.go")
	call := func(wait time.Duration, during func()) *mcp.CallToolResult {
		t.Helper()
		args := strictRelationArgs(wait)
		args["id"] = "repo/edit.go::Old"
		res, err := stack.callWithView(t, stack.repoRoot, "get_callers", args, func(context.Context) (*mcp.CallToolResult, error) {
			if during == nil {
				t.Fatal("read ran without a fresh graph")
			}
			during()
			return mcp.NewToolResultText(`{"callers":["stale-row"]}`), nil
		})
		require.NoError(t, err)
		require.True(t, res.IsError, resultText(res))
		require.NotContains(t, resultText(res), "stale-row")
		return res
	}
	watcher.paths = map[string]indexer.MutationTierState{path: {Generation: 1, AckAt: time.Now(), FileGraphAt: time.Now()}}
	res := call(120*time.Millisecond, nil)
	assertToolError(t, res, graphview.CodeViewBuilding)
	require.Contains(t, resultText(res), "wait_deadline")
	watcher.paths[path] = indexer.MutationTierState{Generation: 1, Failed: true}
	require.Contains(t, resultText(call(time.Second, nil)), freshReasonPublicationFailed)
	watcher.paths = nil
	assertToolError(t, call(time.Second, func() { watcher.enabled = false }), graphview.CodeViewBuilding)
	watcher.enabled = true
	assertToolError(t, call(time.Second, func() {
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, []byte("package repo\nfunc Keeper() { Old() }\n"), 0o644))
		require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
	}), graphview.CodeViewBuilding)
}

func TestDedicatedFreshRelationsWaitForPublication(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	stack, watcher := dedicatedRelationFixture(t)
	path := filepath.Join(stack.repoRoot, "keep.go")
	require.NoError(t, os.WriteFile(path, []byte("package repo\nfunc Keeper() { Old() }\n"), 0o644))
	watcher.paths = map[string]indexer.MutationTierState{path: {Generation: 1, AckAt: time.Now(), FileGraphAt: time.Now()}}
	stack.srv.freshnessWaitHook = func() {
		watcher.mu.Lock()
		defer watcher.mu.Unlock()
		state := watcher.paths[path]
		state.RelationsAt = time.Now()
		watcher.paths[path] = state
	}
	for _, format := range []string{"json", "gcx", "toon"} {
		args := map[string]any{
			"operation": "callers", "target": map[string]any{"symbol": "repo/edit.go::Old"},
			"view": strictRelationArgs(5 * time.Second), "output": map[string]any{"format": format},
		}
		args["view"].(map[string]any)["kind"] = "auto"
		result, err := stack.srv.mcpServer.GetTool("relations").Handler(WithSessionCWD(t.Context(), stack.repoRoot), makeReq("relations", args))
		require.NoError(t, err)
		require.False(t, result.IsError, resultText(result))
		require.Contains(t, resultText(result), "Keeper")
		fields := result.Meta.AdditionalFields["freshness"].(map[string]any)
		require.Equal(t, true, fields["fresh"])
		require.Equal(t, true, fields["exact"])
		require.Equal(t, "fresh", fields["graph_freshness"])
	}
}
