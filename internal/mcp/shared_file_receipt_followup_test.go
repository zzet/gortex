//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

// Classifier controls use fixed envelopes. The live receipt/edge test below
// separately exercises the registered status and caller reads.
func TestSharedReceiptCallerRefusalEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		edit       func(first, sample, meta map[string]any)
		selected   uint64
	}{
		{"newer_physical", "newer_physical_owner", nil, 20},
		{"newer_physical_in_expected_empty_slot", "newer_physical_owner", func(first, _, _ map[string]any) {
			first["site"], first["decision"] = "publish.expected_owner", "owner_changed"
			first["selected_id"], first["selected_seq"], first["selected_source_seq"] = "nil", 0, 0
		}, 0},
		{"publish_expected_unobserved", "", func(first, _, _ map[string]any) {
			first["site"], first["decision"] = "publish.expected_owner", "owner_changed"
			first["selected_id"], first["selected_seq"], first["selected_source_seq"] = "UNOBSERVED", 0, 0
		}, 0},
		{"expired", "expired_projection_allowance", func(first, _, _ map[string]any) {
			first["current_id"], first["current_seq"], first["current_source_seq"] = "nil", 0, 0
		}, 20},
		{"same_version_read_cow", "", func(first, _, _ map[string]any) {
			first["current_seq"], first["current_source_seq"] = 0, 20
		}, 0},
		{"changed_stamp", "", func(first, _, _ map[string]any) {
			first["decision"] = "stamp_changed"
		}, 0},
		{"suspect_before_with_later_peer", "", func(first, sample, _ map[string]any) {
			first["site"], first["decision"], first["suspect"] = "projection.validation", "suspect_before", true
			first["current_id"] = "UNOBSERVED"
			delete(first, "current_seq")
			delete(first, "current_source_seq")
			sample["site"], sample["decision"] = "recovery.checked_change", "refused"
			sample["selected_source_seq"], sample["current_id"] = 20, "new"
			sample["current_seq"], sample["current_source_seq"] = 21, 21
			sample["shared_remaining_ns"], sample["original_remaining_ns"] = 100, 200
		}, 0},
		{"unknown_nil", "", func(first, sample, _ map[string]any) {
			first["current_id"], first["current_seq"], first["current_source_seq"] = "nil", 0, 0
			sample["shared_remaining_ns"] = "UNOBSERVED"
		}, 0},
		{"caller_expired", "", func(first, sample, _ map[string]any) {
			first["current_id"], first["current_seq"], first["current_source_seq"] = "nil", 0, 0
			sample["original_remaining_ns"] = -1
		}, 0},
		{"false_fresh_tier", "", func(_, _, meta map[string]any) {
			meta["freshness"] = map[string]any{"fresh": true, "graph_freshness": "fresh"}
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := map[string]any{"attempt": 1, "site": "bind.retain", "decision": "owner_before",
				"selected_id": "old", "selected_source_seq": 20, "current_id": "new", "current_seq": 21, "current_source_seq": 21}
			sample := map[string]any{"attempt": 1, "site": "recovery.bind_entry_budget", "decision": "expired",
				"shared_remaining_ns": -10, "original_remaining_ns": 100}
			meta := map[string]any{"freshness": map[string]any{"fresh": true}}
			if tc.edit != nil {
				tc.edit(first, sample, meta)
			}
			meta["gortex_projection_predicate"] = map[string]any{"first_refusal": first, "recovery_samples": []any{sample}}
			refusal := metadataTransientResult(ErrCodeProjectionSuperseded, projectionSuperseded.Error(), "")
			wire := map[string]any{"isError": true, "_meta": meta,
				"content": []any{map[string]any{"type": "text", "text": resultText(refusal)}}}
			raw, err := json.Marshal(wire)
			require.NoError(t, err)
			got, selected, next, wait := sharedReceiptRefusal(raw)
			require.Equal(t, tc.want, got)
			if got != "" {
				require.Equal(t, tc.selected, selected)
				require.JSONEq(t, `{"fresh":true}`, string(wait), "earlier wait outcome remains a separate field")
				if got == "newer_physical_owner" {
					require.Equal(t, uint64(21), next)
				} else {
					require.Zero(t, next)
				}
			}
			wire["isError"] = false
			raw, err = json.Marshal(wire)
			require.NoError(t, err)
			got, _, _, _ = sharedReceiptRefusal(raw)
			require.Empty(t, got, "a success or wrong graph payload cannot qualify as an error")
		})
	}
}

