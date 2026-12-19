//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	wire "github.com/gortexhq/gcx-go"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/reach"
)

type impactReadCounts struct {
	batches, inspected, returned int
}

type measuredImpactStore struct {
	*graph.Graph
	walk, dispatch, diagnostic impactReadCounts
	legacy                     int
	unbounded                  bool
	cancelDiagnostic           context.CancelFunc
	failDiagnostic             bool
}

func (s *measuredImpactStore) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if _, ok := ctx.Deadline(); !ok || q.ScanLimit <= 0 || q.ScanLimit > 5000 || q.Limit <= 0 {
		s.unbounded = true
	}
	counts := &s.walk
	switch {
	case q.Accept == nil:
		counts = &s.diagnostic
		if s.cancelDiagnostic != nil {
			s.cancelDiagnostic()
		}
	case q.Outgoing:
		counts = &s.dispatch
	}
	counts.batches++
	if counts == &s.diagnostic && s.failDiagnostic {
		return graph.ImpactEdgeBatch{}, graph.ErrImpactEdgesUnsupported
	}
	batch, err := s.Graph.ReadImpactEdges(ctx, ids, q)
	counts.inspected += batch.Scanned
	for _, edges := range batch.Rows {
		counts.returned += len(edges)
	}
	return batch, err
}

func (s *measuredImpactStore) GetInEdges(id string) []*graph.Edge {
	s.legacy++
	return s.Graph.GetInEdges(id)
}

func (s *measuredImpactStore) GetOutEdges(id string) []*graph.Edge {
	s.legacy++
	return s.Graph.GetOutEdges(id)
}

const measuredImpactSeed = "repo/main.go::Run"

func measuredImpactFixture(hub, published bool) (*Server, *measuredImpactStore) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: measuredImpactSeed, Kind: graph.KindFunction, Name: "Run", FilePath: "repo/main.go", RepoPrefix: "repo"})
	kind, relation := graph.KindParam, graph.EdgeParamOf
	if hub {
		kind, relation = graph.KindFunction, graph.EdgeCalls
	}
	for i := range 1000 {
		id := "repo/main.go::source" + strconv.Itoa(i)
		g.AddNode(&graph.Node{ID: id, Kind: kind, Name: id, FilePath: "repo/main.go", RepoPrefix: "repo"})
		g.AddEdge(&graph.Edge{From: id, To: measuredImpactSeed, Kind: relation, Confidence: 1})
	}
	for i := range 52 {
		g.AddEdge(&graph.Edge{From: measuredImpactSeed, To: "other" + strconv.Itoa(i), Kind: graph.EdgeCalls, Confidence: 1})
	}
	if published {
		reach.BuildIndex(g)
	}
	store := &measuredImpactStore{Graph: g}
	return &Server{graph: store, engine: query.NewEngine(store), session: newSessionState()}, store
}

func TestImpactCachedEmptyBoundsDiagnostics(t *testing.T) {
	srv, store := measuredImpactFixture(false, true)
	d1, d2, d3, hit, status := reach.LookupCached(store, measuredImpactSeed)
	require.True(t, hit)
	require.False(t, status.Truncated)
	require.Empty(t, d1)
	require.Empty(t, d2)
	require.Empty(t, d3)
	text := impactSafetyResponse(t, t.Context(), srv, measuredImpactSeed, "json", true, 0)
	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &result))
	require.Equal(t, "LOW", result["risk"])
	require.EqualValues(t, 0, result["total_affected"])
	require.Equal(t, true, result["complete"])
	require.Contains(t, text, "likely_unused")
	require.Zero(t, store.walk, "a published empty record must not rerun traversal")
	require.Equal(t, 52, store.dispatch.inspected)
	require.Zero(t, store.dispatch.returned)
	require.Equal(t, 1000, store.diagnostic.inspected, "read each binding only once; no outgoing scan needed")
	require.LessOrEqual(t, store.diagnostic.batches, 2)
	require.False(t, store.unbounded)
	require.Zero(t, store.legacy)
}

