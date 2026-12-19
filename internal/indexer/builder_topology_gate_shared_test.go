package indexer

import (
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// topologyGateFixture is one repository at two committed states, with the
// first already indexed into the base corpus.
type topologyGateFixture struct {
	store      *store_sqlite.Store
	dir        string
	baseTree   string
	targetTree string
	commitOID  string
}

func newTopologyGateFixture(t *testing.T) *topologyGateFixture {
	t.Helper()
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, builderTreeA())
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "A")
	baseTree := builderGit(t, dir, "rev-parse", "HEAD^{tree}")

	store := builderOpenStore(t, "base")
	builderIndex(t, store, dir)

	builderWriteTree(t, dir, builderTreeB())
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "B")

	return &topologyGateFixture{
		store:      store,
		dir:        dir,
		baseTree:   baseTree,
		targetTree: builderGit(t, dir, "rev-parse", "HEAD^{tree}"),
		commitOID:  builderGit(t, dir, "rev-parse", "HEAD"),
	}
}

func (f *topologyGateFixture) commitLayerRequest() CommitLayerRequest {
	return CommitLayerRequest{
		Identity: GenerationIdentity{
			OwnerKind:           "dedicated_graph",
			GraphID:             "graph-topology-gate",
			LayerID:             "layer-" + f.targetTree,
			CheckoutID:          "checkout-topology-gate",
			ProvenanceCommitOID: f.commitOID,
		},
		Base:          f.store,
		RepoDir:       f.dir,
		BaseTreeOID:   f.baseTree,
		TargetTreeOID: f.targetTree,
		RootPath:      f.dir,
		RepoPrefix:    builderRepoPrefix,
		WorkspaceID:   builderRepoPrefix,
		ProjectID:     builderRepoPrefix,
	}
}
