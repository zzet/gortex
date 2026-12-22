//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/clones"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer/source"
)

// cloneLeakTree is a changed file calling into five context files whose
// functions are large enough to carry a clone signature.
func cloneLeakTree(edited bool) map[string]string {
	body := func(name string, n int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "func %s(x int) int {\n\ttotal := 0\n", name)
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "\tif x > %d {\n\t\ttotal += x * %d\n\t} else {\n\t\ttotal -= %d\n\t}\n", i, i+1, i)
		}
		b.WriteString("\treturn total\n}\n")
		return b.String()
	}
	tree := map[string]string{}
	var calls strings.Builder
	for i := 0; i < 5; i++ {
		name := fmt.Sprintf("Ctx%d", i)
		tree[fmt.Sprintf("ctx%d.go", i)] = "package fixture\n\n" + body(name, 12+i)
		fmt.Fprintf(&calls, "\tsum += %s(%d)\n", name, i)
	}
	extra := ""
	if edited {
		extra = "\tsum++\n"
	}
	tree["changed.go"] = "package fixture\n\nfunc Changed() int {\n\tsum := 0\n" + calls.String() + extra + "\treturn sum\n}\n"
	return tree
}

// TestWithheldContextLeavesNoCloneCorpusRows: the generation's clone corpus
// holds rows only for nodes the generation carries — a withheld context
// file's functions leave their shingle rows behind with them.
func TestWithheldContextLeavesNoCloneCorpusRows(t *testing.T) {
	store := builderOpenStore(t, "clone-leak")
	_, generationID, report := builderContextGeneration(t, store, cloneLeakTree(false), cloneLeakTree(true))
	if len(report.ContextPaths) == 0 {
		t.Fatalf("no context was withheld: %+v", report.ClosurePaths)
	}
	db := parityOpenRaw(t, store)
	orphans := parityRows(t, db, `SELECT c.node_id, '' FROM clone_shingles c WHERE c.repo_prefix = ? AND c.view_gen = ?
		AND NOT EXISTS (SELECT 1 FROM nodes n WHERE n.id = c.node_id AND n.view_gen = c.view_gen)`, generationID)
	all := parityRows(t, db, `SELECT node_id, '' FROM clone_shingles WHERE repo_prefix = ? AND view_gen = ?`, generationID)
	t.Logf("withheld %d paths; clone rows %d, orphaned %d", len(report.ContextPaths), len(all), len(orphans))
	if len(all) == 0 {
		t.Fatal("the generation wrote no clone rows at all; the fixture no longer exercises the corpus")
	}
	if len(orphans) > 0 {
		t.Errorf("the generation's clone corpus holds %d rows for nodes it does not carry: %v", len(orphans), orphans)
	}
}

// memberChainTree is a changed file that reaches a declared method through a
// declared constructor's result type, across three files of one package.
func memberChainTree(edited bool) map[string]string {
	extra := ""
	if edited {
		extra = "\tn++\n"
	}
	return map[string]string{
		"go.mod":   "module example.com/fixture\n\ngo 1.22\n",
		"types.go": "package fixture\n\n// T holds a size.\ntype T struct {\n\tsize int\n}\n\n// Unused is never named by the change.\nfunc Unused() int {\n\treturn 7\n}\n",
		"size.go":  "package fixture\n\n// Size reports the size.\nfunc (t *T) Size() int {\n\treturn t.size\n}\n",
		"new.go":   "package fixture\n\n// New builds a T.\nfunc New() *T {\n\treturn &T{size: 1}\n}\n",
		"use.go":   "package fixture\n\n// Use calls through the constructor's result.\nfunc Use() int {\n\tn := New().Size()\n" + extra + "\treturn n\n}\n",
	}
}

// TestDeclaredContextKeepsCleanIndexParity: a body edit that reaches a
// declared method through a declared constructor's result type reads that
// context, withholds it, and still serves exactly what a clean index serves.
func TestDeclaredContextKeepsCleanIndexParity(t *testing.T) {
	store := builderOpenStore(t, "declared-context")
	repoDir, generationID, report := builderContextGeneration(t, store, memberChainTree(false), memberChainTree(true))
	if len(report.ClosureDeclaredPaths) == 0 {
		t.Fatalf("no declared context was read: closure=%v", report.ClosurePaths)
	}
	assertCleanIndexParity(t, store, generationID, repoDir, "declared-context", true)
}

