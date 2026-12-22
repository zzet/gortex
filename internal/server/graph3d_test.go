package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"go.uber.org/zap"
)

func TestGraph3DSnapshotCacheAndFilters(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			var store graph.Store = graph.New()
			if backend == "sqlite" {
				db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, db.Close()) })
				store = db
			}
			store.AddNode(&graph.Node{ID: "a", Name: "A", Kind: graph.KindFunction, RepoPrefix: "one/app", FilePath: "a.go", StartLine: 10})
			store.AddNode(&graph.Node{ID: "b", Name: "B", Kind: graph.KindMethod, RepoPrefix: "two/app"})
			store.AddNode(&graph.Node{ID: "a.go", Kind: graph.KindFile, RepoPrefix: "one/app"})
			store.AddNode(&graph.Node{ID: "external", Kind: graph.KindFunction})
			store.AddEdge(&graph.Edge{From: "a", To: "b", Kind: graph.EdgeCalls, CrossRepo: true})
			store.AddEdge(&graph.Edge{From: "a", To: "external", Kind: graph.EdgeCalls})
			store.AddEdge(&graph.Edge{From: "b", To: "a", Kind: graph.EdgeImports, CrossRepo: true})
			store.AddEdge(&graph.Edge{From: "a.go", To: "b", Kind: graph.EdgeCalls, CrossRepo: true})
			h := NewHandler(nil, store, "test", zap.NewNop())
			get := func(path, etag string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("If-None-Match", etag)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w
			}
			const path = "/v1/graph/3d"
			w := get(path, "")
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var snap graph3DSnapshot
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &snap))
			require.Equal(t, 4, snap.TotalNodes)
			require.Equal(t, 4, snap.TotalEdges)
			require.Len(t, snap.Nodes, 2)
			require.Equal(t, graphPreviewNode{ID: "a", Name: "A", Kind: graph.KindFunction, Repo: "one/app", File: "a.go", Line: 10, Degree: 3}, snap.Nodes[0])
			require.Equal(t, "two/app", snap.Strata.Groups[1].Repo)
			require.Equal(t, []constellationEdge{{0, 1, previewCross | previewCall}, {1, 0, previewCross}}, snap.Galaxies.Edges)
			require.Equal(t, snap.Galaxies.Edges, snap.Strata.Edges)
			require.Equal(t, []constellationEdge{{0, 1, previewCross | previewCall}}, snap.City.Edges)
			require.InDelta(t, 1.3, float64(snap.Strata.Groups[0].Origin[1])/1000, .0005)
			require.InDelta(t, 3, float64(snap.City.Groups[1].Points[0][2])/1000, .0005)

			etag := w.Header().Get("ETag")
			require.NotEmpty(t, etag)
			unchanged := get(path, "W/"+etag)
			require.Equal(t, http.StatusNotModified, unchanged.Code)
			require.Empty(t, unchanged.Body)
			require.Equal(t, http.StatusOK, get("/v1/graph/constellation", etag).Code)
			scoped := get(path+"?repo=one/app&kind=file", etag)
			require.Equal(t, http.StatusOK, scoped.Code)
			var subset graph3DSnapshot
			require.NoError(t, json.Unmarshal(scoped.Body.Bytes(), &subset))
			require.Len(t, subset.Nodes, 1)
			require.Equal(t, "a.go", subset.Nodes[0].ID)
			require.Empty(t, subset.City.Edges)
			require.Empty(t, subset.Strata.Edges)
			require.Equal(t, [3]int{}, subset.Galaxies.Groups[0].Origin)
			require.Equal(t, [3]int{}, subset.City.Groups[0].Origin)

			store.AddNode(&graph.Node{ID: "c", Kind: graph.KindFunction, RepoPrefix: "one/app"})
			h.graphPreview.build <- struct{}{}
			stale := get(path, etag)
			require.Equal(t, http.StatusOK, stale.Code)
			require.Equal(t, "true", stale.Header().Get("X-Gortex-Snapshot-Stale"))
			require.Equal(t, "no-store", stale.Header().Get("Cache-Control"))
			require.Empty(t, stale.Header().Get("ETag"))
			require.Equal(t, http.StatusServiceUnavailable, get(path+"?repo=other", "").Code)
			<-h.graphPreview.build
			// Within the rebuild interval a moved store keeps serving its old
			// entry as stale instead of rebuilding.
			require.Equal(t, "true", get(path, etag).Header().Get("X-Gortex-Snapshot-Stale"))
			withPreviewRebuildInterval(t, 0)
			fresh := get(path, etag)
			require.Equal(t, http.StatusOK, fresh.Code)
			require.NotEqual(t, etag, fresh.Header().Get("ETag"))
			require.Empty(t, fresh.Header().Get("X-Gortex-Snapshot-Stale"))
		})
	}
}

func TestGraph3DSceneCapsAndMembership(t *testing.T) {
	var corpus graphPreviewCorpus
	for repo := range maxGalaxyRepos + 2 {
		for i := range maxGalaxyNodes + 3 {
			corpus.nodes = append(corpus.nodes, graphPreviewNode{
				ID: fmt.Sprintf("%02d/%02d", repo, i), Repo: fmt.Sprintf("repo%02d", repo), Kind: graph.KindFunction,
				Degree: i + 1,
			})
		}
	}
	for i := range maxGalaxyNodes + 3 {
		for j := range maxGalaxyNodes + 3 {
			corpus.edges = append(corpus.edges, constellationEdge{i, j + maxGalaxyNodes + 3, previewCross | previewCall})
		}
	}
	result := buildGraph3D(t.Context(), corpus, nil, nil)
	require.Len(t, result.Nodes, maxGalaxyRepos*maxGalaxyNodes)
	require.Equal(t, "00/82", result.Nodes[0].ID)
	for _, spec := range []struct {
		scene                 graph3DScene
		groups, points, edges int
	}{
		{result.Galaxies, maxGalaxyRepos, maxGalaxyNodes, maxGalaxyEdges},
		{result.Strata, maxStrataRepos, maxStrataNodes, maxStrataEdges},
		{result.City, maxCityRepos, maxCityNodes, maxCityEdges},
	} {
		require.Len(t, spec.scene.Groups, spec.groups)
		require.Len(t, spec.scene.Edges, spec.edges)
		members := make(map[int]bool)
		for _, g := range spec.scene.Groups {
			require.Len(t, g.Points, spec.points)
			for _, p := range g.Points {
				require.False(t, members[p[0]])
				members[p[0]] = true
				require.Equal(t, g.Repo, result.Nodes[p[0]].Repo)
			}
		}
		for _, e := range spec.scene.Edges {
			require.True(t, members[e[0]] && members[e[1]])
		}
	}
	slices.Reverse(corpus.edges)
	require.Equal(t, result, buildGraph3D(t.Context(), corpus, nil, nil))
}
