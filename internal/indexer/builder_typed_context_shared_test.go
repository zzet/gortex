package indexer

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func admissionBindingSite() graph.SemanticBindingSite {
	return graph.SemanticBindingSite{RepoPrefix: builderRepoPrefix, FilePath: builderRepoPrefix + "/use.go", Line: 3, Name: "value"}
}

// The signature change pulls unchanged callers into the dependent closure.
// Changed calls back into that context, while Use's source stays the same
// but its local binding changes type. Only the latter needs a replacement.
func committedAdmissionFixture(t testing.TB, callers int) (*SparseGenerationBuilder, CommitLayerRequest) {
	t.Helper()
	builderIsolateGit(t)
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	// Index the base directly so its compiler binding sidecar is present.
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	repo := builderTempDir(t, "admission")
	builderGit(t, repo, "init", "--initial-branch=main")
	tree := map[string]string{
		"go.mod":    "module example.com/admission\n\ngo 1.22\n",
		"core.go":   "package fixture\ntype First struct{}\ntype Second struct{}\nfunc Make() First { return First{} }\nfunc Pivot() int { return 1 }\nfunc Changed() { Helper() }\n",
		"helper.go": "package fixture\nfunc Helper() {}\n",
		"use.go":    "package fixture\nfunc Use() int {\n value := Make()\n _ = value\n return 1\n}\n",
	}
	for i := range callers {
		tree[fmt.Sprintf("caller%d.go", i)] = fmt.Sprintf("package fixture\nfunc Caller%d() int { return Pivot() }\n", i)
	}
	builderWriteTree(t, repo, tree)
	commit := func(message string) string {
		builderGit(t, repo, "add", "-A")
		builderGit(t, repo, "commit", "-m", message)
		return builderGit(t, repo, "rev-parse", "HEAD^{tree}")
	}
	base := commit("base")
	store := builderOpenStore(t, "admission")
	b := builderNewBuilder(store)
	b.Semantic = goTypesManager(t)
	builderIndexSemantic(b.Semantic)(t, store, repo)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "10000")
	tree["core.go"] = strings.NewReplacer(
		"First { return First{}", "Second { return Second{}",
		"Pivot()", "Pivot(args ...int)", "Helper()", "Helper(); Helper()",
	).Replace(tree["core.go"])
	builderWriteTree(t, repo, tree)
	return b, CommitLayerRequest{
		Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "graph-fixture", CheckoutID: "admission-checkout"},
		Base:     store, RepoDir: repo, BaseTreeOID: base, TargetTreeOID: commit("change signatures and caller"),
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	}
}

func holdCommittedSlots(t testing.TB, b *SparseGenerationBuilder) func() {
	t.Helper()
	workspaces := b.Semantic.CheckoutWorkspaces()
	var releases []func()
	for i := range workspaces.Cap() {
		release, ok := workspaces.AcquireCommitted("go", fmt.Sprintf("other-%d", i), nil)
		require.True(t, ok)
		releases = append(releases, release)
	}
	return func() {
		for _, release := range releases {
			release()
		}
	}
}

func buildAdmissionLayer(t testing.TB, b *SparseGenerationBuilder, req CommitLayerRequest, layer string) BuildReport {
	t.Helper()
	req.Identity.LayerID = layer
	_, report, err := b.BuildCommitLayer(t.Context(), req)
	require.NoError(t, err)
	require.False(t, report.Coalesced)
	require.False(t, report.ClosureTruncated)
	require.True(t, report.Work.StoreMeasured)
	return report
}

// Compare to the direct pass under the same provider outcome, not to an
// enriched flat index. A small published layer alone cannot prove sparse writes.
func checkIncompleteAdmission(t *testing.T, b *SparseGenerationBuilder, shadow, direct BuildReport, reason string) {
	t.Helper()
	require.True(t, shadow.ContextHeldInMemory)
	require.False(t, direct.ContextHeldInMemory)
	require.Equal(t, direct.CommittedTypecheck.Reason, shadow.CommittedTypecheck.Reason)
	for _, r := range []BuildReport{shadow, direct} {
		require.False(t, r.CommittedTypecheck.Ran)
		handle := b.Store.AtGeneration(r.GenerationID)
		states, err := handle.ProducerStates()
		require.NoError(t, err)
		require.Contains(t, r.CommittedTypecheck.Reason, reason)
		require.Contains(t, states, store_sqlite.ProducerCompleteness{
			Producer: string(graphview.CapSemantic), State: store_sqlite.ProducerStateIncomplete, Reason: r.CommittedTypecheck.Reason,
		})
		require.Equal(t, handle.NodeCount(), r.NodeCount)
		require.Equal(t, handle.EdgeCount(), r.EdgeCount)
		require.Contains(t, r.ContextRetainedPaths, builderRepoPrefix+"/use.go")
		require.Contains(t, r.ContextPaths, builderRepoPrefix+"/helper.go")
		require.Contains(t, builderCallTargets(handle, builderRepoPrefix+"/core.go::Changed"), builderRepoPrefix+"/helper.go::Helper")
	}
	require.Equal(t, direct.ContextPaths, shadow.ContextPaths)
	require.Equal(t, direct.ContextRetainedPaths, shadow.ContextRetainedPaths)
	require.Equal(t, int64(shadow.NodeCount), shadow.Work.Store.BulkNodeRows)
	require.Equal(t, int64(shadow.EdgeCount), shadow.Work.Store.BulkEdgeRows)
	require.Less(t, shadow.Work.Store.BulkNodeRows, direct.Work.Store.BulkNodeRows)
	require.Less(t, shadow.Work.Store.BulkEdgeRows, direct.Work.Store.BulkEdgeRows)
	builderAssertReadersAgree(t, builderComposed(t, b.Store, shadow.GenerationID), builderComposed(t, b.Store, direct.GenerationID))
}