// The direct pass must not insert the dense clone clique just to delete it.
// Compare the logical pass and the published view to a normal shadow, but
// count actual SQLite writes independently of either final graph.
func TestDirectWithdrawalAvoidsDeclaredCloneClique(t *testing.T) {
	const size = 32
	tree := map[string]string{"helper.go": "package fixture\nfunc Helper() {}\n"}
	var hub strings.Builder
	hub.WriteString("package fixture\nfunc Hub(){\n")
	for i := range size {
		name := fmt.Sprintf("Leaf%03d", i)
		tree[name+".go"] = fmt.Sprintf("package fixture\nfunc %s(){\nHelper()\nHelper()\nHelper()\nHelper()\nHelper()\nHelper()\n}\n", name)
		fmt.Fprintf(&hub, "%s()\n", name)
	}
	tree["hub.go"] = hub.String() + "}\n"
	root := builderTempDir(t, "dense-clones")
	s := builderOpenStore(t, "dense-clones")
	builderWriteTree(t, root, tree)
	builderIndex(t, s, root)
	builderWriteFile(t, root, "hub.go", hub.String()+"Leaf000()\n}\n")
	target, err := source.NewFilesystemSource(root)
	require.NoError(t, err)
	t.Cleanup(func() { _ = target.Close() })
	b := builderNewBuilder(s)
	build := func(name, maxFiles string) (graph.Reader, BuildReport) {
		t.Setenv("GORTEX_SHADOW_MAX_FILES", maxFiles)
		id, report, err := b.Build(t.Context(), BuildRequest{Identity: fastPathGenerationIdentity(name), Base: s, Target: target, RootPath: root, RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix, Changes: []LayerPathChange{{Path: "hub.go", Kind: LayerPathModified}}})
		require.NoError(t, err)
		handle := s.AtGeneration(id)
		require.Equal(t, handle.NodeCount(), report.NodeCount)
		require.Equal(t, handle.EdgeCount(), report.EdgeCount)
		return builderComposed(t, s, id), report
	}
	shadow, ref := build("shadow", "10000")
	require.True(t, ref.ContextHeldInMemory)
	const clique = size * (size - 1)
	require.Greater(t, ref.ContextWithdrawnEdges, clique, "the leaves also contribute calls to Helper")
	require.Len(t, ref.ContextPaths, size)
	var written int
	restore := s.SetBatchWriteHookForTest(func(_, edges int) error { written += edges; return nil })
	defer restore()
	direct, got := build("direct", "0")
	require.False(t, got.ContextHeldInMemory)
	require.Positive(t, written)
	require.Less(t, written, clique, "declared-only pairs must never reach the writer")
	require.Equal(t, int64(written), got.Work.Store.BulkEdgeRows)
	require.Equal(t, ref.ContextPaths, got.ContextPaths)
	require.Equal(t, ref.PassEdgeCount, got.PassEdgeCount)
	require.Equal(t, ref.ContextWithdrawnEdges, got.ContextWithdrawnEdges)
	require.Equal(t, got.PassEdgeCount, got.EdgeCount+got.ContextWithdrawnEdges)
	builderAssertReadersAgree(t, direct, shadow)
}

func TestDeclaredCloneFilteringPreservesBridgesAndRetainedPaths(t *testing.T) {
	s := builderOpenStore(t, "clone-bridges")
	h := builderContextDerivedHandle(t, s)
	node := func(name string) *graph.Node { return deltaWriteSetFn(builderRepoPrefix+"/"+name+".go", name) }
	a, b, c, out, contract, doc := node("a"), node("b"), node("c"), node("out"), node("contract"), node("content")
	canonical := deltaWriteSetFn(contract.FilePath, "route")
	canonical.Kind = graph.KindContract
	section := deltaWriteSetFn(doc.FilePath, "section")
	section.Kind = graph.KindDoc
	section.Meta = map[string]any{"data_class": "content"}
	h.AddBatch([]*graph.Node{a, b, c, out, contract, doc, canonical, section}, nil)
	filter := &declaredCloneFilter{handle: h, declared: map[string]struct{}{"a.go": {}, "b.go": {}, "c.go": {}, "contract.go": {}, "content.go": {}}}
	require.True(t, filter.prepare(t.Context(), h, builderRepoPrefix))
	pairs := []clones.Pair{{A: a.ID, B: b.ID, Similarity: 0.95}, {A: b.ID, B: c.ID, Similarity: 0.95}, {A: b.ID, B: out.ID, Similarity: 0.95}, {A: contract.ID, B: doc.ID, Similarity: 0.95}}
	direct := make(map[[2]string]struct{})
	materializeClonePairs(h, pairs, graph.EdgeSimilarTo, direct, filter)
	diffuseSimilarityEdges(h, pairs, direct, filter)
	// The omitted direct bridge a-b still contributes a-out. A crossing
	// pair retains both directions until normal separation handles it.
	require.True(t, h.EdgeExists(a.ID, out.ID, graph.EdgeSemanticallyRelated, a.FilePath, a.StartLine))
	require.True(t, h.EdgeExists(out.ID, b.ID, graph.EdgeSimilarTo, out.FilePath, out.StartLine))
	require.True(t, h.EdgeExists(b.ID, out.ID, graph.EdgeSimilarTo, b.FilePath, b.StartLine))
	require.True(t, h.EdgeExists(contract.ID, doc.ID, graph.EdgeSimilarTo, contract.FilePath, contract.StartLine))
	require.False(t, h.EdgeExists(a.ID, b.ID, graph.EdgeSimilarTo, a.FilePath, a.StartLine))
	require.False(t, h.EdgeExists(a.ID, c.ID, graph.EdgeSemanticallyRelated, a.FilePath, a.StartLine))
	require.Equal(t, 6, filter.withheld)
}
