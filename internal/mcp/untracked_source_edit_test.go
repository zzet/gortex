//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

func TestNoTicketDeleteReconcilesOnlyOwnedPaths(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rel       string
		ignored   bool
		graphOnly bool
	}{
		{name: "tracked", rel: "main.go"},
		{name: "ignored", rel: "dist/ignored.go", ignored: true},
		{name: "graph_only", rel: "guide.unparsedasset", graphOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, roots := newAnalyzeServer(t, false, analyzeRepoSpec{name: "repo", workspace: "ws", body: structuralBody("tracked")})
			t.Cleanup(func() { require.NoError(t, s.multiIndexer.Close(context.Background())) })
			t.Cleanup(s.DrainBackground)
			path := filepath.Join(roots["repo"], tc.rel)
			key := "repo/" + tc.rel
			if tc.ignored || tc.graphOnly {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(t, os.WriteFile(path, []byte("document"), 0o600))
				if tc.graphOnly {
					_, known := testRegistry().DetectLanguage(path)
					require.False(t, known)
				}
				// No parser or mtime entry: graph ownership alone must suffice.
				s.graph.AddNode(&graph.Node{ID: key + "::section", Kind: graph.KindDoc, Name: "section", FilePath: key, RepoPrefix: "repo"})
				require.False(t, s.multiIndexer.GetIndexer("repo").IsTracked(tc.rel))
			}
			require.NotEmpty(t, s.graph.GetFileNodes(key))
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx, unlock, err := acquireMutationPath(ctx, path)
			require.NoError(t, err)
			defer unlock()
			require.NoError(t, os.Remove(path))
			admission := s.admitSourceMutations(ctx, path)
			unlock()
			outcome := s.awaitSourceMutations(ctx, admission)
			require.NoError(t, outcome.Err)
			require.NoError(t, ctx.Err())
			if tc.ignored {
				require.Equal(t, "path_not_tracked", outcome.graphReason)
				require.False(t, outcome.Reindexed)
				require.NotEmpty(t, s.graph.GetFileNodes(key), "ignored path did not trigger an eviction")
				return
			}
			require.True(t, outcome.Reindexed)
			require.Empty(t, s.graph.GetFileNodes(key))
			if tc.graphOnly {
				nodes, edges := s.graph.AllNodes(), s.graph.AllEdges()
				again, err := s.multiIndexer.IncrementalReindexRepo("repo", []string{path})
				require.NoError(t, err)
				require.Empty(t, again.FailedFiles)
				require.Empty(t, again.EvictedFiles, "the first eviction must retire all ownership of the deleted file")
				require.ElementsMatch(t, nodes, s.graph.AllNodes())
				require.ElementsMatch(t, edges, s.graph.AllEdges())
			}
		})
	}
}

