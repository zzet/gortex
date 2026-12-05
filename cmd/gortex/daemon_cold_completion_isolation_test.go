package main

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestDaemonColdCompletionIsolatesRepositoryFailure(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	t.Setenv("GORTEX_STREAMING_FLUSH", "0")
	base := startupPublicationEnv(t)
	repos := []config.RepoEntry{}
	for _, name := range []string{"a", "b", "c"} {
		repos = append(repos, config.RepoEntry{Name: name, Path: startupPublicationRepo(t, base, name)})
	}
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	state, err := buildDaemonState(logger)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, state.shared.Close()) })
	db, err := sql.Open("sqlite", state.backendPath)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec("CREATE TRIGGER refuse_b_publication BEFORE INSERT ON repo_index_state WHEN NEW.repo_prefix = 'b' BEGIN SELECT RAISE(ABORT,'b publication refused'); END")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	state.configManager.Global().ReplaceRepos(repos)
	require.NoError(t, state.lifecycle.Seed(ctx))
	mw, _ := warmupDaemonStateContext(ctx, state, logger, func() {}, func(context.Context, *indexer.MultiWatcher) error { return nil })
	if mw != nil {
		defer func() { require.NoError(t, mw.Stop()) }()
	}
	require.NoError(t, state.basePublisher.Wait(ctx))
	require.NoError(t, ctx.Err())
	store := state.graph.(*store_sqlite.Store)
	for _, name := range []string{"a", "c"} {
		_, found, err := store.GetRepoIndexState(name)
		require.NoError(t, err)
		assert.True(t, found, "independent completion must commit for %s", name)
	}
	_, found, err := store.GetRepoIndexState("b")
	require.NoError(t, err)
	require.False(t, found)
	assert.Equal(t, []string{"b"}, state.multiIndexer.PendingColdIndexes())
	scheduled := []string{}
	for _, outcome := range state.basePublisher.Outcomes() {
		scheduled = append(scheduled, outcome.RepoPrefix)
	}
	// Owner-only families may decline an actual copy, but each successful owner
	// must receive its initial base job. The failed owner must receive none.
	assert.ElementsMatch(t, []string{"a", "c"}, scheduled)
	failures := logs.FilterMessage("daemon: cold completion remains pending").All()
	require.Len(t, failures, 1)
	require.Contains(t, failures[0].ContextMap()["error"], "b publication refused")
}
