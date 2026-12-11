package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// withGraphDumpLimits lowers the /v1/graph size guard for one test.
func withGraphDumpLimits(t *testing.T, nodes, edges int) {
	t.Helper()
	prevNodes, prevEdges := graphDumpNodeLimit, graphDumpEdgeLimit
	graphDumpNodeLimit, graphDumpEdgeLimit = nodes, edges
	t.Cleanup(func() { graphDumpNodeLimit, graphDumpEdgeLimit = prevNodes, prevEdges })
}

func getGraph(t *testing.T, h *Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

// One size guard applies to scoped and unscoped dumps alike: under the limit
// the documented response, over it a 413 that names the preview endpoints.
func TestGraphDumpSizeGuardAppliesToEveryScope(t *testing.T) {
	for _, target := range []string{"/v1/graph", "/v1/graph?repo=repo"} {
		t.Run(target, func(t *testing.T) {
			h := viewBindingHandler(t, seededGraph(t), nil)
			withGraphDumpLimits(t, 2, 1)
			require.Equal(t, http.StatusOK, getGraph(t, h, target).Code, "at the limit")

			withGraphDumpLimits(t, 1, 1)
			rec := getGraph(t, h, target)
			require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
			require.Contains(t, rec.Body.String(), "/v1/graph/constellation")

			withGraphDumpLimits(t, 2, 0)
			require.Equal(t, http.StatusRequestEntityTooLarge, getGraph(t, h, target).Code, "edge limit")
		})
	}
}

func TestGraphDumpRunsOneAtATime(t *testing.T) {
	h := viewBindingHandler(t, seededGraph(t), nil)
	h.graphDumpSlot <- struct{}{}
	rec := getGraph(t, h, "/v1/graph")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	<-h.graphDumpSlot
	require.Equal(t, http.StatusOK, getGraph(t, h, "/v1/graph").Code)
}

// materializeCountingStore counts the calls that load the whole corpus, on
// top of witnessStore's pinned-or-not record of every read.
type materializeCountingStore struct {
	*witnessStore
	materialized atomic.Int32
}

func (s *materializeCountingStore) AllNodes() []*graph.Node {
	s.materialized.Add(1)
	return s.witnessStore.AllNodes()
}

func (s *materializeCountingStore) AllEdges() []*graph.Edge {
	s.materialized.Add(1)
	return s.witnessStore.AllEdges()
}

// A refused dump releases the pin and materializes nothing. The busy check
// runs before the pin and reads nothing. The size check runs under the pin,
// because the store's counters can fall back to a count over the generation,
// so every read it makes is pinned and none of them loads the corpus.
func TestRefusedGraphDumpsReleaseThePinAndMaterializeNothing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(t *testing.T, h *Handler)
		want      int
		readsNone bool
	}{
		{"too large", func(t *testing.T, _ *Handler) { withGraphDumpLimits(t, 1, 1) }, http.StatusRequestEntityTooLarge, false},
		{"busy", func(_ *testing.T, h *Handler) { h.graphDumpSlot <- struct{}{} }, http.StatusServiceUnavailable, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leases := graphview.NewLeaseManager()
			store := &materializeCountingStore{witnessStore: &witnessStore{Store: seededGraph(t), leases: leases}}
			h := viewBindingHandler(t, store, leases)
			tc.setup(t, h)
			for _, target := range []string{"/v1/graph", "/v1/graph?repo=repo"} {
				rec := getGraph(t, h, target)
				require.Equal(t, tc.want, rec.Code, target)
			}
			require.False(t, leases.InUse(graphview.BaseCorpusGeneration), "a refused dump leaked the base-corpus pin")
			require.Zero(t, store.materialized.Load(), "a refused dump loaded the corpus")
			observations := store.observations()
			if tc.readsNone {
				require.Empty(t, observations, "a busy refusal read the store")
			}
			for i, pinned := range observations {
				require.True(t, pinned, "store read %d ran without the base-corpus pin", i)
			}
		})
	}
}

func openGraphExportStore(t *testing.T) *store_sqlite.Store {
	t.Helper()
	s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph-export.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	s.AddNode(&graph.Node{ID: "a::f", Kind: graph.KindFunction, Name: "f", FilePath: "a/f.go", Language: "go", RepoPrefix: "a"})
	s.AddNode(&graph.Node{ID: "a::g", Kind: graph.KindFunction, Name: "g", FilePath: "a/g.go", Language: "go", RepoPrefix: "a"})
	s.AddNode(&graph.Node{ID: "b::h", Kind: graph.KindFunction, Name: "h", FilePath: "b/h.go", Language: "go", RepoPrefix: "b"})
	s.AddEdge(&graph.Edge{From: "a::f", To: "a::g", Kind: graph.EdgeCalls, FilePath: "a/f.go", Line: 3})
	s.AddEdge(&graph.Edge{From: "a::f", To: "b::h", Kind: graph.EdgeCalls, FilePath: "a/f.go", Line: 4})
	return s
}

// The SQLite store answers a scoped dump from its one-snapshot export with
// the same nodes and edges the in-memory filter keeps.
func TestScopedGraphDumpMatchesTheFilteredDump(t *testing.T) {
	store := openGraphExportStore(t)
	h := viewBindingHandler(t, store, nil)
	rec := getGraph(t, h, "/v1/graph?repo=a")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp GraphResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	var ids []string
	for _, n := range resp.Nodes {
		ids = append(ids, n.ID)
		require.Empty(t, n.QualName)
	}
	sort.Strings(ids)
	require.Equal(t, []string{"a::f", "a::g"}, ids)
	require.Len(t, resp.Edges, 1, "only edges with both endpoints in scope")
	require.Equal(t, "a::g", resp.Edges[0].To)
	require.Equal(t, 3, resp.Edges[0].Line)
	require.Zero(t, resp.Stats.TotalNodes, "scoped dumps report zero stats")
}

// The counters that admit a request can lag the rows (here the store has
// recorded no index pass at all), so the export enforces the limits while it
// reads.
func TestScopedGraphDumpEnforcesTheLimitWhileReading(t *testing.T) {
	store := openGraphExportStore(t)
	h := viewBindingHandler(t, store, nil)
	withGraphDumpLimits(t, 1, 10)
	rec := getGraph(t, h, "/v1/graph?repo=a")
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
}
