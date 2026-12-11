package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

// reclaimTriggeringPreviewStore wraps a real SQLite store so a test can park a
// preview build inside its node callback and trigger a real WAL reclaim
// (which calls readGate.advance()) while the HTTP request context stays live.
type reclaimTriggeringPreviewStore struct {
	*store_sqlite.Store
	mu     sync.Mutex
	onNode func()
}

func (s *reclaimTriggeringPreviewStore) ReadGraphPreviewTop(ctx context.Context, scope graph.PreviewScope, includeCalls bool, maxNodes, perRepoLimit int, size func(int, int), node func(graph.Node, int), edge func(string, string, int)) error {
	var once sync.Once
	return s.Store.ReadGraphPreviewTop(ctx, scope, includeCalls, maxNodes, perRepoLimit, size, func(n graph.Node, deg int) {
		s.mu.Lock()
		hook := s.onNode
		s.mu.Unlock()
		if hook != nil {
			once.Do(hook)
		}
		node(n, deg)
	}, edge)
}

func TestGraphPreviewWALReclaimCancelReturnsStaleOr503(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "1")
	for _, endpoint := range []string{"/v1/graph/constellation", "/v1/graph/3d"} {
		t.Run(endpoint, func(t *testing.T) {
			raw, err := store_sqlite.Open(filepath.Join(t.TempDir(), "reclaim-http.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, raw.Close()) })
			raw.AddBatch([]*graph.Node{
				{ID: "a/a.go::A", Name: "A", Kind: graph.KindFunction, FilePath: "a/a.go", RepoPrefix: "a"},
				{ID: "b/b.go::B", Name: "B", Kind: graph.KindFunction, FilePath: "b/b.go", RepoPrefix: "b"},
				{
					ID: "a/pad0.go::Pad0", Name: "Pad0", Kind: graph.KindFunction,
					FilePath: "a/pad0.go", RepoPrefix: "a",
					Meta: map[string]any{"payload": strings.Repeat("x", 1024*1024+64*1024)},
				},
			}, []*graph.Edge{
				{From: "a/a.go::A", To: "b/b.go::B", Kind: graph.EdgeCalls, CrossRepo: true},
			})

			wrapped := &reclaimTriggeringPreviewStore{Store: raw}
			h := NewHandler(nil, wrapped, "test", zap.NewNop())

			triggerReclaimInNodeCallback := func() {
				wrapped.mu.Lock()
				wrapped.onNode = func() {
					before := raw.WALReclaimStats().Attempts
					raw.RequestWALReclaim()
					deadline := time.Now().Add(5 * time.Second)
					for raw.WALReclaimStats().Attempts == before && time.Now().Before(deadline) {
						time.Sleep(5 * time.Millisecond)
					}
				}
				wrapped.mu.Unlock()
			}
			clearNodeCallback := func() {
				wrapped.mu.Lock()
				wrapped.onNode = nil
				wrapped.mu.Unlock()
			}

			// 1. No cached preview yet: WAL reclaim canceling the build must return
			// a retryable 503 with Retry-After, never a 500.
			triggerReclaimInNodeCallback()
			rCold := httptest.NewRequest(http.MethodGet, endpoint, nil)
			wCold := httptest.NewRecorder()
			h.ServeHTTP(wCold, rCold)
			require.Equal(t, http.StatusServiceUnavailable, wCold.Code, wCold.Body.String())
			retryAfter, err := strconv.Atoi(wCold.Header().Get("Retry-After"))
			require.NoError(t, err, "503 must carry integer Retry-After header")
			require.Greater(t, retryAfter, 0)
			require.Contains(t, wCold.Header().Get("Access-Control-Expose-Headers"), "Retry-After")
			require.Contains(t, wCold.Body.String(), "repo")
			require.Contains(t, wCold.Body.String(), "kind")

			// 2. Populate cache cleanly without reclaim preemption.
			clearNodeCallback()
			rWarm := httptest.NewRequest(http.MethodGet, endpoint, nil)
			wWarm := httptest.NewRecorder()
			h.ServeHTTP(wWarm, rWarm)
			require.Equal(t, http.StatusOK, wWarm.Code, wWarm.Body.String())
			warmBody := wWarm.Body.String()
			warmETag := wWarm.Header().Get("ETag")
			require.NotEmpty(t, warmETag)

			// 3. Move store (pushing WAL > 1 MiB) and backdate cached entry past
			// rebuild interval so the next request attempts a rebuild; trigger WAL
			// reclaim during that rebuild. Must return last good preview marked
			// stale with Age and scoping hint.
			raw.AddNode(&graph.Node{
				ID: "a/extra.go::Extra", Name: "Extra", Kind: graph.KindFunction,
				FilePath: "a/extra.go", RepoPrefix: "a",
				Meta: map[string]any{"payload": strings.Repeat("y", 1024*1024+64*1024)},
			})
			h.graphPreview.mu.Lock()
			for i := range h.graphPreview.entries {
				h.graphPreview.entries[i].builtAt = time.Now().Add(-75 * time.Second)
			}
			h.graphPreview.mu.Unlock()

			triggerReclaimInNodeCallback()
			rStale := httptest.NewRequest(http.MethodGet, endpoint, nil)
			rStale.Header.Set("If-None-Match", warmETag)
			wStale := httptest.NewRecorder()
			h.ServeHTTP(wStale, rStale)
			require.Equal(t, http.StatusOK, wStale.Code, wStale.Body.String())
			require.Equal(t, warmBody, wStale.Body.String())
			require.Equal(t, "true", wStale.Header().Get("X-Gortex-Snapshot-Stale"))
			require.Equal(t, "no-store", wStale.Header().Get("Cache-Control"))
			require.Empty(t, wStale.Header().Get("ETag"))
			age, err := strconv.Atoi(wStale.Header().Get("Age"))
			require.NoError(t, err, "stale response must carry integer Age header")
			require.GreaterOrEqual(t, age, 70)
			hint := wStale.Header().Get("X-Gortex-Snapshot-Hint")
			require.Contains(t, hint, "repo")
			require.Contains(t, hint, "kind")
			exposed := wStale.Header().Get("Access-Control-Expose-Headers")
			require.Contains(t, exposed, "X-Gortex-Snapshot-Stale")
			require.Contains(t, exposed, "Age")
			require.Contains(t, exposed, "X-Gortex-Snapshot-Hint")
		})
	}
}

// Pin documented backend difference for edges whose target has no node row:
// SQLite counts every stored incident edge in degree and total_edges (keeping
// ranking on covering endpoint indexes), while memory counts only edges with
// both endpoints. Neither backend selects the missing target or emits the edge.
func TestGraphPreviewMissingTargetEdgeDocumentedDifference(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			var g graph.Store = graph.New()
			if backend == "sqlite" {
				s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "missing-target.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, s.Close()) })
				g = s
			}
			g.AddNode(&graph.Node{ID: "a::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "a"})
			g.AddNode(&graph.Node{ID: "a::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "a"})
			g.AddEdge(&graph.Edge{From: "a::A", To: "a::B", Kind: graph.EdgeCalls})
			g.AddEdge(&graph.Edge{From: "a::A", To: "unresolved::missing", Kind: graph.EdgeCalls})

			h := NewHandler(nil, g, "test", zap.NewNop())
			w := constellationRequest(h, "", "")
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var snap constellationSnapshot
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &snap))
			require.Len(t, snap.Nodes, 2)
			require.Len(t, snap.Edges, 1)
			degrees := map[string]int{}
			for _, n := range snap.Nodes {
				degrees[n.ID] = n.Degree
			}
			if backend == "sqlite" {
				require.Equal(t, 2, snap.TotalEdges)
				require.Equal(t, 2, degrees["a::A"])
			} else {
				require.Equal(t, 1, snap.TotalEdges)
				require.Equal(t, 1, degrees["a::A"])
			}
			require.Equal(t, 1, degrees["a::B"])
		})
	}
}
