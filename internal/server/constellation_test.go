package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"go.uber.org/zap"
)

func constellationRequest(h *Handler, suffix, etag string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/v1/graph/constellation"+suffix, nil)
	if etag != "" {
		r.Header.Set("If-None-Match", etag)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestConstellationCacheAndScope(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			var g graph.Store = graph.New()
			if backend == "sqlite" {
				s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, s.Close()) })
				g = s
			}
			g.AddNode(&graph.Node{ID: "a.go::A", Name: "A", Kind: graph.KindFunction, FilePath: "a.go", RepoPrefix: "a", StartLine: 3})
			g.AddNode(&graph.Node{ID: "b.go::B", Name: "B", Kind: graph.KindFunction, FilePath: "b.go", RepoPrefix: "b"})
			g.AddNode(&graph.Node{ID: "a.go", Name: "a.go", Kind: graph.KindFile, FilePath: "a.go", RepoPrefix: "a"})
			g.AddEdge(&graph.Edge{From: "a.go::A", To: "b.go::B", Kind: graph.EdgeCalls, CrossRepo: true})
			h := NewHandler(nil, g, "test", zap.NewNop())
			w := constellationRequest(h, "", "")
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var result constellationSnapshot
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			require.Len(t, result.Nodes, 2)
			require.Equal(t, 3, result.TotalNodes)
			require.Equal(t, 1, result.TotalEdges)
			require.Equal(t, "a.go::A", result.Nodes[0].ID)
			require.Equal(t, 3, result.Nodes[0].Line)
			require.Equal(t, []constellationEdge{{0, 1, 1}}, result.Edges)
			tag := w.Header().Get("ETag")
			require.NotEmpty(t, tag)
			require.Equal(t, http.StatusNotModified, constellationRequest(h, "", "W/"+tag).Code)
			scoped := constellationRequest(h, "?repo=a&kind=file", tag)
			require.Equal(t, http.StatusOK, scoped.Code, scoped.Body.String())
			require.NoError(t, json.Unmarshal(scoped.Body.Bytes(), &result))
			require.Len(t, result.Nodes, 1)
			require.Equal(t, "a.go", result.Nodes[0].ID)
			require.Empty(t, result.Edges)
			g.AddNode(&graph.Node{ID: "a.go::C", Name: "C", Kind: graph.KindFunction, FilePath: "a.go", RepoPrefix: "a"})
			// A concurrent build can return a complete older snapshot, never a 304.
			h.graphPreview.build <- struct{}{}
			stale := constellationRequest(h, "", tag)
			require.Equal(t, http.StatusOK, stale.Code)
			require.Equal(t, "true", stale.Header().Get("X-Gortex-Snapshot-Stale"))
			require.Equal(t, "no-store", stale.Header().Get("Cache-Control"))
			require.Equal(t, http.StatusServiceUnavailable, constellationRequest(h, "?repo=unseen", "").Code)
			<-h.graphPreview.build
			fresh := constellationRequest(h, "", tag)
			require.Equal(t, http.StatusOK, fresh.Code, fresh.Body.String())
			require.Empty(t, fresh.Header().Get("X-Gortex-Snapshot-Stale"))
			require.NotEqual(t, tag, fresh.Header().Get("ETag"))
			require.NoError(t, json.Unmarshal(fresh.Body.Bytes(), &result))
			require.Len(t, result.Nodes, 3)
			require.Equal(t, http.StatusBadRequest, constellationRequest(h, "?kind="+strings.Repeat("a", 4097), "").Code)
			require.Equal(t, http.StatusBadRequest, constellationRequest(h, "?project=no-config", "").Code)
		})
	}
}

func TestConstellationBoundsAndRanks(t *testing.T) {
	g := graph.New()
	for i := range constellationNodeLimit + 50 {
		id := fmt.Sprintf("n%04d", i)
		g.AddNode(&graph.Node{ID: id, Name: id, Kind: graph.KindFunction})
	}
	for i := range 1600 {
		for j := 1; j <= 3; j++ {
			g.AddEdge(&graph.Edge{From: fmt.Sprintf("n%04d", i), To: fmt.Sprintf("n%04d", (i+j)%1600), Kind: graph.EdgeCalls})
		}
	}
	corpus, err := readGraphPreview(t.Context(), g, false)
	require.NoError(t, err)
	s := selectConstellation(t.Context(), corpus, nil, nil)
	require.NoError(t, err)
	require.Len(t, s.Nodes, constellationNodeLimit)
	require.Len(t, s.Edges, constellationEdgeLimit)
	require.Equal(t, 4800, s.TotalEdges)
	require.Equal(t, 6, s.Nodes[0].Degree)
	for _, n := range s.Nodes {
		require.LessOrEqual(t, absCoordinate(n.X), 11000)
		require.LessOrEqual(t, absCoordinate(n.Y), 6500)
	}
	for _, e := range s.Edges {
		require.Less(t, e[0], len(s.Nodes))
		require.Less(t, e[1], len(s.Nodes))
		require.NotEqual(t, e[0], e[1])
	}
	s2 := selectConstellation(t.Context(), corpus, nil, nil)
	require.Equal(t, s, s2)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = readGraphPreview(ctx, g, false)
	require.ErrorIs(t, err, context.Canceled)
}

func absCoordinate(x int) int { return max(x, -x) }
