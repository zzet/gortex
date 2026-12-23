//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

func TestPendingLinkedContractConsumersDoNotSchedulePrimary(t *testing.T) {
	for _, name := range []string{"required_list", "optional_impact"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GORTEX_QUERY_LOG", filepath.Join(t.TempDir(), "query-log.jsonl"))
			stack := newViewStackWithRepos(t, false)
			srv := stack.srv
			t.Cleanup(func() {
				srv.DrainBackground()
				srv.queryLog.Close()
				require.NoError(t, srv.multiIndexer.Close(context.Background()))
			})

			// A cold but accepted input for this fixture's same repository
			// means the wrong actor really can be scheduled if it is selected.
			const repo = "repo"
			ctx := t.Context()
			current, found, err := stack.store.ContractInputStateContext(ctx, repo, "")
			require.NoError(t, err)
			var previous *graph.ContractInputState
			if found {
				previous = &current
			}
			input := graph.ContractInputState{
				RepoPrefix: repo, InputVersion: "boundary-v1", InputFingerprint: "cold-pending-route", Accepted: true,
			}
			require.NoError(t, stack.store.BeginContractInputMutationContext(ctx, previous, input, nil))
			require.NoError(t, stack.store.AcceptContractInputMutationContext(ctx, input))
			binding, pending, err := srv.openContractConsumerBinding(ctx, nil, "", []string{repo})
			require.Error(t, err, "this fixture has no published contract attachment")
			require.Nil(t, binding)
			require.NotNil(t, pending)
			require.NotNil(t, pending.inputs, "the current primary input really is schedulable")
			require.False(t, pending.stale)

			fake := &contractRuntimeFake{
				t: t,
				schedule: func(_ context.Context, req indexer.ContractScheduleRequest) (indexer.ContractScheduleResult, error) {
					req.Source.Release()
					t.Logf("unexpected contract schedule: checkout=%q repos=%v strict=%t", req.Actor.Checkout, req.Actor.Repos(), req.Strict)
					return indexer.ContractScheduleResult{Result: indexer.ContractScheduled, Actor: req.Actor, ArrivalSeq: 1}, nil
				},
				waitActor: func(context.Context, indexer.ContractActor, uint64) (indexer.ContractActorStatus, error) {
					return indexer.ContractActorStatus{}, errors.New("unexpected contract producer wait during route withdrawal")
				},
			}
			srv.SetContractAnalysisRuntime(fake.runtime())
			fired := moveRouteAfterGate(t, stack, routeWithdrawnAfterGate)

			const session = "pending-linked-contract"
			require.NoError(t, srv.ConnectSession(session, func([]byte) error { return nil }))
			t.Cleanup(func() { srv.DisconnectSession(session) })
			ctx = srv.WithClientSession(WithSessionCWD(WithSessionID(ctx, session), stack.worktreeRoot), session)
			srv.NoteSessionToolPolicy(session, "all", "defer")
			require.NotNil(t, srv.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"pending-linked-contract","version":"1"}}}`)))

			tool := "contracts"
			args := map[string]any{"action": "list", "type": "http", "role": "provider", "format": "json", "max_bytes": 0}
			if name == "optional_impact" {
				tool = "explain_change_impact"
				const changed = "repo/keep.go::Keeper"
				require.NotNil(t, stack.store.GetNode(changed), "use a real same-repository changed symbol")
				args = map[string]any{"ids": changed, "format": "json", "max_bytes": 0}
			}
			result, err := externalVersionRegisteredCall(srv, ctx, 2, tool, args)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Positive(t, fired.Load(), "the linked route must be withdrawn after the real readiness gate")
			route, found, err := stack.store.Catalog().GetCheckoutRoute(ctx, viewTestWorktree)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, store_sqlite.RoutePending, route.State)
			require.Zero(t, route.DirtyGenerationID)
			assert.Zero(t, fake.schedules.Load(), "a pending linked route must not dispatch contract analysis")
			assert.Zero(t, fake.waits.Load(), "a pending linked route must not wait on a contract actor")
			if name == "required_list" {
				require.True(t, result.IsError, viewResultText(t, result))
				require.NotEmpty(t, result.Content)
				primary, ok := result.Content[0].(mcplib.TextContent)
				require.True(t, ok)
				var refusal StructuredError
				require.NoError(t, json.Unmarshal([]byte(primary.Text), &refusal), primary.Text)
				require.Equal(t, ErrorCode(graphview.CodeViewBuilding), refusal.ErrorCode)
				return
			}

			body, err := sharedReceiptJSONBody(result)
			require.NoError(t, err, viewResultText(t, result))
			require.Contains(t, body, "risk", "the real core impact response must remain available")
			require.Contains(t, body, "summary")
			require.NotContains(t, body, "contract_impact")
			rider := resultFreshness(t, result)
			require.Equal(t, viewTestWorktree, rider["checkout_id"])
			require.Equal(t, string(graphview.CodeViewBuilding), rider["fallback_reason"])
			require.Equal(t, false, rider["exact"])
		})
	}
}