func TestSharedReceiptFollowupVerifiesOriginalReceipt(t *testing.T) {
	selectedProjectionRegistry(t)
	t.Setenv("GORTEX_QUERY_LOG", filepath.Join(t.TempDir(), "query-log.jsonl"))
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	f := newSharedReceiptFixture(t)
	original := &sharedReceiptOffer{agent: 0, ordinal: 0, ticket: make(chan *indexer.MutationTicket, 1)}
	f.edit(original)
	f.observe(original)
	require.NoError(t, original.err)
	identity, ok := f.followupIdentity(original)
	require.True(t, ok)
	peer := &sharedReceiptOffer{agent: 1, ordinal: 0, ticket: make(chan *indexer.MutationTicket, 1)}
	f.edit(peer)
	f.observe(peer)
	require.NoError(t, peer.err)
	peerIdentity, ok := f.followupIdentity(peer)
	require.True(t, ok)
	require.Greater(t, peerIdentity.Commit, identity.Commit)
	require.NotEqual(t, peerIdentity.SHA, identity.SHA)
	// The actual registered status and caller replies still verify the older
	// receipt's own edge after the later physical write has finished.
	evidence := &sharedReceiptFollowup{Original: identity}
	require.NoError(t, f.verifyOwnCaller(original.agent, original.ordinal, time.Now().Add(freshnessDefaultWait), evidence))
	require.NotEmpty(t, evidence.PhysicalSHA256)
	require.Equal(t, peerIdentity.SHA, evidence.PhysicalSHA256)
	require.NotEqual(t, identity.SHA, evidence.PhysicalSHA256)
	require.Positive(t, evidence.ExpectedLine)
	require.ErrorContains(t, sharedReceiptValidateFollowup(evidence.Response, "main.go::Stream0Edit00", evidence.ExpectedLine+1), "differs from the physical source")
	for _, invalid := range []struct {
		freshness map[string]any
		pending   bool // read again once a generation admitted during the read explains it
	}{
		{map[string]any{"graph_freshness": "pending", "fresh": true, "complete": false, "pending_file_count": 1}, false},
		{map[string]any{"graph_freshness": "unknown", "fresh": true, "complete": true, "pending_file_count": 0}, false},
		{map[string]any{"graph_freshness": "pending", "fresh": true, "complete": false, "freshness_scope": "relations",
			"pending_file_count": 1, "pending_files": []string{"main.go"}}, true},
		{map[string]any{"graph_freshness": "failed", "fresh": true, "complete": false, "freshness_scope": "relations",
			"pending_file_count": 1, "pending_files": []string{"main.go"}}, false},
	} {
		var response sharedReceiptResponse
		require.NoError(t, json.Unmarshal(evidence.Response, &response))
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(response.Content[0].Text), &payload))
		payload["freshness"] = invalid.freshness
		reply, err := json.Marshal(payload)
		require.NoError(t, err)
		response.Content[0].Text = string(reply)
		raw, err := json.Marshal(response)
		require.NoError(t, err)
		err = sharedReceiptValidateFollowup(raw, "main.go::Stream0Edit00", evidence.ExpectedLine)
		require.ErrorContains(t, err, "unsupported relations state")
		require.Equal(t, invalid.pending, errors.Is(err, errSharedReceiptFollowupPending), "%v", invalid.freshness)
	}
	evidence.Original.Commit = peerIdentity.Commit
	require.ErrorContains(t, f.verifyOwnCaller(original.agent, original.ordinal, time.Now().Add(freshnessDefaultWait), evidence), "differs from the original receipt")
	t.Logf("real follow-up status and caller verified original commit %d with latest physical commit %d at line %d; caught-up generations %v", identity.Commit, peerIdentity.Commit, evidence.ExpectedLine, evidence.CaughtUp)
}

