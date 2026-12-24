//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"iter"
	"maps"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// impactReadStore calls before ahead of every graph read of a change impact,
// and walk ahead of every edge read of its walk.
type impactReadStore struct {
	*store_sqlite.Store
	before func()
	walk   func()
}

func (s *impactReadStore) GetNode(id string) *graph.Node {
	s.before()
	return s.Store.GetNode(id)
}

func (s *impactReadStore) GetNodeContext(ctx context.Context, id string) (*graph.Node, error) {
	s.before()
	return s.Store.GetNodeContext(ctx, id)
}

func (s *impactReadStore) GetNodesByIDs(ids []string) map[string]*graph.Node {
	s.before()
	return s.Store.GetNodesByIDs(ids)
}

func (s *impactReadStore) GetNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	s.before()
	return s.Store.GetNodesByIDsContext(ctx, ids)
}

func (s *impactReadStore) GetNodeKindsByIDsContext(ctx context.Context, ids []string) (map[string]graph.NodeKindRow, error) {
	s.before()
	return s.Store.GetNodeKindsByIDsContext(ctx, ids)
}

func (s *impactReadStore) GetNodeIDsByKindsContext(ctx context.Context, ids []string, kinds []graph.NodeKind) (map[string]struct{}, error) {
	s.before()
	return s.Store.GetNodeIDsByKindsContext(ctx, ids, kinds)
}

func (s *impactReadStore) GetInEdges(id string) []*graph.Edge {
	s.before()
	return s.Store.GetInEdges(id)
}

func (s *impactReadStore) GetOutEdges(id string) []*graph.Edge {
	s.before()
	return s.Store.GetOutEdges(id)
}

func (s *impactReadStore) NodesByKind(kind graph.NodeKind) iter.Seq[*graph.Node] {
	s.before()
	return s.Store.NodesByKind(kind)
}

func (s *impactReadStore) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	s.before()
	s.walk()
	return s.Store.ReadImpactEdges(ctx, ids, q)
}

// impactLimitFixture answers change impacts whose own 3 s limit runs out at a
// chosen read. It must be used inside a synctest bubble: the slow read sleeps
// on the fake clock.
type impactLimitFixture struct {
	*contractConsumerFixture
	args     map[string]any
	inside   bool // the handler is running
	reads    int
	slowRead int
	slowWalk bool
	loads    int   // registry loads
	loadErr  error // returned by a registry load instead of its rows
}

func newImpactLimitFixture(t *testing.T, withContracts bool, args map[string]any) *impactLimitFixture {
	t.Helper()
	f := &impactLimitFixture{contractConsumerFixture: newContractConsumerFixture(t), args: map[string]any{
		// A symbol with a caller, a type a contract returns, and a removed
		// symbol whose caller still points at it.
		"ids":    "repo/handler.go::Handle,repo/types.go::Response,repo/gone.go::Gone",
		"format": "json",
	}}
	for key, value := range args {
		f.args[key] = value
	}
	f.store.AddBatch(
		[]*graph.Node{{ID: "repo/types.go::Response", Name: "Response", Kind: graph.KindType, FilePath: "repo/types.go", RepoPrefix: "repo", WorkspaceID: "ws", ProjectID: "project"}},
		[]*graph.Edge{{From: "repo/caller.go::InvokeCaller", To: "repo/gone.go::Gone", Kind: graph.EdgeCalls, FilePath: "repo/caller.go"}},
	)
	f.srv.graph = &impactReadStore{Store: f.store, before: f.read, walk: func() {
		if f.slowWalk {
			time.Sleep(4 * time.Second)
		}
	}}
	if withContracts {
		f.publish(t, nil, "", "/current")
		runtime := (&contractRuntimeFake{t: t}).runtime()
		epoch := runtime.InputEpoch
		runtime.InputEpoch = func() uint64 { // sampled as the analysis is opened
			f.read()
			return epoch()
		}
		f.srv.SetContractAnalysisRuntime(runtime)
		f.srv.contractRegistries.load = func(ctx context.Context, reader graph.Reader, opts contracts.RegistryLoadOptions) (*contracts.Registry, error) {
			f.loads++
			f.read()
			if f.loadErr != nil {
				return nil, f.loadErr
			}
			registry, err := contracts.LoadRegistryFromGraphChecked(ctx, reader, opts)
			f.read()
			return registry, err
		}
	}
	return f
}

func (f *impactLimitFixture) read() {
	if !f.inside {
		return
	}
	if f.reads++; f.reads == f.slowRead {
		time.Sleep(4 * time.Second)
	}
}

