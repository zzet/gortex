//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
)

// The wrapper's editing-context fast path answers exactly what the filtered
// adjacency answers: never a contract endpoint or an edge the filter hides.
func TestContractCoreEditingContextFiltersHiddenEdges(t *testing.T) {
	store := newContractCoreEditingStore(t)
	kinds := []graph.NodeKind{graph.KindFunction, graph.KindMethod}

	calledBy, calls, imports := editingContextIDs(store.FileEditingContext("repo/a.go", kinds))
	require.ElementsMatch(t, []string{"repo/b.go::G", "repo/api.yaml::C", "repo/d.go::H"}, calledBy)
	require.ElementsMatch(t, []string{"repo/e.go::K", "repo/api.yaml::C"}, calls)
	require.ElementsMatch(t, []string{"repo/z.go", "repo/api.yaml::C"}, imports)

	wrapped := newContractCoreEdges(store, t.Context(), nil)
	fc, ok := fileEditingContextFor(wrapped)
	require.True(t, ok, "the wrapper keeps the fast path of a store that has one")
	res := fc.FileEditingContext("repo/a.go", kinds)
	require.Equal(t, "repo/a.go", res.FileNode.ID)
	require.Len(t, res.Defines, 1)
	calledBy, calls, imports = editingContextIDs(res)
	require.ElementsMatch(t, []string{"repo/b.go::G"}, calledBy)
	require.ElementsMatch(t, []string{"repo/e.go::K"}, calls)
	require.ElementsMatch(t, []string{"repo/z.go"}, imports)

	// A selected reader without the capability keeps the engine walk.
	_, ok = fileEditingContextFor(newContractCoreEdges(struct{ graph.Reader }{store}, t.Context(), nil))
	require.False(t, ok)
}

// contractCoreEditingSpy counts the adjacency reads that tell the batched
// fast path from the engine's per-node caller walk.
type contractCoreEditingSpy struct {
	*store_sqlite.Store
	inEdges, inEdgeBatches int
}

func (s *contractCoreEditingSpy) GetInEdges(id string) []*graph.Edge {
	s.inEdges++
	return s.Store.GetInEdges(id)
}

func (s *contractCoreEditingSpy) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.inEdgeBatches++
	return s.Store.GetInEdgesByNodeIDs(ids)
}

// The scope spy observes the same batched assembly inside its borrowed reader.
func (s *contractCoreEditingSpy) WithFileEditingContextReader(ctx context.Context, fn func(context.Context, graph.FileEditingContextRows) error) error {
	return s.Store.WithFileEditingContextReader(ctx, func(ctx context.Context, rows graph.FileEditingContextRows) error {
		return fn(ctx, &contractCoreEditingRowsSpy{FileEditingContextRows: rows, spy: s})
	})
}

type contractCoreEditingRowsSpy struct {
	graph.FileEditingContextRows
	spy *contractCoreEditingSpy
}

func (r *contractCoreEditingRowsSpy) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	r.spy.inEdgeBatches++
	return r.FileEditingContextRows.GetInEdgesByNodeIDs(ids)
}

// get_editing_context on a primary session takes the fast path under the
// runtime and shows only what the filtered adjacency shows; without the
// runtime the store answers raw.
func TestGetEditingContextUnderContractRuntime(t *testing.T) {
	for _, installed := range []bool{false, true} {
		t.Run(fmt.Sprintf("runtime_installed_%v", installed), func(t *testing.T) {
			store := &contractCoreEditingSpy{Store: newContractCoreEditingStore(t)}
			srv := NewServer(query.NewEngine(store), store, nil, nil, zap.NewNop(), nil)
			if installed {
				installContractCoreKindTestRuntime(t, srv)
			}
			fc, ok := fileEditingContextFor(srv.readerFor(t.Context()))
			require.True(t, ok, "the handler's fast-path probe succeeds")
			if installed {
				require.IsType(t, contractCoreEditingContext{}, fc)
			}
			store.inEdges, store.inEdgeBatches = 0, 0
			out := extractTextResult(t, callTool(t, srv, "get_editing_context", map[string]any{"path": "repo/a.go", "format": "json"}))
			ids := func(key, field string) []string {
				var got []string
				rows, _ := out[key].([]any)
				for _, row := range rows {
					got = append(got, row.(map[string]any)[field].(string))
				}
				return got
			}
			calledBy, calls, imports := ids("called_by", "id"), ids("calls", "id"), ids("imports", "id")
			if installed {
				require.Zero(t, store.inEdges, "the handler walked callers per node instead of taking the fast path")
				require.Equal(t, 1, store.inEdgeBatches, "the fast path reads callers in one batch")
				require.ElementsMatch(t, []string{"repo/b.go::G"}, calledBy)
				require.ElementsMatch(t, []string{"repo/e.go::K"}, calls)
				require.ElementsMatch(t, []string{"repo/z.go"}, imports)
				return
			}
			require.Contains(t, calledBy, "repo/api.yaml::C")
			require.Contains(t, calls, "repo/api.yaml::C")
			require.Contains(t, imports, "repo/api.yaml::C")
		})
	}
}
