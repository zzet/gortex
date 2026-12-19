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
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

func TestRegisteredEditWithoutWatcherTicketBoundsGraphWait(t *testing.T) {
	dir, err := os.MkdirTemp("", "gortex-no-ticket-edit-")
	require.NoError(t, err)
	mayTeardown := true
	afterJoin := func(cleanup func()) {
		t.Cleanup(func() {
			if mayTeardown {
				cleanup()
			}
		})
	}
	afterJoin(func() { require.NoError(t, os.RemoveAll(dir)) })
	t.Setenv("GORTEX_QUERY_LOG", filepath.Join(dir, "query-log.jsonl"))
	root := filepath.Join(dir, "repo")
	require.NoError(t, os.Mkdir(root, 0o700))
	const original = "package fixture\n\nfunc Original() {}\n"
	const edited = "package fixture\n\nfunc CommittedNoTicketMarker() {}\n"
	target := filepath.Join(root, "main.go")
	require.NoError(t, os.WriteFile(target, []byte(original), 0o600))

	global := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: "repo", Path: root}}}
	global.SetConfigPath(filepath.Join(dir, "config.yaml"))
	require.NoError(t, global.Save())
	configManager, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	store, err := store_sqlite.Open(filepath.Join(dir, "graph.sqlite"))
	require.NoError(t, err)
	afterJoin(func() { require.NoError(t, store.Close()) })
	multi := indexer.NewMultiIndexer(store, testRegistry(), search.NewNull(), configManager, zap.NewNop())
	afterJoin(func() { require.NoError(t, multi.Close(context.Background())) })
	registerMCPFixtureRepos(t, multi, configManager)
	prefix := multi.RepoForFile(target)
	require.NotEmpty(t, prefix)
	require.NotNil(t, store.GetNode(prefix+"/main.go::Original"))

	srv := NewServer(query.NewEngine(store), store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: configManager,
		MultiIndexer:  multi,
	})
	afterJoin(func() {
		srv.DrainBackground()
		srv.queryLog.Close()
		if srv.lifecycle != nil {
			require.NoError(t, srv.lifecycle.Close())
		}
	})
	srv.PublishReadiness("ready", true, nil)
	srv.editAckMode = config.EditAckFull
	const allowance = 250 * time.Millisecond
	srv.mutationReindexWait = allowance

	watcher, err := indexer.NewMultiWatcher(multi, map[string]config.WatchConfig{prefix: {Enabled: true}}, zap.NewNop())
	require.NoError(t, err)
	afterJoin(func() { require.NoError(t, watcher.Stop()) })
	srv.SetWatcher(watcher)
	live, configured := watcher.WatchedRepos()
	require.Zero(t, live)
	require.Equal(t, 1, configured)
	ticket, err := watcher.EnqueueToolMutation(t.Context(), target)
	require.NoError(t, err)
	require.Nil(t, ticket, "a configured but unstarted watcher cannot admit a point ticket")

	const session = "no-ticket-full-ack"
	require.NoError(t, srv.ConnectSession(session, func([]byte) error { return nil }))
	afterJoin(func() { srv.DisconnectSession(session) })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	ctx = srv.WithClientSession(WithClientConnection(WithSessionCWD(WithSessionID(ctx, session), root)), session)
	srv.NoteSessionToolPolicy(session, "all", "defer")
	initializeOn(t, srv, ctx, "no-ticket-full-ack")
	srv.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))

	unlock, ok := multi.TryRepositoryMutationLanesFor(indexer.OutputEntryContractRepair, []string{prefix})
	require.True(t, ok)
	release := sync.OnceFunc(unlock)
	t.Cleanup(release)

	done := make(chan struct{})
	var reply *mcplib.CallToolResult
	var callErr error
	go func() {
		defer close(done)
		reply, callErr = externalVersionRegisteredCall(srv, ctx, 2, "edit_file", map[string]any{
			"path": target, "old_string": "func Original() {}", "new_string": "func CommittedNoTicketMarker() {}",
			"format": "json", "mutation_id": "no-ticket-held-lane",
		})
	}()
	t.Cleanup(func() {
		release()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			mayTeardown = false
			t.Errorf("registered edit did not join after releasing the repository lane; retaining fixture %s", dir)
		}
	})

	require.Eventually(t, func() bool {
		bytes, err := os.ReadFile(target)
		return err == nil && string(bytes) == edited
	}, 5*time.Second, 5*time.Millisecond, "edit must physically commit while the real lane remains held")

	// Baseline reaches the coordinator wait. A future bounded implementation
	// may return before queuing any work, so that is also a valid endpoint.
	require.Eventually(t, func() bool {
		select {
		case <-done:
			return true
		default:
		}
		lane, found := multi.RepositoryLane(prefix)
		return found && lane.Holder != nil && lane.Holder.Kind == string(indexer.OutputEntryContractRepair) &&
			lane.LaneWaiting > 0 && lane.ReconcileQueued > 0
	}, 2*time.Second, 5*time.Millisecond, "registered edit must reach a real inline reconcile wait or return")

	timer := time.NewTimer(allowance + time.Second)
	defer timer.Stop()
	select {
	case <-done:
		require.NoError(t, callErr)
		payload := resultJSON(t, reply)
		require.Equal(t, "applied", payload["status"])
		require.Equal(t, "committed", payload["disk_status"])
		require.Equal(t, "full", payload["ack_mode"])
		require.Equal(t, gitBlobSHA([]byte(edited)), payload["new_sha"])
		require.Equal(t, false, payload["reindexed"], "the held lane cannot have published the edit")
		receipt, ok := payload["mutation_receipt"].(string)
		require.True(t, ok)
		require.NotEmpty(t, receipt)
		lane, found := multi.RepositoryLane(prefix)
		require.True(t, found)
		require.NotNil(t, lane.Holder)
		require.Equal(t, string(indexer.OutputEntryContractRepair), lane.Holder.Kind)

		statusArgs := map[string]any{"receipt": receipt, "format": "json", "max_bytes": 0}
		status, err := sharedReceiptJSON(srv, ctx, 3, "mutation_status", statusArgs)
		require.NoError(t, err)
		require.JSONEq(t, `true`, string(status["found"]))
		require.JSONEq(t, `"committed"`, string(status["disk_status"]))
		require.JSONEq(t, `"full"`, string(status["ack_mode"]))
		require.Equal(t, `"`+receipt+`"`, string(status["receipt"]))
		require.JSONEq(t, `false`, string(status["retry_safe"]))
		if payload["graph_status"] == "pending" || lane.ReconcileQueued > 0 || lane.LaneWaiting > 0 {
			require.Equal(t, "pending", payload["graph_status"], "queued work must have a pollable outcome")
			freshnessReceipt, ok := payload["reindex_receipt"].(string)
			require.True(t, ok)
			require.NotEmpty(t, freshnessReceipt)
			require.JSONEq(t, `"pending"`, string(status["graph_status"]))
			require.Equal(t, `"`+freshnessReceipt+`"`, string(status["reindex_receipt"]))
			require.JSONEq(t, `false`, string(status["graph_status_terminal"]))

			release()
			published, cancelPublished := context.WithTimeout(ctx, 5*time.Second)
			defer cancelPublished()
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for callID := 4; ; callID++ {
				completed, err := sharedReceiptJSON(srv, published, callID, "mutation_status", statusArgs)
				if err == nil && string(completed["receipt"]) == `"`+receipt+`"` &&
					string(completed["graph_status"]) == `"fresh"` && string(completed["graph_status_terminal"]) == `true` {
					node, err := store.GetNodeContext(published, prefix+"/main.go::CommittedNoTicketMarker")
					require.NoError(t, err)
					require.NotNil(t, node, "the reported completion must have published the exact edit")
					break
				}
				select {
				case <-published.Done():
					t.Fatal("the promised receipt did not resolve after releasing the repository lane")
				case <-ticker.C:
				}
			}
		} else {
			require.Contains(t, []any{"stale", "failed"}, payload["graph_status"])
			require.JSONEq(t, `true`, string(status["graph_status_terminal"]))
		}
	case <-timer.C:
		require.NoError(t, ctx.Err(), "the caller deadline must not be the observed bound")
		t.Fatal("registered full ACK still waits after physical commit and the ticketed allowance with the repository lane held")
	}
}
