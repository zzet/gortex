//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/testutil/hostilegit"
)

// TestIndexerGitProbeRunsNoRepositoryPrograms drives the git probes the
// indexer runs while tracking a checkout (HEAD + dirty provenance, remote
// identity, edit prewarm, committed-content reads) against repositories
// whose own config names a program for every executable git key.
func TestIndexerGitProbeRunsNoRepositoryPrograms(t *testing.T) {
	repo := hostilegit.New(t)
	root, nested := hostilegit.NewNested(t)
	probes := map[string]func(dir string){
		"repoHeadAndDirty": func(dir string) { repoHeadAndDirty(dir) },
		"gitRemoteOrigin":  func(dir string) { _, _ = gitRemoteOrigin(t.Context(), dir) },
		"likelyEditedFiles": func(dir string) {
			likelyEditedFiles(context.Background(), dir)
		},
		"gitHeadCommit": func(dir string) { gitHeadCommit(context.Background(), dir) },
		"gitBlobContent": func(dir string) {
			_, _ = gitBlobContent(dir, "HEAD")(context.Background(), "a.txt")
		},
	}
	for name, probe := range probes {
		t.Run(name, func(t *testing.T) {
			repo.Reset(t)
			repo.Dirty(t)
			probe(repo.Dir)
			repo.RequireNotFired(t, name)

			nested.Reset(t)
			nested.Dirty(t)
			probe(nested.Dir)
			nested.RequireNotFired(t, name+" in a nested repository")
			probe(root)
			nested.RequireNotFired(t, name+" in the tracked root")
		})
	}
}
