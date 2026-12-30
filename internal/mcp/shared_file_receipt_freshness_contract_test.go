//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/indexer"
)

// The exact argument helper used by the C4 workload goes through registered
// dispatch and the existing related-pending freshness wait. The OS writes,
// SQLite apply, watcher ticket, resolver and first caller response are real.
// This pins the request contract, not a latency result or a general promise
// that freshness can succeed while unrelated future writes keep arriving.
func TestSharedReceiptCallersWaitForFreshRelationsWithinOriginalDeadline(t *testing.T) {
	selectedProjectionRegistry(t)
	t.Setenv("GORTEX_QUERY_LOG", filepath.Join(t.TempDir(), "query-log.jsonl"))
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	f, store, watched := newSharedReceiptFreshContractFixture(t)
	// The fixture already registers Close; the later RPC join-cleanup must run
	// first by t.Cleanup LIFO, never via an earlier function defer.
	const own = "main.go::Stream0Edit00"
	a := &sharedReceiptOffer{agent: 0, ordinal: 0, ticket: make(chan *indexer.MutationTicket, 1)}
	f.edit(a)
	// Exactly the workload's observation bound: starts after own edit ACK and
	// is reused through own completion/status, caller and planned impact.
	ctx, cancel := context.WithTimeout(context.WithValue(f.contexts[0], sharedReceiptOfferKey{}, a), 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	ticketA, receiptA := sharedReceiptFreshContractPublication(t, ctx, f, a)
	select {
	case <-receiptA.done:
	case <-ctx.Done():
		t.Fatal("A did not complete within original5s")
	}
	require.False(t, ticketA.TierState().RelationsAt.IsZero())
	status, err := sharedReceiptJSON(f.server, ctx, 200, "mutation_status", map[string]any{"receipt": a.receipt, "format": "json", "max_bytes": 0})
	require.NoError(t, err)
	var tiers map[string]string
	require.NoError(t, json.Unmarshal(status["tier_state"], &tiers))
	require.Equal(t, "fresh", tiers["relations"])
	// Independent setup: A is genuinely indexed and checked-retired before B.
	// The existing method verifies canonical bytes/nodes; no registry erasure,
	// fabricated tier/receipt or claim to reproduce R26 is involved.
	ownOut := store.GetOutEdges(own)
	require.Len(t, ownOut, 1)
	require.Equal(t, "main.go::Target", ownOut[0].To)
	f.server.canonicalProjectionRetirement(filepath.Join(f.root, "main.go")).run()
	require.Nil(t, liveEntry(pendingFileProjections, filepath.Join(f.root, "main.go")))
	store.armed.Store(true)
	b := &sharedReceiptOffer{agent: 1, ordinal: 0, ticket: make(chan *indexer.MutationTicket, 1)}
	bctx, cancelB := context.WithDeadline(f.contexts[1], deadline)
	defer cancelB()
	f.contexts[1] = bctx
	f.edit(b)
	ticketB, receiptB := sharedReceiptFreshContractPublication(t, ctx, f, b)
	select {
	case <-store.applied:
	case <-ctx.Done():
		t.Fatal("B did not reach actual post-apply/pre-resolve checkpoint")
	}
	require.True(t, ticketB.TierState().RelationsAt.IsZero())
	select {
	case <-receiptB.done:
		t.Fatal("B cannot be complete at held resolver boundary")
	default:
	}
	watched.generation.Store(ticketB.Generation)
	watched.armed.Store(true)
	type reply struct {
		result *mcplib.CallToolResult
		err    error
		B      indexer.MutationTierState
	}
	first := make(chan reply, 1)
	joined := make(chan struct{})
	t.Cleanup(func() {
		store.unblock()
		cancel()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("registered first caller did not join after release/cancel")
		}
		f.Close()
	})
	go func() {
		defer close(joined)
		result, err := externalVersionRegisteredCall(f.server, ctx, 300, "get_callers", sharedReceiptCallersArguments())
		first <- reply{result, err, ticketB.TierState()}
	}()
	select {
	case <-watched.pending:
	case early := <-first:
		earlyRaw, marshalErr := json.Marshal(early.result)
		if marshalErr == nil {
			t.Logf("C4_FRESH_RELATIONS_CONTRACT_FIRST_REPLY %s", earlyRaw)
		} else {
			t.Logf("C4_FRESH_RELATIONS_CONTRACT_FIRST_REPLY_MARSHAL_ERROR %v", marshalErr)
		}
		store.unblock()
		t.Fatalf("first caller answered before visiting actual related pending B: %v", early.err)
	case <-ctx.Done():
		store.unblock()
		t.Fatal("registered fresh caller did not observe actual related pending scope")
	}
	require.True(t, watched.pendingState.RelationsAt.IsZero())
	require.GreaterOrEqual(t, watched.pendingState.Generation, ticketB.Generation)
	// The observed real pending snapshot is already returned to the product;
	// release ONLY B's existing graph writer, never alter that snapshot/result.
	store.unblock()
	var got reply
	select {
	case got = <-first:
	case <-ctx.Done():
		t.Fatal("first caller exceeded the SAME original5s deadline")
	}
	raw, err := json.Marshal(got.result)
	require.NoError(t, err)
	t.Logf("C4_FRESH_RELATIONS_CONTRACT_FIRST_REPLY %s", raw)
	require.NoError(t, got.err)
	count, body := sharedReceiptFreshContractOwnEdges(t, got.result, own)
	require.Equal(t, 1, count)
	require.False(t, got.B.RelationsAt.IsZero(), "first reply must follow actual B relations completion")
	var freshness struct {
		Fresh          bool   `json:"fresh"`
		Complete       *bool  `json:"complete"`
		GraphFreshness string `json:"graph_freshness"`
		FreshReason    string `json:"fresh_reason"`
		Scope          string `json:"freshness_scope"`
		WaitedMS       int64  `json:"waited_ms"`
		Deadline       string `json:"wait_deadline"`
	}
	require.NoError(t, json.Unmarshal(body["freshness"], &freshness))
	require.NotNil(t, freshness.Complete)
	require.False(t, *freshness.Complete)
	require.False(t, freshness.Fresh, "incomplete answer (graph_freshness=unknown) must never claim fresh=true")
	require.Equal(t, "unknown", freshness.GraphFreshness)
	require.Equal(t, "graph_unknown", freshness.FreshReason)
	require.Equal(t, "relations", freshness.Scope)
	require.Positive(t, freshness.WaitedMS, "actual pending B must be waited on, not a mocked argument mirror")
	actualDeadline, err := time.Parse(time.RFC3339, freshness.Deadline)
	require.NoError(t, err)
	require.False(t, actualDeadline.After(deadline), "wait cannot renew original deadline")
	stillOriginal, _ := ctx.Deadline()
	require.True(t, stillOriginal.Equal(deadline))
	select {
	case <-receiptB.done:
	case <-ctx.Done():
		t.Fatal("released B did not complete within SAME original bound")
	}
	// Original planned impact stays unmodified, once, after normal B completion.
	impact, err := sharedReceiptJSON(f.server, ctx, 400, "explain_change_impact", map[string]any{"ids": "main.go::Target", "format": "json", "max_bytes": 0, "limit": 100})
	require.NoError(t, err)
	require.NoError(t, sharedReceiptOwnImpact(impact, own))
}
