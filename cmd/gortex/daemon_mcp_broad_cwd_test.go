package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
)

// broadCWDSetup tracks one repository under a fake home directory and one
// outside it, and returns a session whose cwd is that home directory.
func broadCWDSetup(t *testing.T) (d *mcpDispatcher, mi *indexer.MultiIndexer, sess *daemon.Session, home, repo, homePrefix, outsidePrefix string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on Windows
	repo = filepath.Join(home, "work", "homerepo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	require.NoError(t, writeFile(filepath.Join(repo, "a.go"), "package a\n\nfunc HomeScoped() {}\n"))
	outside := filepath.Join(t.TempDir(), "elsewhere")
	require.NoError(t, os.MkdirAll(outside, 0o755))
	require.NoError(t, writeFile(filepath.Join(outside, "b.go"), "package b\n\nfunc OutsideOnly() {}\n"))

	d, mi = trackedPathMCPSetup(t, repo)
	_, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: outside})
	require.NoError(t, err)
	homePrefix = mi.RepoForFile(filepath.Join(repo, "a.go"))
	outsidePrefix = mi.RepoForFile(filepath.Join(outside, "b.go"))
	require.NotEmpty(t, homePrefix)
	require.NotEmpty(t, outsidePrefix)
	require.NotEqual(t, homePrefix, outsidePrefix)

	rec, classified := mi.RepoLoadAdmissionForPath(home)
	require.True(t, classified)
	require.Equal(t, indexer.RepoLoadReady, rec.State)

	sess = &daemon.Session{ID: "broad-home-session", CWD: home}
	d.SessionStarted(sess, func([]byte) error { return nil })
	t.Cleanup(func() { d.SessionEnded(sess) })
	return d, mi, sess, home, repo, homePrefix, outsidePrefix
}

func toolCallFrame(t *testing.T, id int, name string, args map[string]any) string {
	t.Helper()
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	require.NoError(t, err)
	return string(frame)
}

func requireNoRPCError(t *testing.T, reply map[string]any, label string) {
	t.Helper()
	_, failed := reply["error"]
	require.False(t, failed, "%s must reach its handler from a broad cwd: %v", label, reply)
}

// A broad cwd must not block a call that names a repository the daemon
// already tracks under it, nor the workspace catalog reads (#2243).
func TestDispatcher_BroadCWDServesNamedTrackedRepo(t *testing.T) {
	d, _, sess, home, repo, homePrefix, outsidePrefix := broadCWDSetup(t)

	// The public surface names the repository with options.repo; the facade
	// lowers it onto search_symbols' repo argument.
	for label, selector := range map[string]string{
		"repo by name":         homePrefix,
		"repo by path":         repo,
		"repo by path in repo": filepath.Join(repo, "a.go"),
	} {
		args := map[string]any{"operation": "symbols", "query": "HomeScoped", "options": map[string]any{"repo": selector}}
		reply := dispatchJSON(t, d, sess, toolCallFrame(t, 2, "search", args))
		requireNoRPCError(t, reply, label)
		text := toolResultText(t, reply)
		require.Contains(t, text, "HomeScoped", label)
		require.NotContains(t, text, "OutsideOnly", "%s: the call runs in the named repository only", label)
	}

	for label, frame := range map[string]string{
		"workspace repos": toolCallFrame(t, 3, "workspace", map[string]any{"operation": "repos"}),
		"workspace info":  toolCallFrame(t, 5, "workspace", map[string]any{"operation": "info"}),
	} {
		reply := dispatchJSON(t, d, sess, frame)
		requireNoRPCError(t, reply, label)
		text := toolResultText(t, reply)
		require.Contains(t, text, "broad_cwd", label)
		require.Contains(t, text, homePrefix, "%s lists the repository under the cwd", label)
		require.NotContains(t, text, outsidePrefix, "%s lists only repositories under the cwd", label)
	}

	// The checkout catalog is admitted too. This harness wires no checkout
	// lifecycle, so the handler's own answer is a tool error, not a refusal.
	for label, frame := range map[string]string{
		"workspace checkouts": toolCallFrame(t, 7, "workspace", map[string]any{"operation": "checkouts"}),
	} {
		requireNoRPCError(t, dispatchJSON(t, d, sess, frame), label)
	}

	// The per-frame resolution never binds the session: the next call that
	// names no repository is refused again.
	data := errorData(t, dispatchJSON(t, d, sess, toolCallFrame(t, 9, "search", map[string]any{"query": "HomeScoped"})))
	require.Equal(t, "cwd_too_broad", data["error_code"])
	require.Equal(t, home, data["path"])
}