// A catch-up storm, where every read witnesses another generation, fails
// within the read bound and names the storm. An unexplained pending label still
// fails on its first read, and a single explained retry is still allowed.
func TestSharedReceiptRereadLimit(t *testing.T) {
	pending := fmt.Errorf("%w: main.go is pending", errSharedReceiptFollowupPending)

	reads := 0
	var stop error
	for attempt := 1; stop == nil; attempt++ {
		reads++
		admitted := uint64(attempt * 10)
		stop = sharedReceiptRereadLimit(attempt, pending, admitted, admitted+1)
	}
	require.Equal(t, sharedReceiptFollowupReads, reads)
	require.ErrorContains(t, stop, "kept admitting catch-up generations")
	require.ErrorIs(t, stop, errSharedReceiptFollowupPending)

	stuck := sharedReceiptRereadLimit(1, pending, 7, 7)
	require.ErrorContains(t, stuck, "no generation admitted during its read explains it")
	require.NotContains(t, stuck.Error(), "kept admitting")

	require.NoError(t, sharedReceiptRereadLimit(1, pending, 7, 8))
	require.NoError(t, sharedReceiptRereadLimit(sharedReceiptFollowupReads-1, pending, 7, 8))
}

// Exercise the actual registered refusal and later read for the same original
// offer. Scheduling the transition after the leaf result keeps the original
// freshness wait, deadline, attempt counter, and response checks in production.
func TestSharedReceiptRegisteredRefusalAndVerifiedFollowup(t *testing.T) {
	for _, reason := range []string{"newer_physical_owner", "expired_projection_allowance"} {
		t.Run(reason, func(t *testing.T) {
			selectedProjectionRegistry(t)
			t.Setenv("GORTEX_QUERY_LOG", filepath.Join(t.TempDir(), "query-log.jsonl"))
			t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
			t.Setenv("GORTEX_SEARCH_REFUSAL_EVIDENCE", "1")
			f := newSharedReceiptFixtureWithRetirement(t, false)
			path := filepath.Join(f.root, "main.go")
			retirement := &sourceProjectionRetirement{
				registry: pendingFileProjections,
				backend:  f.server.graph.(*projectionRetirementCoreOnlyStore).Store.(projectionStore),
				key:      pathkey.MutationKey(path),
			}
			watcher, ok := f.server.currentWatcher().(*sharedReceiptWatcher)
			require.True(t, ok)
			// Native invalidation must not race the controlled first-response
			// transition. For the owner fence this isolates B's real physical
			// publish; for both reasons it keeps a late notification of the
			// edit's own write from marking A suspect inside its first read.
			// The held events are replayed once the first reply is captured.
			releaseSourceEvents := holdSharedReceiptFixtureSourceEvents(t, watcher, retirement.registry, path)
			original := &sharedReceiptOffer{agent: 0, ordinal: 0, population: "loaded", ticket: make(chan *indexer.MutationTicket, 1)}
			f.edit(original)
			require.NoError(t, original.err)
			ackOwner := liveEntry(pendingFileProjections, path)
			require.NotNil(t, ackOwner)
			require.Positive(t, ackOwner.sourceCommitSeq)
			// The edit's own write produces native source notifications, and
			// their delivery is asynchronous: on some platforms one lands
			// while the first caller read is already selecting the ACK owner.
			// Deliver exactly one there, through the callback a native event
			// uses. The checked-read observer runs just before the read tests
			// the owner for suspicion; the next watcher tier lookup on the
			// request path is the caught-up retirement check, after that test
			// and before the owner is retained.
			var injected atomic.Int32
			lateSourceEvent := checkedProjectionReadObserver(func(_ context.Context, selected *projectionEntry) {
				if selected != ackOwner || selected.suspect.Load() {
					return
				}
				var once sync.Once
				hook := func(tierPath string) {
					if pathkey.MutationKey(tierPath) != ackOwner.key {
						return
					}
					once.Do(func() {
						injected.Add(1)
						watcher.deliverSourceEvent(path)
					})
				}
				watcher.tierHook.CompareAndSwap(nil, &hook)
			})
			var peer *sharedReceiptOffer
			var allowance *projectedSourceAllowance
			var onOwner func(func()) bool
			leaf, ok := f.server.facades.legacy("get_callers")
			require.True(t, ok)
			f.server.addTool(leaf.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
				offer, _ := ctx.Value(sharedReceiptOfferKey{}).(*sharedReceiptOffer)
				if offer != original || allowance != nil {
					return leaf.handler(ctx, req)
				}
				result, err := leaf.handler(context.WithValue(ctx, checkedProjectionReadObserverKey{}, lateSourceEvent), req)
				watcher.tierHook.Store(nil)
				if !onOwner(func() {
					require.NoError(t, err)
					require.NotNil(t, result)
					require.Equal(t, int32(1), injected.Load(), "one native source event must land inside the first read's owner selection; none can if an earlier notification already marked the ACK owner suspect")
					require.False(t, result.IsError, resultText(result))
					require.True(t, f.server.hasRequestProjectionFact(ctx, "main.go"))
					// The real watcher can mark this physical owner suspect. A
					// checked read-built copy can retain the same ACK bytes.
					facts := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
					facts.mu.RLock()
					selected := facts.entries[ackOwner.key]
					facts.mu.RUnlock()
					require.NotNil(t, selected)
					pendingFileProjections.mu.Lock()
					current := pendingFileProjections.snap.Load().entries[ackOwner.key]
					checked := selected.readVersionChecked
					pendingFileProjections.mu.Unlock()
					require.Same(t, selected, current)
					require.Equal(t, ackOwner.sourceCommitSeq, selected.sourceCommitSeq)
					require.Equal(t, ackOwner.contentSHA256, selected.contentSHA256)
					require.True(t, ackOwner.disk.matches(selected.disk))
					if selected != ackOwner {
						require.Zero(t, selected.commitSeq)
						require.True(t, checked)
					}
					allowance, _ = ctx.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance)
					require.NotNil(t, allowance)
					require.Equal(t, int32(1), allowance.attempts.Load())
					outer, bounded := ctx.Deadline()
					require.True(t, bounded)
					require.True(t, allowance.deadline.Before(outer))
					require.True(t, time.Now().Before(allowance.deadline))
					if reason == "newer_physical_owner" {
						var originalACK sharedReceiptStatus
						require.True(t, sharedReceiptDecode(original.content["edit_file"], &originalACK))
						require.Equal(t, original.receipt, originalACK.MutationReceipt)
						require.Equal(t, originalACK.Commit, selected.sourceCommitSeq)
						require.NotEmpty(t, originalACK.SHA)
						require.Equal(t, originalACK.SHA, selected.contentSHA256)
						require.False(t, selected.suspect.Load())

						peer = &sharedReceiptOffer{agent: 1, ordinal: 0, population: "loaded", ticket: make(chan *indexer.MutationTicket, 1)}
						f.edit(peer)
						require.NoError(t, peer.err)
						successor := liveEntry(pendingFileProjections, path)
						require.NotNil(t, successor)
						var peerACK sharedReceiptStatus
						require.True(t, sharedReceiptDecode(peer.content["edit_file"], &peerACK))
						require.Equal(t, peer.receipt, peerACK.MutationReceipt)
						require.Equal(t, peerACK.Commit, successor.commitSeq)
						require.Equal(t, successor.commitSeq, successor.sourceCommitSeq)
						require.Greater(t, successor.commitSeq, selected.sourceCommitSeq)
						require.NotEmpty(t, peerACK.SHA)
						require.Equal(t, peerACK.SHA, successor.contentSHA256)
						require.NotEqual(t, originalACK.SHA, peerACK.SHA)
						require.False(t, selected.suspect.Load())
						return
					}
					retirement.run()
					require.Nil(t, liveEntry(pendingFileProjections, path))
					require.True(t, selected.checkedRetired.Load())
					timer := time.NewTimer(time.Until(allowance.deadline))
					defer timer.Stop()
					<-timer.C
					require.NoError(t, ctx.Err())
				}) {
					return mcplib.NewToolResultError("controlled callback closed"), nil
				}
				return result, err
			})
			_, err := canonicalReadWithOwner(t, func(dispatch func(func()) bool) (*mcplib.CallToolResult, error) {
				onOwner = dispatch
				f.observe(original)
				return nil, nil
			})
			require.NoError(t, err)
			require.NotNil(t, allowance)
			require.Equal(t, int32(1), allowance.attempts.Load())
			first := append(json.RawMessage(nil), original.content["get_callers"]...)
			releaseSourceEvents()
			t.Logf("controlled actual first caller response: %s", first)
			require.Error(t, original.err)
			require.False(t, original.callerExact)
			classified, _, _, _ := sharedReceiptRefusal(first)
			require.Equal(t, reason, classified, "original registered reply: %s", first)
			rows := []*sharedReceiptOffer{original}
			if peer != nil {
				// The newer owner remained pending for A's first response.
				// Release the test-only hold only after its real ticket settles,
				// before performing B's separate source-observation checks.
				commit, found := f.server.mutationCommits.byReceipt(peer.receipt)
				require.True(t, found)
				peerCommit := commit.snapshot()
				value, found := f.server.mutationReceipts.Load(peerCommit.publicationReceipt)
				require.True(t, found)
				publication := value.(*mutationReceipt)
				wait := time.NewTimer(freshnessDefaultWait)
				defer wait.Stop()
				select {
				case <-publication.done:
				case <-wait.C:
					t.Fatal("the actual peer publication did not finish")
				}
				peerOwner := liveEntry(pendingFileProjections, path)
				require.NotNil(t, peerOwner)
				require.Equal(t, peerCommit.CommitSeq, peerOwner.sourceCommitSeq)
				require.Equal(t, 1, retirement.registry.retirePaths(retirement.backend, []string{path}))
				require.Nil(t, liveEntry(pendingFileProjections, path), "the peer's published path must leave the projection cache")
				t.Logf("settled peer projection retired with replay authority=%v", peerOwner.checkedRetired.Load())
				peerEdges := f.server.graph.GetOutEdges("main.go::Stream1Edit00")
				require.Len(t, peerEdges, 1)
				require.Equal(t, "main.go::Target", peerEdges[0].To)
				require.Equal(t, "calls", string(peerEdges[0].Kind))
				f.observe(peer)
				require.NoError(t, peer.err, "peer's original caller envelope: %s", peer.content["get_callers"])
				rows = append(rows, peer)
			}
			require.Nil(t, liveEntry(pendingFileProjections, path))
			f.verifyRefusedCallers(rows)
			require.Equal(t, first, original.content["get_callers"])
			require.Error(t, original.err)
			require.NotNil(t, original.followup)
			later, err := json.Marshal(original.followup)
			require.NoError(t, err)
			t.Logf("controlled original caller follow-up: %s", later)
			require.True(t, original.followup.Verified, "%+v", original.followup)
			require.Equal(t, original.receipt, original.followup.Original.Receipt)
		})
	}
}
