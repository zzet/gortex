//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// A newer generation of the same path is queued before the first apply
// returns. The first attempt must hand the repository lane over after that
// apply: re-applying the file and running the resolver tail inside the same
// hold repeats work the queued generation owns, and keeps every other lane
// waiter out meanwhile. The final graph must still be fully resolved.
func TestSupersededPointAttemptReleasesLaneAfterItsApply(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	base := "package main\nfunc Target() {}\n"
	first := base + "func Earlier() { Target() }\n"
	last := first + "func Later() { Target() }\n"
	require.NoError(t, os.WriteFile(path, []byte(base), 0600))
	db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "superseded-hold.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	store := &versionRetryRelationStore{Store: db, entered: make(chan struct{}), release: make(chan struct{})}
	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core)
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	idx := New(store, registry, config.Default().Index, logger)
	idx.resolver.SetLogger(logger)
	idx.SetRepoPrefix("repo") // work may only be parked under a durable per-repository record
	t.Cleanup(idx.Close)
	_, err = idx.Index(root)
	require.NoError(t, err)
	require.NoError(t, idx.IndexFile(path))
	watcher, err := NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 5}, logger)
	require.NoError(t, err)
	require.NoError(t, watcher.Start([]string{t.TempDir()}))
	unblock := sync.OnceFunc(func() { close(store.release) })
	t.Cleanup(func() {
		unblock()
		require.NoError(t, watcher.Stop())
	})

	logs.TakeAll()
	require.NoError(t, os.WriteFile(path, []byte(first), 0600))
	store.armed.Store(true)
	one, err := watcher.EnqueueToolMutation(t.Context(), path)
	require.NoError(t, err)
	select {
	case <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first structural AddBatch was not observed")
	}
	require.NoError(t, os.WriteFile(path, []byte(last), 0600))
	two, err := watcher.EnqueueToolMutation(t.Context(), path)
	require.NoError(t, err)
	unblock()
	for _, ticket := range []*MutationTicket{one, two} {
		require.NoError(t, awaitMutationRetryResult(t, ticket).Err)
	}
	for _, name := range []string{"Earlier", "Later"} {
		edges := db.GetOutEdges("repo/main.go::" + name)
		require.Len(t, edges, 1)
		require.Equal(t, "repo/main.go::Target", edges[0].To, "both calls must end resolved")
		require.False(t, graph.IsUnresolvedTarget(edges[0].To))
	}

	// Each executor call, and so each lane hold, opens with exactly one
	// scoped_discovery phase.
	var applies, resolves []int
	for _, entry := range logs.All() {
		phase, _ := entry.ContextMap()["phase"].(string)
		switch {
		case entry.Message == "indexer: reconcile phase complete" && phase == "scoped_discovery":
			applies, resolves = append(applies, 0), append(resolves, 0)
		case len(applies) == 0:
		case entry.Message == "indexer: reconcile phase complete" && phase == "chunk_graph_apply":
			applies[len(applies)-1]++
		case entry.Message == "resolver: incremental files phases":
			resolves[len(resolves)-1]++
		}
	}
	t.Logf("per hold: applies=%v resolver tails=%v", applies, resolves)
	require.NotEmpty(t, applies)
	require.Equal(t, 1, applies[0], "a superseded hold must not apply the file a second time")
	require.Zero(t, resolves[0], "a superseded hold must leave the resolver tail to the queued generation")
}
