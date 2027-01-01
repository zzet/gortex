//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// contractContextFixture is a file the change reads for its definitions,
// pkg/service.py, that states a contract and imports a file the change does
// not reach. extra goes into the function of the file that imports it.
func contractContextFixture(extra, requirements string) map[string]string {
	return map[string]string{
		"pkg/entry.py":     "import os\nimport requests\nfrom pkg.service import serve\n\n\ndef run():\n" + extra + "    return serve(requests.get)\n",
		"pkg/helpers.py":   "def helper(get):\n    return get\n",
		"pkg/service.py":   "import os\nfrom pkg.helpers import helper\n\n\ndef serve(get):\n    os.getenv(\"SERVICE_KEY\")\n    return helper(get)\n",
		"requirements.txt": requirements,
	}
}

// TestAContextFileKeptForItsContractKeepsItsOtherRows pins a file the build
// only reads, and keeps because the base serves no copy of its contract at it.
// Its imports were re-derived without the files they name, so the layer must
// take them from the base.
func TestAContextFileKeptForItsContractKeepsItsOtherRows(t *testing.T) {
	const pinned, bumped = "requests==2.31.0\n", "requests==2.32.0\n"
	service := builderGraphPath(builderRepoPrefix, "pkg/service.py")
	for _, route := range []struct {
		name, maxFiles string
		inMemory       bool
	}{{"in memory", "10000", true}, {"on disk", "0", false}} {
		for _, tc := range []struct {
			name          string
			before, after map[string]string
			noContracts   bool
		}{
			{
				name:   "the changed file held the contract",
				before: contractContextFixture("    os.getenv(\"SERVICE_KEY\")\n", pinned),
				after:  contractContextFixture("", pinned),
			},
			{
				// A daemon keeps such contracts out of its graph rows.
				name:        "the base holds no contracts, a manifest changed",
				before:      contractContextFixture("", pinned),
				after:       contractContextFixture("", bumped),
				noContracts: true,
			},
			{
				name:        "the base holds no contracts, code changed",
				before:      contractContextFixture("", pinned),
				after:       contractContextFixture("    os.getcwd()\n", pinned),
				noContracts: true,
			},
		} {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				t.Setenv("GORTEX_SHADOW_MAX_FILES", route.maxFiles)
				builderIsolateGit(t)
				dir := builderTempDir(t, "repo")
				builderGit(t, dir, "init", "--initial-branch=main")
				commit := func(tree map[string]string) string {
					builderWriteTree(t, dir, tree)
					builderGit(t, dir, "add", "-A")
					builderGit(t, dir, "commit", "-q", "-m", "c")
					return builderGit(t, dir, "rev-parse", "HEAD^{tree}")
				}
				from := commit(tc.before)
				store := builderOpenStore(t, "base")
				builderIndex(t, store, dir)
				if tc.noContracts {
					var ids []string
					for _, node := range store.AllNodes() {
						if node.Kind == graph.KindContract {
							ids = append(ids, node.ID)
						}
					}
					if len(ids) == 0 {
						t.Fatal("the fixture states no contract")
					}
					store.EvictContractNodesByIDs(ids)
				}
				to := commit(tc.after)
				generation, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
					Identity: builderDirtyIdentity(), Base: store, RepoDir: dir, BaseTreeOID: from, TargetTreeOID: to,
					RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
				})
				if err != nil {
					t.Fatal(err)
				}
				if report.ContextHeldInMemory != route.inMemory {
					t.Fatalf("held in memory = %v, want %v", report.ContextHeldInMemory, route.inMemory)
				}
				if !slices.Contains(report.ContextRetainedPaths, service) || !slices.Contains(report.ClosureDeclaredPaths, "pkg/service.py") {
					t.Fatalf("kept context = %v, read only = %v, want %s in both", report.ContextRetainedPaths, report.ClosureDeclaredPaths, service)
				}
				composed := builderComposed(t, store, generation)
				flat := builderOpenStore(t, "flat")
				builderIndex(t, flat, dir)
				assertManifestParity(t, composed, flat)
			})
		}
	}
}
