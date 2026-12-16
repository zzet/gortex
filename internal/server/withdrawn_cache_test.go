package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestHTTPUnscopedEndpointsInvalidateCacheOnRepoWithdrawal(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "http-withdrawn.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "app/main.go::Alpha", Name: "Alpha", Kind: graph.KindFunction, FilePath: "app/main.go", RepoPrefix: "app", Language: "go"},
		{ID: "app-v2/main.go::Beta", Name: "Beta", Kind: graph.KindFunction, FilePath: "app-v2/main.go", RepoPrefix: "app-v2", Language: "go"},
	}, []*graph.Edge{
		{From: "app-v2/main.go::Beta", To: "app/main.go::Alpha", Kind: graph.EdgeCalls, FilePath: "app-v2/main.go", Line: 5, CrossRepo: true},
	}))

	h := &Handler{graph: store, graphDumpSlot: make(chan struct{}, 1)}

	// Warm all cached HTTP endpoints BEFORE withdrawal.
	for _, path := range []string{"/v1/repos", "/v1/stats", "/v1/graph/constellation", "/v1/graph/3d"} {
		w := httptest.NewRecorder()
		switch path {
		case "/v1/repos":
			h.handleRepos(w, httptest.NewRequest(http.MethodGet, path, nil))
		case "/v1/stats":
			h.handleStats(w, httptest.NewRequest(http.MethodGet, path, nil))
		case "/v1/graph/constellation":
			h.handleConstellation(w, httptest.NewRequest(http.MethodGet, path, nil))
		case "/v1/graph/3d":
			h.handleGraph3D(w, httptest.NewRequest(http.MethodGet, path, nil))
		}
		require.Equal(t, http.StatusOK, w.Code, "warm %s failed: %s", path, w.Body.String())
		if path == "/v1/stats" {
			require.Contains(t, w.Body.String(), `"total_nodes":2`, "pre-withdrawal %s should count both repos", path)
		} else {
			require.Contains(t, w.Body.String(), `"app"`, "pre-withdrawal %s should include app", path)
		}
	}

	release := store.WithdrawRepoPrefix("app")
	defer release()

	// /v1/repos must invalidate immediately and omit "app" while keeping "app-v2".
	{
		w := httptest.NewRecorder()
		h.handleRepos(w, httptest.NewRequest(http.MethodGet, "/v1/repos", nil))
		require.Equal(t, http.StatusOK, w.Code)
		var resp struct {
			Repos []repoEntry `json:"repos"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Len(t, resp.Repos, 1)
		assert.Equal(t, "app-v2", resp.Repos[0].ID)
	}

	// /v1/stats must invalidate immediately and count only live nodes/edges.
	{
		w := httptest.NewRecorder()
		h.handleStats(w, httptest.NewRequest(http.MethodGet, "/v1/stats", nil))
		require.Equal(t, http.StatusOK, w.Code)
		var resp struct {
			TotalNodes int `json:"total_nodes"`
			TotalEdges int `json:"total_edges"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, 1, resp.TotalNodes)
		assert.Equal(t, 0, resp.TotalEdges)
	}

	// /v1/graph/constellation and /v1/graph/3d must not serve stale pre-withdrawal snapshots.
	{
		w := httptest.NewRecorder()
		h.handleConstellation(w, httptest.NewRequest(http.MethodGet, "/v1/graph/constellation", nil))
		require.Equal(t, http.StatusOK, w.Code)
		var resp constellationSnapshot
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Len(t, resp.Nodes, 1)
		assert.Equal(t, "app-v2/main.go::Beta", resp.Nodes[0].ID)
		assert.Empty(t, resp.Edges)
	}
	{
		w := httptest.NewRecorder()
		h.handleGraph3D(w, httptest.NewRequest(http.MethodGet, "/v1/graph/3d", nil))
		require.Equal(t, http.StatusOK, w.Code)
		var resp graph3DSnapshot
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Len(t, resp.Nodes, 1)
		assert.Equal(t, "app-v2/main.go::Beta", resp.Nodes[0].ID)
		assert.Empty(t, resp.Galaxies.Edges)
	}
}
