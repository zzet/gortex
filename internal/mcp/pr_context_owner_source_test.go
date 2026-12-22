//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"errors"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

// A predecessor contract payload names an owner (movedOwner) that
// a later edit (the rebase) moved away, so the current inputs have no node for
// it. Served as a predecessor, that is staleness, not an integrity failure.

const movedOwner = "repo/old.go::Moved"

// movedOwnerEdge is the payload's owner row for movedOwner on route.
func movedOwnerEdge(route string) *graph.Edge {
	meta := map[string]any{"path": route, "method": "GET", "framework": "test-framework"}
	return &graph.Edge{From: movedOwner, To: "http::GET::" + route, Kind: graph.EdgeProvides, FilePath: "repo/old.go", Meta: map[string]any{
		"contract_owner_repo_prefix": "repo", "contract_owner_workspace": "ws", "contract_owner_project": "project",
		"contract_owner_type": "http", "contract_owner_symbol_id": movedOwner, "contract_owner_meta": meta,
	}}
}

// predecessorWithOwner publishes a cohort whose payloads carry movedOwner's
// owner row, captures its proof, and moves the inputs on so the cohort is a
// predecessor. With present, the core still has movedOwner.
func predecessorWithOwner(t *testing.T, present bool) (*contractConsumerFixture, *indexer.ContractPublishedCohort) {
	t.Helper()
	f := newContractConsumerFixture(t)
	if present {
		f.store.AddNode(&graph.Node{ID: movedOwner, Name: "Moved", Kind: graph.KindFunction, FilePath: "repo/old.go", RepoPrefix: "repo", WorkspaceID: "ws", ProjectID: "project", StartLine: 1, EndLine: 1})
	}
	f.publishRows(t, nil, "", "/before", nil, []*graph.Edge{movedOwnerEdge("/before")})
	proof := capturedConsumerProof(t, f, 1)
	moveConsumerInput(t, f, "pending")
	return f, proof
}

// countRegistryLoads counts the checked registry loads of f's server.
func countRegistryLoads(f *contractConsumerFixture) *int {
	loads := 0
	f.srv.contractRegistries.load = func(ctx context.Context, r graph.Reader, opts contracts.RegistryLoadOptions) (*contracts.Registry, error) {
		loads++
		return contracts.LoadRegistryFromGraphChecked(ctx, r, opts)
	}
	return &loads
}

// Given a predecessor cohort whose owner moved since, when pr_review_context
// runs with ids and default freshness, then it answers core-only with the
// contracts gate pending instead of failing with "contract projection owner
// source missing", and the refused predecessor's leases are released. With
// the owner present, the predecessor serves, and the registry is loaded once
// per repository for the whole request.
func TestPRReviewContextServesCoreWhenPredecessorOwnerMoved(t *testing.T) {
	for _, present := range []bool{false, true} {
		t.Run(map[bool]string{false: "moved", true: "present"}[present], func(t *testing.T) {
			f, proof := predecessorWithOwner(t, present)
			releases := 0
			fake := &contractRuntimeFake{t: t, schedule: scheduledAt(2)}
			fake.acquire = func(context.Context, indexer.ContractActor) (*indexer.ContractPublishedCohort, func(), error) {
				return proof, func() { releases++ }, nil
			}
			f.srv.SetContractAnalysisRuntime(fake.runtime())
			loads := countRegistryLoads(f)
			var status *contractConsumerStatus
			adopted := false
			result, err := f.request(t.Context(), "pr_review_context", map[string]any{"ids": "repo/caller.go::InvokeCaller", "sections": "diff_context", "format": "json"},
				func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
					status = contractConsumerStatusFromContext(ctx)
					binding := contractAnalysisFromContext(ctx)
					require.NoError(t, binding.ensure(ctx))
					adopted = binding.registryDone // the open's load, before any handler read
					return f.srv.handlePRReviewContext(ctx, req)
				})
			require.NoError(t, err)
			text := viewResultText(t, result)
			require.False(t, result.IsError, text)
			require.NotContains(t, text, graph.ErrContractProjectionIncomplete.Error())
			require.NotNil(t, status)
			require.True(t, status.consulted)
			require.False(t, status.fresh)
			require.Equal(t, 1, releases, "the cohort is released once")
			if present {
				require.Equal(t, graphview.StateBuilding, status.state)
				require.Contains(t, text, "contract analysis is from an earlier input")
				require.Equal(t, 2, *loads, "one load per repository, reused by the handler")
				require.True(t, adopted, "the placeholder holds the open's registry load")
				return
			}
			require.False(t, adopted)
			for _, target := range proof.Targets {
				require.False(t, f.srv.materializer.Leases.InUse(target.PayloadGeneration), "the refused predecessor releases its leases")
			}
			require.Equal(t, graphview.StateIncomplete, status.state)
			require.Contains(t, text, "contract analysis has no attachment yet")
		})
	}
}

