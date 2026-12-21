//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/semantic"
)

// TestSeedPendingEnrichAll_ForceEnvCountsCompleteRepos: GORTEX_WARMUP_FORCE_ENRICH=1
// re-runs enrichment for every repo, including one whose completion marker
// already records the current HEAD on a clean tree. The daemon warmup drains
// the deferred passes only when a file changed or the seeder reports a repo
// that will enrich, so the seeder has to count such a repo. Without that an
// unchanged restart skips the drain and the override never reaches
// runDeferredEnrich — the one start it exists for.
func TestSeedPendingEnrichAll_ForceEnvCountsCompleteRepos(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
	t.Setenv("GORTEX_WARMUP_FORCE_ENRICH", "")

	store := openTestSqlite(t)
	spy := &spyEnrichProvider{}
	mgr := newSpyManager(spy)

	repo := commitGitRepo(t)
	idx := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("r")
	idx.SetRootPath(repo)
	idx.SetSemanticManager(mgr)

	// A prior process finished this repo's enrichment at the current HEAD.
	sha := repoHead(repo)
	require.NotEmpty(t, sha)
	mgr.RecordRepoEnrichmentComplete(store, "r", sha, false)

	mi := newEmptyMultiIndexer(t, store)
	mi.indexers["r"] = idx

	require.Equal(t, 0, mi.SeedPendingEnrichAll(),
		"without the override a complete, unchanged repo has nothing to enrich")

	t.Setenv("GORTEX_WARMUP_FORCE_ENRICH", "1")
	assert.Equal(t, 1, mi.SeedPendingEnrichAll(),
		"the override enriches every repo, so the seeder must report this one")

	// The drain the warmup now runs reaches the provider.
	mi.runDeferredEnrichPool([]*Indexer{idx})
	assert.Equal(t, []string{"r"}, spy.invoked(),
		"a forced restart must dispatch enrichment for a complete, unchanged repo")
}

// TestMaybeSeedPendingEnrich_ForceEnvStillNeedsProviders: the override forces
// the passes that exist; a repo with no semantic provider still has nothing to
// run, so it must not make the warmup drain for nothing.
func TestMaybeSeedPendingEnrich_ForceEnvStillNeedsProviders(t *testing.T) {
	repo := commitGitRepo(t)
	store := openTestSqlite(t)
	t.Setenv("GORTEX_WARMUP_FORCE_ENRICH", "1")

	idx := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("r")
	idx.SetRootPath(filepath.Clean(repo))
	idx.SetSemanticManager(semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop()))

	assert.False(t, idx.MaybeSeedPendingEnrich())
}
