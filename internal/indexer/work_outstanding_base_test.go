//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

// The tests in this file use only what the base already has, so they compile
// before the work-outstanding records exist and fail there for the behaviour
// they describe: the two interrupted-cold-track resume tests (#670) and the
// missing-freshness-row route are red at the base, and
// TestCleanRestartStillCensusNoop is the guard that stays green on both
// sides. The tests that need the new records live in
// work_outstanding_test.go.

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
)

// Every shadow eviction deletes the freshness row first, so a repository with
// mtimes and no freshness row was cut mid re-track, by this version or by an
// older one that wrote no marker. Today the restart takes the incremental
// route, which keeps whatever the cut left.
func TestMissingIndexStateRoutesFullRetrack(t *testing.T) {
	entry, cm := workTestRepo(t)
	store := openTestSqlite(t)
	prior := workTestSeed(t, store, cm)

	dropIndexStateRow(t, store, "repo")
	_, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.False(t, found)

	result, logs := restartReconcile(t, store, cm, entry, prior)
	route, reason := reconcileRoute(t, logs)
	assert.Equal(t, "full_retrack", route)
	assert.Equal(t, "missing_index_state", reason)
	assert.True(t, result.FullRetrack)
	_, found, err = store.GetRepoIndexState("repo")
	require.NoError(t, err)
	assert.True(t, found, "recovery did not publish a freshness row")
}

// Guard, green before the fix: a clean restart with a freshness row keeps the
// census no-op. It is paired with TestMissingIndexStateRoutesFullRetrack,
// which is red before the fix.
func TestCleanRestartStillCensusNoop(t *testing.T) {
	entry, cm := workTestRepo(t)
	store := openTestSqlite(t)
	prior := workTestSeed(t, store, cm)

	result, logs := restartReconcile(t, store, cm, entry, prior)
	route, reason := reconcileRoute(t, logs)
	assert.Equal(t, "census_noop", route)
	assert.Empty(t, reason)
	assert.False(t, result.FullRetrack)
}

func TestMaybeSeedPendingEnrich_ResumesInterruptedColdTrack_NonGit(t *testing.T) {
	repo := t.TempDir() // deliberately NOT a git repository
	writeFile(t, filepath.Join(repo, "main.go"),
		"package main\n\nfunc main() { helper() }\n\nfunc helper() {}\n")
	store := openTestSqlite(t)

	coldTrackThenDie(t, store, repo, "r", &spyEnrichProvider{})

	spy2 := &spyEnrichProvider{}
	idx2 := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
	idx2.SetRepoPrefix("r")
	idx2.SetRootPath(repo)
	idx2.SetSemanticManager(newSpyManager(spy2))

	assert.True(t, idx2.MaybeSeedPendingEnrich(),
		"an interrupted cold track left enrichment un-run for every file — the restart must resume it")
}

func TestMaybeSeedPendingEnrich_ResumesInterruptedColdTrack_DirtyGit(t *testing.T) {
	repo := commitGitRepo(t)
	store := openTestSqlite(t)

	coldTrackThenDie(t, store, repo, "r", &spyEnrichProvider{})

	// The tree goes dirty before the next start (any uncommitted edit).
	writeFile(t, filepath.Join(repo, "extra.go"), "package main\n\nvar Extra = 1\n")

	spy2 := &spyEnrichProvider{}
	idx2 := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
	idx2.SetRepoPrefix("r")
	idx2.SetRootPath(repo)
	idx2.SetSemanticManager(newSpyManager(spy2))

	assert.True(t, idx2.MaybeSeedPendingEnrich(),
		"a dirty tree must not hide an interrupted cold track — the deferred passes never ran at this store's content")
}