func TestImpactZeroUnavailableEvidenceWarnsInEveryFormat(t *testing.T) {
	for _, failure := range []string{"cancel", "unsupported"} {
		t.Run(failure, func(t *testing.T) {
			srv, store := measuredImpactFixture(false, true)
			for _, format := range []string{"json", "toon", "gcx"} {
				ctx, cancel := context.WithCancel(t.Context())
				if failure == "cancel" {
					store.cancelDiagnostic = cancel
				} else {
					store.failDiagnostic = true
				}
				text := impactSafetyResponse(t, ctx, srv, measuredImpactSeed, format, true, 0)
				cancel()
				const warning = "zero observed dependents is not proof of zero impact"
				require.Contains(t, text, warning, format)
				require.NotContains(t, text, "likely_unused", format)
				switch format {
				case "json":
					var result map[string]any
					require.NoError(t, json.Unmarshal([]byte(text), &result))
					require.Equal(t, true, result["complete"])
					require.Equal(t, false, result["truncated"])
					require.Equal(t, "LOW", result["risk"])
				case "toon":
					require.Contains(t, text, "complete: true")
					require.Contains(t, text, "truncated: false")
				case "gcx":
					decoder := wire.NewDecoder(strings.NewReader(text))
					_, err := decoder.Header()
					require.NoError(t, err)
					rows, err := decoder.All()
					require.NoError(t, err)
					require.Len(t, rows, 1)
					require.Equal(t, "true", rows[0]["complete"])
					require.Equal(t, "false", rows[0]["truncated"])
					require.Equal(t, "false", rows[0]["lower_bound"])
					require.Contains(t, rows[0]["zero_impact_warning"], warning)
				}
			}
			require.Equal(t, 3, store.diagnostic.batches, "stop at the first failed batch per request")
			require.False(t, store.unbounded)
			require.Zero(t, store.legacy)
		})
	}
}

func TestImpactUndiagnosedDispatchRemainsALowerBound(t *testing.T) {
	srv, store := measuredImpactFixture(false, true)
	// Keep the published zero but withhold bounded outbound adjacency.
	srv.graph = struct{ graph.Store }{store}
	text := impactSafetyResponse(t, t.Context(), srv, measuredImpactSeed, "gcx", false, 1)
	decoder := wire.NewDecoder(strings.NewReader(text))
	_, err := decoder.Header()
	require.NoError(t, err)
	rows, err := decoder.All()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "MEDIUM", rows[0]["risk"])
	require.Equal(t, "false", rows[0]["complete"])
	require.Equal(t, "true", rows[0]["truncated"])
	require.Equal(t, "true", rows[0]["lower_bound"])
	require.Contains(t, rows[0]["zero_impact_warning"], "not proof of zero impact")
	require.Zero(t, store.legacy)
}

func BenchmarkImpactHandler(b *testing.B) {
	for _, shape := range []string{"hub", "noisy-leaf"} {
		for _, mode := range []string{"lazy", "published"} {
			b.Run(shape+"/"+mode, func(b *testing.B) {
				srv, store := measuredImpactFixture(shape == "hub", mode == "published")
				req := makeReq("explain_change_impact", map[string]any{"ids": measuredImpactSeed, "format": "json"})
				b.ReportAllocs()
				for b.Loop() {
					res, err := srv.handleEnhancedChangeImpact(b.Context(), req)
					if err != nil || res.IsError {
						b.Fatalf("impact: %v: %s", err, toolResultText(res))
					}
				}
				for name, counts := range map[string]impactReadCounts{"walk": store.walk, "dispatch": store.dispatch, "zero": store.diagnostic} {
					b.ReportMetric(float64(counts.batches)/float64(b.N), name+"-batches/op")
					b.ReportMetric(float64(counts.inspected)/float64(b.N), name+"-scanned/op")
					b.ReportMetric(float64(counts.returned)/float64(b.N), name+"-returned/op")
				}
			})
		}
	}
}