// The safety side: a broad cwd is still never tracked, indexed or bound, and
// a call that names no repository under it (or one outside it) is refused.
func TestDispatcher_BroadCWDKeepsRefusingEverythingElse(t *testing.T) {
	d, mi, sess, home, _, homePrefix, outsidePrefix := broadCWDSetup(t)

	refused := map[string]string{
		"graph read without repo":   toolCallFrame(t, 1, "search", map[string]any{"query": "HomeScoped"}),
		"legacy read without repo":  toolCallFrame(t, 2, "search_symbols", map[string]any{"query": "HomeScoped"}),
		"every repository":          toolCallFrame(t, 3, "search_symbols", map[string]any{"query": "HomeScoped", "repo": "*"}),
		"repository outside cwd":    toolCallFrame(t, 4, "search_symbols", map[string]any{"query": "OutsideOnly", "repo": outsidePrefix}),
		"relative repository path":  toolCallFrame(t, 5, "search_symbols", map[string]any{"query": "HomeScoped", "repo": filepath.Join("work", "homerepo")}),
		"unknown repository":        toolCallFrame(t, 6, "search_symbols", map[string]any{"query": "HomeScoped", "repo": "no-such-repo"}),
		"conflicting selectors":     toolCallFrame(t, 7, "search_symbols", map[string]any{"query": "HomeScoped", "repo": homePrefix, "target": map[string]any{"repo": outsidePrefix}}),
		"graph stats":               toolCallFrame(t, 8, "workspace", map[string]any{"operation": "graph"}),
		"facade outside repository": toolCallFrame(t, 16, "search", map[string]any{"operation": "symbols", "query": "OutsideOnly", "options": map[string]any{"repo": outsidePrefix}}),
		"track the cwd":             toolCallFrame(t, 9, "track_repository", map[string]any{"path": "."}),
		"track home by path":        toolCallFrame(t, 10, "track_repository", map[string]any{"path": home}),
		"track while naming a repo": toolCallFrame(t, 11, "track_repository", map[string]any{"path": home, "repo": homePrefix}),
		"index while naming a repo": toolCallFrame(t, 12, "index_repository", map[string]any{"path": home, "repo": homePrefix}),
		"facade track":              toolCallFrame(t, 13, "workspace_admin", map[string]any{"operation": "track", "path": home}),
		"facade track naming repo":  toolCallFrame(t, 14, "workspace_admin", map[string]any{"operation": "track", "path": home, "repo": homePrefix}),
		"resource read":             `{"jsonrpc":"2.0","id":15,"method":"resources/read","params":{"uri":"gortex://repos"}}`,
	}
	for label, frame := range refused {
		data := errorData(t, dispatchJSON(t, d, sess, frame))
		require.Equal(t, "cwd_too_broad", data["error_code"], label)
		require.Equal(t, false, data["retryable"], label)
		require.Equal(t, home, data["path"], label)
		require.Contains(t, data["remedy"], "repo", label)
		require.Equal(t, []any{homePrefix}, data["repos"], "%s names only the repositories under the cwd", label)
	}
	require.Len(t, mi.AllMetadata(), 2, "nothing from a broad cwd tracks a new repository")
	for _, meta := range mi.AllMetadata() {
		require.NotEqual(t, home, meta.RootPath, "the broad cwd itself is never tracked")
	}

	init := dispatchJSON(t, d, sess, `{"jsonrpc":"2.0","id":20,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"broad-cwd-test","version":"1"}}}`)
	raw, err := json.Marshal(init)
	require.NoError(t, err)
	require.Contains(t, string(raw), "cwd_too_broad")
	require.Contains(t, string(raw), homePrefix, "the instructions name the repositories the session can target")
	require.NotContains(t, string(raw), outsidePrefix)
}
