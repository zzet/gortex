//go:build !gortex_indexer_sharded || gortex_indexer_shard1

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

func TestCommitLayerStarvedCompilerWithholdsOnlyMatchingContext(t *testing.T) {
	const callers = 24
	b, req := committedAdmissionFixture(t, callers)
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
			builder, req := committedAdmissionFixture(b, 64)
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