// Given the same predecessor, when a required consumer's wait ends (the
// contract_consumer_wait.go fallback), then it refuses with the wait refusal
// instead of serving a predecessor that fails later; with the owner present
// it serves the predecessor.
func TestContractWaitFallbackRefusesPredecessorWithMovedOwner(t *testing.T) {
	for _, present := range []bool{false, true} {
		t.Run(map[bool]string{false: "moved", true: "present"}[present], func(t *testing.T) {
			f, proof := predecessorWithOwner(t, present)
			releases := 0
			fake := &contractRuntimeFake{t: t, schedule: scheduledAt(2)}
			fake.waitActor = func(context.Context, indexer.ContractActor, uint64) (indexer.ContractActorStatus, error) {
				return indexer.ContractActorStatus{}, context.DeadlineExceeded
			}
			fake.acquire = func(context.Context, indexer.ContractActor) (*indexer.ContractPublishedCohort, func(), error) {
				return proof, func() { releases++ }, nil
			}
			f.srv.SetContractAnalysisRuntime(fake.runtime())
			ctx, refusal := prepareConsumerForTest(t.Context(), f, requestFreshness{}, capabilityRequest{})
			if present {
				require.Nil(t, refusal)
				binding := contractAnalysisFromContext(ctx)
				defer binding.close()
				require.Equal(t, graphview.StateBuilding, contractConsumerStatusFromContext(ctx).state)
				_, err := binding.loadRegistry(ctx)
				require.NoError(t, err)
				return
			}
			require.NotNil(t, refusal)
			require.True(t, refusal.IsError)
			require.Contains(t, viewResultText(t, refusal), "did not become complete")
			require.NotContains(t, viewResultText(t, refusal), graph.ErrContractProjectionIncomplete.Error())
			require.Equal(t, 1, releases)
		})
	}
}

// Given a predecessor cohort that reached the request's arrival (published
// Seq >= the arrival Seq) and names a moved owner, when the required wait
// ends through its fallback (the actor wait fails after the publish), then
// the cohort is served as the current analysis and its registry read refuses
// with the owner-source error, not the fallback's cause.
func TestContractWaitFallbackAtArrivalKeepsOwnerSourceRefusal(t *testing.T) {
	f := newContractConsumerFixture(t)
	moveConsumerInput(t, f, "arrival")
	var proof *indexer.ContractPublishedCohort
	fake := &contractRuntimeFake{t: t, schedule: scheduledAt(9)}
	fake.waitActor = func(context.Context, indexer.ContractActor, uint64) (indexer.ContractActorStatus, error) {
		f.publishRows(t, nil, "", "/arrival", nil, []*graph.Edge{movedOwnerEdge("/arrival")})
		proof = capturedConsumerProof(t, f, 9)
		moveConsumerInput(t, f, "third")
		return indexer.ContractActorStatus{}, errors.New("actor wait interrupted")
	}
	fake.acquire = func(context.Context, indexer.ContractActor) (*indexer.ContractPublishedCohort, func(), error) {
		return proof, func() {}, nil
	}
	f.srv.SetContractAnalysisRuntime(fake.runtime())
	ctx, refusal := prepareConsumerForTest(t.Context(), f, requestFreshness{}, capabilityRequest{})
	require.Nil(t, refusal, "the arrival cohort is not refused as a stale predecessor")
	binding := contractAnalysisFromContext(ctx)
	require.NotNil(t, binding)
	defer binding.close()
	require.Equal(t, graphview.StateComplete, contractConsumerStatusFromContext(ctx).state)
	_, err := binding.loadRegistry(ctx)
	require.ErrorIs(t, err, graph.ErrContractOwnerSourceMissing)
	require.ErrorContains(t, err, "contract projection owner source missing")
}