func (f *impactLimitFixture) impact(ctx context.Context, slowRead int) (*mcplib.CallToolResult, error) {
	f.reads, f.loads, f.slowRead = 0, 0, slowRead
	f.srv.contractRegistries.entries = nil // every request loads its registry
	// Cloned: the request takes required_capabilities out of its arguments.
	return f.request(ctx, "explain_change_impact", maps.Clone(f.args), func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		f.inside = true
		defer func() { f.inside = false }()
		return f.srv.handleEnhancedChangeImpact(ctx, req)
	})
}

// The tool's own limit shortens its answer, whichever read it runs out in:
// the answer is marked partial, and is never the bare deadline error. A call
// that requires contracts is refused instead, with an error it can retry.
func TestChangeImpactLimitAtAnyReadShortensTheAnswer(t *testing.T) {
	// The process-wide idle-heap release would outlive the bubble.
	t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
	for _, test := range []struct {
		name      string
		contracts bool
		args      map[string]any
		refused   bool
	}{
		{name: "core"},
		{name: "optional contracts", contracts: true},
		{name: "required contracts", contracts: true, args: map[string]any{"required_capabilities": []any{"graph.contracts"}}, refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newImpactLimitFixture(t, test.contracts, test.args)
				call := func(slowRead int) (map[string]any, bool) {
					result, err := f.impact(t.Context(), slowRead)
					require.NoError(t, err)
					text := viewResultText(t, result)
					var payload map[string]any
					require.NoError(t, json.Unmarshal([]byte(text), &payload), "limit at read %d: %s", slowRead, text)
					delete(payload, "barrier_wait_ms")
					return payload, result.IsError
				}

				full, refused := call(0)
				require.False(t, refused, "%v", full)
				require.Equal(t, true, full["complete"], "%v", full)
				require.Equal(t, float64(1), full["total_affected"], "%v", full)
				if test.contracts {
					require.Contains(t, full, "contract_impact", "%v", full)
				}

				reads, limited := f.reads, false
				for slowRead := 1; slowRead <= reads; slowRead++ {
					payload, refused := call(slowRead)
					if !limited && reflect.DeepEqual(payload, full) {
						continue // the limit starts after the first reads
					}
					limited = true
					require.Equal(t, test.refused, refused, "limit at read %d of %d: %v", slowRead, reads, payload)
					if refused {
						require.Equal(t, "required_capability_incomplete", payload["error_code"], "limit at read %d of %d: %v", slowRead, reads, payload)
						require.Equal(t, true, payload["retriable"], "limit at read %d of %d: %v", slowRead, reads, payload)
						require.Equal(t, map[string]any{"capability": "graph.contracts", "state": "incomplete", "reason": "deadline_exceeded"},
							payload["data"], "limit at read %d of %d: %v", slowRead, reads, payload)
						continue
					}
					require.Equal(t, true, payload["truncated"], "limit at read %d of %d: %v", slowRead, reads, payload)
					require.Equal(t, false, payload["complete"], "limit at read %d of %d: %v", slowRead, reads, payload)
					require.NotContains(t, payload, "unresolved_ids", "limit at read %d of %d", slowRead, reads)
				}
				require.True(t, limited, "no read ran under the limit")
				again, _ := call(0)
				require.Equal(t, full, again, "a shortened answer changed the next one")
			})
		})
	}
}

// The limit can run out in the walk, before the contract section starts. The
// changed symbol is still known: only what the walk reached is partial.
func TestChangeImpactLimitInTheWalkKeepsTheChangedSymbolKnown(t *testing.T) {
	t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
	synctest.Test(t, func(t *testing.T) {
		f := newImpactLimitFixture(t, true, map[string]any{"ids": "repo/handler.go::Handle"})
		f.slowWalk = true
		result, err := f.impact(t.Context(), 0)
		require.NoError(t, err)
		text := viewResultText(t, result)
		require.False(t, result.IsError, text)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &payload), text)
		require.Zero(t, f.loads, "the contract section was reached")
		require.Equal(t, true, payload["truncated"], text)
		require.Equal(t, false, payload["complete"], text)
		require.NotContains(t, payload, "unresolved_ids", text)
	})
}

// Only the limit is forgiven: analysis that could not be read for another
// reason is still refused, even when the limit has run out as well.
func TestChangeImpactLimitKeepsOtherContractReadFailures(t *testing.T) {
	t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
	synctest.Test(t, func(t *testing.T) {
		f := newImpactLimitFixture(t, true, nil)
		f.loadErr = graph.ErrContractProjectionIncomplete
		result, err := f.impact(t.Context(), 0)
		require.NoError(t, err)
		require.True(t, result.IsError, resultText(result))
		// The failed load is the last read, so the limit runs out inside it.
		result, err = f.impact(t.Context(), f.reads)
		require.NoError(t, err)
		require.True(t, result.IsError, resultText(result))
		require.Contains(t, resultText(result), graph.ErrContractProjectionIncomplete.Error())
	})
}
