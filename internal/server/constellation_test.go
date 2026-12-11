package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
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
			// Flags: bit 0 cross-repository, bit 1 call.
			require.Equal(t, []constellationEdge{{0, 1, previewCross | previewCall}}, result.Edges)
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
			// Within the rebuild interval a moved store keeps serving its old
			// entry as stale instead of rebuilding.
			require.Equal(t, "true", constellationRequest(h, "", tag).Header().Get("X-Gortex-Snapshot-Stale"))
			withPreviewRebuildInterval(t, 0)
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
	corpus, err := readGraphPreview(t.Context(), g, graph.PreviewScope{}, false, false)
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
	_, err = readGraphPreview(ctx, g, graph.PreviewScope{}, false, false)
	require.ErrorIs(t, err, context.Canceled)
}

func absCoordinate(x int) int { return max(x, -x) }

func withPreviewRebuildInterval(t *testing.T, d time.Duration) {
	t.Helper()
	prev := graphPreviewRebuildInterval
	graphPreviewRebuildInterval = d
	t.Cleanup(func() { graphPreviewRebuildInterval = prev })
}

// An idle store serves its entry as fresh indefinitely: the rebuild interval
// only limits how often a store that moved rebuilds.
func TestGraphPreviewIdleStoreNeverRebuilds(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "a.go::A", Name: "A", Kind: graph.KindFunction, FilePath: "a.go", RepoPrefix: "a"})
	h := NewHandler(nil, g, "test", zap.NewNop())
	first := constellationRequest(h, "", "")
	require.Equal(t, http.StatusOK, first.Code)
	tag := first.Header().Get("ETag")
	withPreviewRebuildInterval(t, 0)
	// A held build slot would turn any rebuild attempt into a stale answer.
	h.graphPreview.build <- struct{}{}
	defer func() { <-h.graphPreview.build }()
	require.Equal(t, http.StatusNotModified, constellationRequest(h, "", tag).Code)
	again := constellationRequest(h, "", "")
	require.Equal(t, http.StatusOK, again.Code)
	require.Equal(t, tag, again.Header().Get("ETag"))
	require.Empty(t, again.Header().Get("X-Gortex-Snapshot-Stale"))
}

// Excluding a repository narrows an otherwise unscoped preview.
func TestGraphPreviewExcludeRepo(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			var g graph.Store = graph.New()
			if backend == "sqlite" {
				s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, s.Close()) })
				g = s
			}
			g.AddNode(&graph.Node{ID: "a::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "a"})
			g.AddNode(&graph.Node{ID: "b::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "b"})
			g.AddNode(&graph.Node{ID: "c::C", Name: "C", Kind: graph.KindFunction, RepoPrefix: "c"})
			g.AddEdge(&graph.Edge{From: "a::A", To: "c::C", Kind: graph.EdgeCalls, CrossRepo: true})
			h := NewHandler(nil, g, "test", zap.NewNop())
			w := constellationRequest(h, "?exclude_repo=b", "")
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var result constellationSnapshot
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			var ids []string
			for _, n := range result.Nodes {
				ids = append(ids, n.ID)
			}
			require.ElementsMatch(t, []string{"a::A", "c::C"}, ids)
			require.Len(t, result.Edges, 1)
			require.Equal(t, 3, result.TotalNodes, "totals count the corpus before display filters")
		})
	}
}

// Combining repo/project filters with exclude_repo, empty selections, and
// kind-only filters must behave identically on memory and sqlite backends.
func TestGraphPreviewFilterParityAcrossBackends(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfgYAML := "projects:\n  ab:\n    repos:\n      - path: /repos/a\n      - path: /repos/b\n  empty:\n    repos: []\n"
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfgYAML), 0o600))
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			var g graph.Store = graph.New()
			if backend == "sqlite" {
				s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, s.Close()) })
				g = s
			}
			g.AddNode(&graph.Node{ID: "a::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "a"})
			g.AddNode(&graph.Node{ID: "b::B", Name: "B", Kind: graph.KindMethod, RepoPrefix: "b"})
			g.AddNode(&graph.Node{ID: "c::C", Name: "C", Kind: graph.KindFunction, RepoPrefix: "c"})
			g.AddEdge(&graph.Edge{From: "a::A", To: "b::B", Kind: graph.EdgeCalls, CrossRepo: true})
			g.AddEdge(&graph.Edge{From: "b::B", To: "c::C", Kind: graph.EdgeCalls, CrossRepo: true})

			h := NewHandler(nil, g, "test", zap.NewNop())
			h.SetConfigManager(cm)

			cases := []struct {
				name    string
				query   string
				wantIDs []string
			}{
				{name: "repo_and_exclude", query: "?repo=a&repo=b&exclude_repo=a", wantIDs: []string{"b::B"}},
				{name: "project_and_exclude", query: "?project=ab&exclude_repo=a", wantIDs: []string{"b::B"}},
				{name: "repo_excluded_to_empty", query: "?repo=a&exclude_repo=a", wantIDs: nil},
				{name: "empty_project", query: "?project=empty", wantIDs: nil},
				{name: "kind_only", query: "?kind=method", wantIDs: []string{"b::B"}},
				{name: "kind_only_absent", query: "?kind=interface", wantIDs: nil},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					w := constellationRequest(h, tc.query, "")
					require.Equal(t, http.StatusOK, w.Code, w.Body.String())
					var cSnap constellationSnapshot
					require.NoError(t, json.Unmarshal(w.Body.Bytes(), &cSnap))
					var cIDs []string
					for _, n := range cSnap.Nodes {
						cIDs = append(cIDs, n.ID)
					}
					require.ElementsMatch(t, tc.wantIDs, cIDs)
					require.Equal(t, 3, cSnap.TotalNodes)
					require.Equal(t, 2, cSnap.TotalEdges)

					r3 := httptest.NewRequest(http.MethodGet, "/v1/graph/3d"+tc.query, nil)
					w3 := httptest.NewRecorder()
					h.ServeHTTP(w3, r3)
					require.Equal(t, http.StatusOK, w3.Code, w3.Body.String())
					var dSnap graph3DSnapshot
					require.NoError(t, json.Unmarshal(w3.Body.Bytes(), &dSnap))
					var dIDs []string
					for _, n := range dSnap.Nodes {
						dIDs = append(dIDs, n.ID)
					}
					require.ElementsMatch(t, tc.wantIDs, dIDs)
					require.Equal(t, 3, dSnap.TotalNodes)
					require.Equal(t, 2, dSnap.TotalEdges)
				})
			}
		})
	}
}