// An edit to a path the tracked repository excludes gets no watcher ticket.
// It must not reconcile the parent repository (which never indexes the path)
// and must not wait on that work: it settles at once with a terminal
// path_not_tracked outcome, with the bytes committed.
func TestEditToExcludedPathSettlesWithoutReindexingParent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GORTEX_QUERY_LOG", filepath.Join(dir, "query-log.jsonl"))
	root := filepath.Join(dir, "repo")
	require.NoError(t, os.Mkdir(root, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package fixture\n\nfunc Main() {}\n"), 0o600))
	excludedDir := filepath.Join(root, "dist", "dep")
	require.NoError(t, os.MkdirAll(excludedDir, 0o700))
	excluded := filepath.Join(excludedDir, "dep.go")
	require.NoError(t, os.WriteFile(excluded, []byte("package dep\n\nfunc Original() {}\n"), 0o600))

	global := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: "repo", Path: root}}}
	global.SetConfigPath(filepath.Join(dir, "config.yaml"))
	require.NoError(t, global.Save())
	configManager, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	store, err := store_sqlite.Open(filepath.Join(dir, "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	multi := indexer.NewMultiIndexer(store, testRegistry(), search.NewNull(), configManager, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, multi.Close(context.Background())) })
	registerMCPFixtureRepos(t, multi, configManager)
	prefix := multi.RepoForFile(excluded)
	require.NotEmpty(t, prefix, "the excluded file lies under the tracked root")
	require.Nil(t, store.GetNode(prefix+"/dist/dep/dep.go::Original"), "the repository never indexed the excluded file")

	srv := NewServer(query.NewEngine(store), store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: configManager,
		MultiIndexer:  multi,
	})
	t.Cleanup(func() {
		srv.DrainBackground()
		srv.queryLog.Close()
		if srv.lifecycle != nil {
			require.NoError(t, srv.lifecycle.Close())
		}
	})
	srv.PublishReadiness("ready", true, nil)
	srv.editAckMode = config.EditAckFull
	const allowance = 2 * time.Second
	srv.mutationReindexWait = allowance

	watcher, err := indexer.NewMultiWatcher(multi, map[string]config.WatchConfig{prefix: {Enabled: true}}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, watcher.Stop()) })
	srv.SetWatcher(watcher)

	const session = "untracked-path-edit"
	require.NoError(t, srv.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { srv.DisconnectSession(session) })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	ctx = srv.WithClientSession(WithClientConnection(WithSessionCWD(WithSessionID(ctx, session), root)), session)
	srv.NoteSessionToolPolicy(session, "all", "defer")
	initializeOn(t, srv, ctx, session)
	srv.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))

	// Hold the repository lane: a parent reconcile would queue behind it and
	// the full ACK would wait out its whole allowance.
	unlock, ok := multi.TryRepositoryMutationLanesFor(indexer.OutputEntryContractRepair, []string{prefix})
	require.True(t, ok)
	release := sync.OnceFunc(unlock)
	t.Cleanup(release)

	done := make(chan struct{})
	var reply *mcplib.CallToolResult
	var callErr error
	started := time.Now()
	go func() {
		defer close(done)
		reply, callErr = externalVersionRegisteredCall(srv, ctx, 2, "edit_file", map[string]any{
			"path": excluded, "old_string": "func Original() {}", "new_string": "func Edited() {}",
			"format": "json", "mutation_id": "untracked-path-edit",
		})
	}()
	t.Cleanup(func() {
		release()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Errorf("the edit did not return after the repository lane was released")
		}
	})
	select {
	case <-done:
	case <-time.After(allowance):
		t.Fatal("the edit to an excluded path waited on the held repository lane")
	}
	elapsed := time.Since(started)
	err = callErr
	require.NoError(t, err)
	require.False(t, reply.IsError, resultText(reply))
	payload := resultJSON(t, reply)
	require.Equal(t, "committed", payload["disk_status"])
	raw, err := os.ReadFile(excluded)
	require.NoError(t, err)
	require.Equal(t, "package dep\n\nfunc Edited() {}\n", string(raw))
	require.Equal(t, "stale", payload["graph_status"], "an untracked path is never reindexed")
	require.Equal(t, "path_not_tracked", payload["reason"])
	require.Equal(t, false, payload["reindexed"])
	require.Less(t, elapsed, allowance, "the edit must not wait on parent-repository work")

	lane, found := multi.RepositoryLane(prefix)
	require.True(t, found)
	require.Zero(t, lane.ReconcileQueued, "no reconcile of the parent repository was queued")
	require.Zero(t, lane.LaneWaiting)

	receipt, ok := payload["mutation_receipt"].(string)
	require.True(t, ok)
	status, err := sharedReceiptJSON(srv, ctx, 3, "mutation_status", map[string]any{"receipt": receipt, "format": "json", "max_bytes": 0})
	require.NoError(t, err)
	require.JSONEq(t, `"committed"`, string(status["disk_status"]))
	require.JSONEq(t, `"stale"`, string(status["graph_status"]))
	require.JSONEq(t, `true`, string(status["graph_status_terminal"]))
}
