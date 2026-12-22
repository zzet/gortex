//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/indexer"
)

func TestRegisteredCoalescedReceiptReportsUnknownPublicationOwner(t *testing.T) {
	selectedProjectionRegistry(t)
	t.Setenv("GORTEX_QUERY_LOG", filepath.Join(t.TempDir(), "query-log.jsonl"))
	const (
		repo   = "coalesced-owner"
		before = "package fixture\n\nfunc Original() {}\n"
		first  = before + "\nfunc FirstEdit() {}\n"
		second = first + "\nfunc SecondEdit() {}\n"
	)
	server, roots := newAnalyzeServer(t, false, analyzeRepoSpec{name: repo, workspace: "fixture", body: before})
	multi := server.multiIndexer
	t.Cleanup(func() {
		server.DrainBackground()
		server.queryLog.Close()
		require.NoError(t, multi.Close(context.Background()))
	})
	root := roots[repo]
	path := filepath.Join(root, "main.go")
	prefix := multi.RepoForFile(path)
	require.NotEmpty(t, prefix)
	idx := multi.GetIndexer(prefix)
	require.NotNil(t, idx)
	server.editAckMode = config.EditAckLocal
	watcher, err := indexer.NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 5}, zap.NewNop())
	require.NoError(t, err)
	// Keep actual tool point admissions and the real patch path. Native file
	// events on the edited root would race these two measured admissions.
	require.NoError(t, watcher.Start([]string{t.TempDir()}))
	t.Cleanup(func() { require.NoError(t, watcher.Stop()) })
	server.SetWatcher(watcher)

	const session = "coalesced-owner-status"
	require.NoError(t, server.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { server.DisconnectSession(session) })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	ctx = server.WithClientSession(WithSessionCWD(WithSessionID(ctx, session), root), session)
	server.NoteSessionToolPolicy(session, "all", "defer")
	require.NotNil(t, server.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"coalesced-owner-status","version":"1"}}}`)))

	// This is the real repository mutation lane that a point watcher must
	// acquire before touching the graph. The later edit is admitted while
	// the lane is held, before the older one can land its own graph body.
	releaseLane, ok := multi.TryRepositoryMutationLanesFor(indexer.OutputEntryContractRepair, []string{prefix})
	require.True(t, ok)
	release := sync.OnceFunc(releaseLane)
	t.Cleanup(release)

	// Wait for one real observed refresh of this path to reach the lane.
	// An unobserved, still-pending timer could be stopped and transferred,
	// which would leave the first edit eligible for background attribution.
	recorder := indexer.NewPublicationPhaseRecorder(4, 1)
	priorRecord := recorder.Begin("", "preexisting-refresh", indexer.PublicationSourceFreshRequest, time.Now())
	prior, err := watcher.EnqueueToolMutation(indexer.WithPublicationRecord(ctx, priorRecord), path)
	require.NoError(t, err)
	require.NotNil(t, prior)
	require.Same(t, priorRecord, prior.PublicationRecord)
	require.Eventually(t, func() bool {
		status, found := multi.RepositoryLane(prefix)
		return found && status.LaneWaiting == 1
	}, 3*time.Second, time.Millisecond, "the older same-path refresh did not enter the real lane wait")

	commit := func(content string) (*mutationCommitRecord, *mutationReceipt) {
		editCtx, _ := withMutationCommitNote(withToolReceivedAt(ctx, time.Now()))
		record := commitTimingFixture(t, server, editCtx, path, content)
		admission := server.admitSourceMutations(editCtx, path)
		require.NotNil(t, admission.receipt, "physical edit needs its own real watcher ticket")
		require.NotNil(t, admission.receipt.ticket.PublicationRecord, "watcher must bind that ticket to the commit")
		outcome := server.awaitSourceMutations(editCtx, admission)
		require.NoError(t, outcome.Err)
		require.True(t, outcome.Pending, "the held lane must prevent publication")
		require.Equal(t, admission.receipt.generation, outcome.Generation)
		record.recordGraph(outcome)
		return record, admission.receipt
	}
	older, olderReceipt := commit(first)
	later, laterReceipt := commit(second)
	require.Greater(t, olderReceipt.generation, prior.Generation)
	require.Greater(t, laterReceipt.generation, olderReceipt.generation)
	require.NotEqual(t, older.snapshot().Receipt, later.snapshot().Receipt)
	require.NotSame(t, olderReceipt.ticket.PublicationRecord, laterReceipt.ticket.PublicationRecord)
	require.Nil(t, server.graph.GetNode(prefix+"/main.go::FirstEdit"), "the older body has not landed")
	release()

	// No MCP consumer owns this seed ticket; each edited ticket is still
	// observed exclusively through its receipt's completion broadcast.
	select {
	case result, ok := <-prior.Done:
		require.True(t, ok)
		require.NoError(t, result.Err)
		require.True(t, result.Reindexed)
		require.Equal(t, prior.Generation, result.RequestedGeneration)
		require.Equal(t, laterReceipt.generation, result.AppliedGeneration)
	case <-ctx.Done():
		t.Fatalf("preexisting same-path refresh did not finish: %v", ctx.Err())
	}
	for _, receipt := range []*mutationReceipt{olderReceipt, laterReceipt} {
		select {
		case <-receipt.done:
		case <-ctx.Done():
			t.Fatalf("real publication for generation %d did not finish: %v", receipt.generation, ctx.Err())
		}
		outcome := receipt.outcome(false)
		require.NoError(t, outcome.Err)
		require.True(t, outcome.Reindexed)
		require.Equal(t, laterReceipt.generation, outcome.AppliedGeneration)
	}
	disk, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, second, string(disk))
	require.NotNil(t, server.graph.GetNode(prefix+"/main.go::FirstEdit"))
	require.NotNil(t, server.graph.GetNode(prefix+"/main.go::SecondEdit"))

	status := func(id int, record *mutationCommitRecord) map[string]json.RawMessage {
		receipt := record.snapshot().Receipt
		payload, err := sharedReceiptJSON(server, ctx, id, "mutation_status", map[string]any{
			"receipt": receipt, "format": "json", "max_bytes": 0,
		})
		require.NoError(t, err)
		require.JSONEq(t, `"`+receipt+`"`, string(payload["receipt"]))
		require.JSONEq(t, `"committed"`, string(payload["disk_status"]))
		require.JSONEq(t, `"fresh"`, string(payload["graph_status"]))
		require.JSONEq(t, `true`, string(payload["graph_status_terminal"]))
		return payload
	}
	laterStatus := status(2, later)
	var laterPublication indexer.PublicationPhaseSnapshot
	require.NoError(t, json.Unmarshal(laterStatus["publication_phases"], &laterPublication))
	require.Equal(t, laterReceipt.generation, laterPublication.Ticket)
	require.Equal(t, indexer.PublicationSourceMCPEdit, laterPublication.Source)
	require.True(t, laterPublication.Terminal)
	require.NotContains(t, laterStatus, "coalesced_publication_unavailable", "direct own publication has no coalesced ownership refusal")

	olderStatus := status(3, older)
	var requested, applied uint64
	require.NoError(t, json.Unmarshal(olderStatus["reindex_generation"], &requested))
	require.NoError(t, json.Unmarshal(olderStatus["applied_generation"], &applied))
	require.Equal(t, olderReceipt.generation, requested)
	require.Equal(t, laterReceipt.generation, applied)
	require.Greater(t, applied, requested)
	require.NotContains(t, olderStatus, "coalesced_publication", "another edit's owned patch is not an independent winner")
	require.NotContains(t, olderStatus, "read_assisted_publication")
	require.NotContains(t, olderStatus, "requested_background")
	var background struct {
		Reason string `json:"reason"`
	}
	require.NoError(t, json.Unmarshal(olderStatus["requested_background_unavailable"], &background))
	require.Equal(t, "preexisting_path_work", background.Reason, "retain the original background refusal")
	var timing struct {
		PatchWallMS        *float64        `json:"patch_wall_ms"`
		PatchAccounting    json.RawMessage `json:"patch_accounting"`
		SharedSetExecution json.RawMessage `json:"shared_set_execution"`
	}
	require.NoError(t, json.Unmarshal(olderStatus["phase_timing"], &timing))
	require.Nil(t, timing.PatchWallMS)
	require.Empty(t, timing.PatchAccounting)
	require.Empty(t, timing.SharedSetExecution)

	// A terminal graph verdict and missing timings are independent. Require
	// the reason from this serving publication, with the original generations.
	var ownership struct {
		Reason    string `json:"reason"`
		Requested uint64 `json:"requested_generation"`
		Applied   uint64 `json:"applied_generation"`
	}
	require.Contains(t, olderStatus, "coalesced_publication_unavailable", "fresh generation %d covered requested generation %d without a known independent owner", applied, requested)
	require.NoError(t, json.Unmarshal(olderStatus["coalesced_publication_unavailable"], &ownership))
	require.Equal(t, "non_independent_publication", ownership.Reason)
	require.Equal(t, requested, ownership.Requested)
	require.Equal(t, applied, ownership.Applied)
}
