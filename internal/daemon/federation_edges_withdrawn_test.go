package daemon

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// withdrawableMemoryStore wraps an in-memory *graph.Graph with opt-in
// withdrawal filtering and UnfilteredStore support (mirroring store_sqlite's
// handle semantics while retaining in-memory proxy Stub/Origin/FetchedAt fields).
type withdrawableMemoryStore struct {
	*graph.Graph
	mu              *sync.RWMutex
	withdrawn       map[string]bool
	filterWithdrawn bool
}

func newWithdrawableMemoryStore() *withdrawableMemoryStore {
	return &withdrawableMemoryStore{
		Graph:     graph.New(),
		mu:        &sync.RWMutex{},
		withdrawn: make(map[string]bool),
	}
}

func (s *withdrawableMemoryStore) withdraw(prefix string) func() {
	s.mu.Lock()
	s.withdrawn[prefix] = true
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.withdrawn, prefix)
		s.mu.Unlock()
	}
}

func (s *withdrawableMemoryStore) isExcluded(prefix string) bool {
	if !s.filterWithdrawn || prefix == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.withdrawn[prefix]
}

func (s *withdrawableMemoryStore) WithWithdrawnRepoFilter() graph.Store {
	cp := *s
	cp.filterWithdrawn = true
	return &cp
}

func (s *withdrawableMemoryStore) UnfilteredStore() graph.Store {
	cp := *s
	cp.filterWithdrawn = false
	return &cp
}

func (s *withdrawableMemoryStore) GetNode(id string) *graph.Node {
	n := s.Graph.GetNode(id)
	if n != nil && s.isExcluded(n.RepoPrefix) {
		return nil
	}
	return n
}

func (s *withdrawableMemoryStore) AllNodes() []*graph.Node {
	all := s.Graph.AllNodes()
	if !s.filterWithdrawn {
		return all
	}
	out := make([]*graph.Node, 0, len(all))
	for _, n := range all {
		if n != nil && !s.isExcluded(n.RepoPrefix) {
			out = append(out, n)
		}
	}
	return out
}

// TestProxyHydratorIgnoresLocalRepoWithdrawal verifies that ProxyHydrator is a
// raw maintenance writer: when a remote proxy node's RepoPrefix collides with a
// locally withdrawn repository prefix, Hydrate, budget checks, and EvictRemote
// must read raw rows (never through a withdrawal-filtered handle).
func TestProxyHydratorIgnoresLocalRepoWithdrawal(t *testing.T) {
	const collidingSubgraphJSON = `{"root":{"id":"app/lib/c.go::Helper","kind":"function","name":"Helper","repo_prefix":"app"},` +
		`"nodes":[{"id":"app/lib/d.go::Sub","kind":"function","name":"Sub","repo_prefix":"app"}],` +
		`"edges":[{"from":"app/lib/c.go::Helper","to":"app/lib/d.go::Sub","kind":"calls"}],` +
		`"stats":{"schema_version":1,"truncated":false}}`

	remote := subgraphRemote(t, collidingSubgraphJSON)
	mem := newWithdrawableMemoryStore()

	proxyID := graph.ProxyNodeID("remoteB", "app/lib/c.go::Helper")
	mem.AddNode(&graph.Node{
		ID:         proxyID,
		Kind:       graph.KindFunction,
		Name:       "Helper",
		FilePath:   "app/lib/c.go",
		RepoPrefix: "app",
		Origin:     "remote:remoteB",
		Stub:       true,
	})

	// Locally withdraw "app" — colliding with the remote proxy's RepoPrefix.
	release := mem.withdraw("app")
	defer release()

	filtered := graph.WithWithdrawnRepoFilter(mem)
	require.Nil(t, filtered.GetNode(proxyID), "filtered serving handle hides colliding repo_prefix")

	// Even when given a filtered handle, NewProxyHydrator must unwrap to raw
	// unfiltered reads/writes.
	h := hydratorFor(filtered, []ServerEntry{{Slug: "remoteB", URL: remote.URL}})

	added, err := h.Hydrate(context.Background(), proxyID)
	require.NoError(t, err)
	assert.Equal(t, 1, added, "Hydrate must read raw proxy rows even when local repo prefix collides with withdrawn prefix")

	subPID := graph.ProxyNodeID("remoteB", "app/lib/d.go::Sub")
	require.NotNil(t, mem.GetNode(subPID), "neighbour proxy node must be minted")
	require.False(t, mem.GetNode(proxyID).FetchedAt.IsZero(), "root proxy FetchedAt must be refreshed")

	// A second Hydrate while still fresh must be a no-op (must see the already-hydrated edges).
	added2, err := h.Hydrate(context.Background(), proxyID)
	require.NoError(t, err)
	assert.Equal(t, 0, added2, "fresh ring must be detected on raw handle instead of re-hydrating")

	// EvictRemote must still find and mark stale all proxies for remoteB while "app" is withdrawn.
	evicted := h.EvictRemote("remoteB")
	assert.Equal(t, 2, evicted, "EvictRemote must scan raw AllNodes so proxies colliding with withdrawn local prefixes are not leaked")
	assert.True(t, mem.GetNode(proxyID).FetchedAt.IsZero())
	assert.True(t, mem.GetNode(subPID).FetchedAt.IsZero())

	// Also verify against a real SQLite store that NewProxyHydrator unwraps a
	// filtered *store_sqlite.Store to an unfiltered handle.
	sqliteStore, err := store_sqlite.Open(filepath.Join(t.TempDir(), "fed-withdrawn.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqliteStore.Close() })
	sqliteStore.AddNode(&graph.Node{
		ID: proxyID, Kind: graph.KindFunction, Name: "Helper", FilePath: "app/lib/c.go", RepoPrefix: "app",
	})
	relSQLite := sqliteStore.WithdrawRepoPrefix("app")
	defer relSQLite()

	hSQLite := hydratorFor(graph.WithWithdrawnRepoFilter(sqliteStore), nil)
	sqlHandle, ok := hSQLite.graph.(*store_sqlite.Store)
	require.True(t, ok)
	assert.False(t, sqlHandle.IsWithdrawnFiltered(), "ProxyHydrator must hold an unfiltered SQLite handle")
	assert.NotNil(t, hSQLite.graph.GetNode(proxyID), "ProxyHydrator SQLite handle must read raw rows while prefix is withdrawn")
}
