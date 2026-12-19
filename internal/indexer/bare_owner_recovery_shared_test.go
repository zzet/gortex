package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/testutil/bareowner"
)

type legacyBareFixture struct {
	*lifecycleFixture
	bare, common, target, graphID string
	oldGeneration                 int64
}

// installBareOwnerPublisher gives the fixture the shared publisher that a daemon always runs.
func installBareOwnerPublisher(t *testing.T, f *lifecycleFixture) {
	t.Helper()
	installStartupPublisherRuntime(t, f)
	startupPublisher(t, f)
}

func newLegacyBareFixture(t *testing.T, nested bool) legacyBareFixture {
	t.Helper()
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	git := familyTestGit(t)
	root := familyTestRepo(t, git, filepath.Join(f.dir, "source"), map[string]string{"main.go": "package core\nfunc Native() {}\nfunc Caller() { Native() }\n", "excluded.go": "package core\nfunc Excluded() {}\n"})
	bare := filepath.Join(f.dir, "hub")
	common := bare
	if nested {
		common = filepath.Join(bare, ".git")
	}
	git("", "clone", "-q", "--bare", root, common)
	target := filepath.Join(f.dir, "target")
	git(common, "worktree", "add", "-q", target, "main")
	bare, common, target = pathkey.CanonicalExistingRoot(bare), pathkey.CanonicalExistingRoot(common), pathkey.CanonicalExistingRoot(target)
	writeFile(t, filepath.Join(target, "dirty.go"), "package core\nfunc Dirty() { Native() }\n")
	require.NoError(t, f.cm.Global().AddRepo(config.RepoEntry{Path: bare, Name: "src", Exclude: []string{"excluded.go"}}))
	require.NoError(t, f.cm.Global().Save())
	family := FamilyIDFor(common)
	id := GraphIDFor("src")
	generation := bareowner.SeedPublished(t, f.store, bare, common, family, id, "src")
	f.store.AddNode(&graph.Node{ID: "src:legacy", RepoPrefix: "src", Kind: graph.KindFile, FilePath: "src/legacy.go"})
	installBareOwnerPublisher(t, f)
	return legacyBareFixture{f, bare, common, target, id, generation}
}
