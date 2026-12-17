package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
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

	// NewHandler opts into withdrawal filtering on its serving handle while
	// leaving the caller's raw store unfiltered.
	h := NewHandler(nil, store, "test", nil)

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

	// Raw store still sees "app".
	require.NotNil(t, store.GetNode("app/main.go::Alpha"))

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

func TestSnapshotCacheDoesNotStackScansOnEpochChange(t *testing.T) {
	var cache snapshotCache[int]
	var epoch atomic.Uint64
	epoch.Store(1)

	var active atomic.Int32
	var maxActive atomic.Int32
	var calls atomic.Int32
	firstStarted := make(chan struct{})
	firstCanceled := make(chan struct{})

	load := func(ctx context.Context) (int, error) {
		n := calls.Add(1)
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)

		if n == 1 {
			close(firstStarted)
			<-ctx.Done()
			close(firstCanceled)
			return 0, ctx.Err()
		}
		return int(epoch.Load()), nil
	}

	type result struct {
		val int
		err error
	}
	ch1 := make(chan result, 1)
	go func() {
		v, _, err := cache.get(context.Background(), nil, time.Minute, epoch.Load, "test", load)
		ch1 <- result{v, err}
	}()

	<-firstStarted
	// Advance epoch while scan #1 is still in flight.
	epoch.Store(2)

	ch2 := make(chan result, 1)
	go func() {
		v, _, err := cache.get(context.Background(), nil, time.Minute, epoch.Load, "test", load)
		ch2 <- result{v, err}
	}()

	select {
	case <-firstCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight scan was not canceled on withdrawal epoch change")
	}

	r1 := <-ch1
	r2 := <-ch2
	require.NoError(t, r1.err)
	require.NoError(t, r2.err)
	assert.Equal(t, 2, r1.val, "earlier waiter must retry and receive post-withdrawal snapshot")
	assert.Equal(t, 2, r2.val)
	assert.Equal(t, int32(1), maxActive.Load(), "replacement scan must wait for canceled scan so full scans never stack")
}

func TestHTTPPinnedReaderSeesWithdrawnRepoWhileNewReaderExcludesIt(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "http-pinned.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "app/main.go::Alpha", Name: "Alpha", Kind: graph.KindFunction, FilePath: "app/main.go", RepoPrefix: "app", Language: "go"},
		{ID: "live/main.go::Beta", Name: "Beta", Kind: graph.KindFunction, FilePath: "live/main.go", RepoPrefix: "live", Language: "go"},
	}, []*graph.Edge{
		{From: "live/main.go::Beta", To: "app/main.go::Alpha", Kind: graph.EdgeCalls, FilePath: "live/main.go", Line: 5, CrossRepo: true},
	}))

	h := NewHandler(nil, store, "test", nil)

	// Simulate direct read admission that admitted both repos BEFORE withdrawal,
	// then withdraw "app" before the handler executes its store read.
	var withdrawAfterAdmit atomic.Bool
	var releaseWithdrawal func()
	h.SetDirectReadAdmission(func(ctx context.Context) (func(), map[string]error, error) {
		if withdrawAfterAdmit.CompareAndSwap(true, false) {
			graphview.ReportAdmittedRepoPrefixes(ctx, []string{"app", "live"})
			releaseWithdrawal = store.WithdrawRepoPrefix("app")
		} else {
			graphview.ReportAdmittedRepoPrefixes(ctx, []string{"live"})
		}
		return func() {}, nil, nil
	})
	t.Cleanup(func() {
		if releaseWithdrawal != nil {
			releaseWithdrawal()
		}
	})

	// Pinned request (admitted before withdrawal) sees both repos on /v1/repos
	// and does NOT pollute the shared repoSnapshot cache.
	withdrawAfterAdmit.Store(true)
	{
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/repos", nil))
		require.Equal(t, http.StatusOK, w.Code)
		var resp struct {
			Repos []repoEntry `json:"repos"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Len(t, resp.Repos, 2, "pinned HTTP reader admitted before withdrawal must keep seeing app")
	}

	// New request admitted AFTER withdrawal sees only "live" on /v1/repos and /v1/stats.
	{
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/repos", nil))
		require.Equal(t, http.StatusOK, w.Code)
		var resp struct {
			Repos []repoEntry `json:"repos"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Len(t, resp.Repos, 1)
		assert.Equal(t, "live", resp.Repos[0].ID)
	}
	{
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/stats", nil))
		require.Equal(t, http.StatusOK, w.Code)
		var resp struct {
			TotalNodes int `json:"total_nodes"`
			TotalEdges int `json:"total_edges"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, 1, resp.TotalNodes)
		assert.Equal(t, 0, resp.TotalEdges)
	}
}
