package indexer

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// A typed base and a typed sparse pass must agree on unchanged context. An
// untyped comparison retains every caller solely for missing compiler facts.
func TestCommitLayerWithholdsUnchangedTypedContext(t *testing.T) {
	for _, mode := range []string{"shadow", "direct"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "direct" {
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
			}
			builderIsolateGit(t)
			t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
			tree := map[string]string{
				"go.mod":  "module example.com/typedcontext\n\ngo 1.22\n",
				"core.go": "package fixture\nfunc Pivot() int { return 1 }\n",
			}
			for i := range 4 {
				tree[fmt.Sprintf("caller%d.go", i)] = fmt.Sprintf("package fixture\nfunc Caller%d() int {\n total := 0\n%s return total\n}\n", i, strings.Repeat(" total += Pivot()\n", 16))
			}
			repo := builderTempDir(t, "typed-context")
			builderGit(t, repo, "init", "--initial-branch=main")
			builderWriteTree(t, repo, tree)
			builderGit(t, repo, "add", "-A")
			builderGit(t, repo, "commit", "-m", "base")
			baseTree := builderGit(t, repo, "rev-parse", "HEAD^{tree}")
			store := builderOpenStore(t, "typed-context")
			manager := goTypesManager(t)
			builderIndexSemantic(manager)(t, store, repo)
			baseCaller := store.GetNode(builderRepoPrefix + "/caller0.go::Caller0")
			require.NotNil(t, baseCaller)
			require.Equal(t, "go-types", baseCaller.Meta["semantic_source"])
			require.NotEmpty(t, baseCaller.Meta["clone_body"], "exercise parser-only clone transport metadata")

			// The declaration changes, so callers must be re-derived; their own
			// compiler facts and their calls are nevertheless identical at this tree.
			tree["core.go"] = "package fixture\nfunc Pivot(args ...int) int { return 2 }\n"
			builderWriteTree(t, repo, tree)
			builderGit(t, repo, "add", "-A")
			builderGit(t, repo, "commit", "-m", "variadic pivot")
			target := builderGit(t, repo, "rev-parse", "HEAD^{tree}")
			b := builderNewBuilder(store)
			b.Semantic = manager
			id, report, err := b.BuildCommitLayer(context.Background(), CommitLayerRequest{
				Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "graph-fixture", LayerID: "typed-target", CheckoutID: "typed-checkout"},
				Base:     store, RepoDir: repo, RootPath: repo, BaseTreeOID: baseTree, TargetTreeOID: target,
				RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
			})
			require.NoError(t, err)
			require.True(t, report.CommittedTypecheck.Ran, "%+v", report.CommittedTypecheck)
			require.Equal(t, mode == "shadow", report.ContextHeldInMemory)
			require.Contains(t, report.ClosurePaths, "caller0.go")
			for i := range 4 {
				path := fmt.Sprintf("%s/caller%d.go", builderRepoPrefix, i)
				require.Contains(t, report.ContextPaths, path, "identical typed context was persisted: %+v", report.ContextRetainedPaths)
				require.Empty(t, store.AtGeneration(id).GetFileNodes(path))
			}
			flat := builderOpenStore(t, "typed-flat")
			builderIndexSemantic(goTypesManager(t))(t, flat, repo)
			builderAssertReadersAgree(t, builderComposed(t, store, id), flat)
		})
	}
}

func admissionBindingSite() graph.SemanticBindingSite {
	return graph.SemanticBindingSite{RepoPrefix: builderRepoPrefix, FilePath: builderRepoPrefix + "/use.go", Line: 3, Name: "value"}
}

// The signature change pulls unchanged callers into the dependent closure.
// Changed calls back into that context, while Use's source stays the same
// but its local binding changes type. Only the latter needs a replacement.
func committedAdmissionFixture(t testing.TB, callers int, typedBase bool) (*SparseGenerationBuilder, CommitLayerRequest) {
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
	if typedBase {
		b.Semantic = goTypesManager(t)
		builderIndexSemantic(b.Semantic)(t, store, repo)
	} else {
		builderIndex(t, store, repo)
	}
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

func TestCommitLayerStarvedCompilerWithholdsOnlyMatchingContext(t *testing.T) {
	const callers = 24
	b, req := committedAdmissionFixture(t, callers, true)
	site := admissionBindingSite()
	binding := func(reader graph.SemanticBindingTypeReader) string {
		rows, err := reader.SemanticBindingTypes([]graph.SemanticBindingSite{site})
		require.NoError(t, err)
		return rows[site]
	}
	require.Equal(t, "First", binding(b.Store))
	require.Equal(t, "go-types", b.Store.GetNode(builderRepoPrefix + "/caller0.go::Caller0").Meta["semantic_source"])
	release := holdCommittedSlots(t, b)
	shadow := buildAdmissionLayer(t, b, req, "denied-shadow")
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	direct := buildAdmissionLayer(t, b, req, "denied-direct")
	release()
	checkIncompleteAdmission(t, b, shadow, direct, "global cap")
	for i := range callers {
		file := fmt.Sprintf("caller%d.go", i)
		require.Contains(t, shadow.ClosureDependentPaths, file)
		require.Contains(t, shadow.ContextPaths, builderRepoPrefix+"/"+file)
	}
	require.Less(t, shadow.NodeCount, shadow.PassNodeCount/2)
	require.Less(t, shadow.EdgeCount, shadow.PassEdgeCount/2)
	denied := builderComposed(t, b.Store, shadow.GenerationID).(graph.SemanticBindingTypeReader)
	require.Empty(t, binding(denied), "a missing compiler result must not inherit First")

	// A later build gets its own admission. The original published layer
	// must not gain the new binding or claim a retroactive success.
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "10000")
	next := buildAdmissionLayer(t, b, req, "recovered")
	require.True(t, next.CommittedTypecheck.Ran, next.CommittedTypecheck.Reason)
	assertProducerState(t, next, string(graphview.CapSemantic), store_sqlite.ProducerStateComplete, "")
	require.Equal(t, "Second", binding(builderComposed(t, b.Store, next.GenerationID).(graph.SemanticBindingTypeReader)))
	require.Empty(t, binding(denied))
}

func BenchmarkCommitLayerAdmission(b *testing.B) {
	for _, mode := range []string{"admitted", "denied", "denied-then-admitted"} {
		b.Run(mode, func(b *testing.B) {
			builder, req := committedAdmissionFixture(b, 64, true)
			var nodes, edges, wal int64
			var i int
			for b.Loop() {
				i++
				before := builder.Store.WriteMark()
				build := func(label string, admitted bool) {
					r := buildAdmissionLayer(b, builder, req, fmt.Sprintf("%s-%d", label, i))
					require.Equal(b, admitted, r.CommittedTypecheck.Ran, r.CommittedTypecheck.Reason)
					nodes += r.Work.Store.BulkNodeRows
					edges += r.Work.Store.BulkEdgeRows
				}
				if mode != "admitted" {
					release := holdCommittedSlots(b, builder)
					build("denied", false)
					release()
				}
				if mode != "denied" {
					build("admitted", true)
				}
				delta := builder.Store.WriteMark().Since(before)
				require.False(b, delta.WALReset)
				wal += delta.WALBytes()
			}
			b.ReportMetric(float64(nodes)/float64(b.N), "bulk_nodes/op")
			b.ReportMetric(float64(edges)/float64(b.N), "bulk_edges/op")
			b.ReportMetric(float64(wal)/float64(b.N), "wal_bytes/op")
		})
	}
}
