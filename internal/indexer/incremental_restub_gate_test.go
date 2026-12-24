//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// runRestubStage drives the exact production sequence
// commitStructuralIncrementalBatch runs around the restub — prior view ->
// restub -> evict -> AddBatch(fresh payload + carried in-edges) — against a
// write-audited store, and reports the audit plus the carried set.
func runRestubStage(
	t *testing.T,
	prior []*graph.Node,
	fresh []*graph.Node,
	freshEdges []*graph.Edge,
	inEdges []*graph.Edge,
	withExtraction bool,
) (*restubCountingStore, []*graph.Edge) {
	t.Helper()
	st := newRestubCountingStore()
	seed := append([]*graph.Node{restubCallerNode()}, prior...)
	st.AddBatch(seed, inEdges)

	stage := &incrementalBatchStage{graphPath: restubDefPath, priorNodes: prior}
	if withExtraction {
		stage.result = &parser.ExtractionResult{Nodes: fresh, Edges: freshEdges}
	}
	stages := []*incrementalBatchStage{stage}
	view := loadIncrementalPriorView(st, stages)

	carried, _, err := restubIncomingRefsFromView(st, stages, view, nil)
	require.NoError(t, err)

	evictFilesBatched(st, []string{restubDefPath})
	st.AddBatch(fresh, append(append([]*graph.Edge{}, freshEdges...), carried...))
	return st, carried
}

// An unchanged contract must cost ZERO restub rows, and the in-edge must
// still be there afterwards. Both halves are load-bearing: eviction deletes
// every edge incident to a doomed node, so a gate that merely skips the write
// would silently destroy the caller's edge.
func TestRestubFrontierCarriesUnchangedContractInEdges(t *testing.T) {
	prior := []*graph.Node{fnNode("def.go::Foo", "Foo", map[string]any{"signature": "func Foo()"})}
	fresh := []*graph.Node{fnNode("def.go::Foo", "Foo", map[string]any{"signature": "func Foo()"})}
	edge := restubCallEdge("def.go::Foo")

	st, carried := runRestubStage(t, prior, fresh, nil, []*graph.Edge{edge}, true)

	assert.Equal(t, 0, st.restubWrites("Foo"),
		"an unchanged contract must not park its surviving in-edges under a stub")
	require.Len(t, carried, 1, "the unrestubbed in-edge must be carried across the eviction")

	in := incomingCallEdges(t, st, "def.go::Foo")
	require.Len(t, in, 1, "the carried in-edge was lost across evict + AddBatch")
	assert.Equal(t, restubCallerID, in[0].From)
	assert.Equal(t, graph.ResolvedBy(graph.OriginLSPResolved), in[0].Tier,
		"carrying the edge must preserve the resolved tier the restub round trip stashes")
	assert.False(t, graph.HasRestubProvenance(in[0]),
		"a carried edge was never parked, so it must not carry a restub stash")
}

// A signature change still restubs — exactly the affected edge, and the
// carried set stays empty.
func TestRestubFrontierRestubsSignatureChange(t *testing.T) {
	prior := []*graph.Node{fnNode("def.go::Foo", "Foo", map[string]any{"signature": "func Foo()"})}
	fresh := []*graph.Node{fnNode("def.go::Foo", "Foo", map[string]any{"signature": "func Foo(n int)"})}
	edge := restubCallEdge("def.go::Foo")

	st, carried := runRestubStage(t, prior, fresh, nil, []*graph.Edge{edge}, true)

	assert.Equal(t, 1, st.restubWrites("Foo"), "a signature change must restub its in-edges")
	assert.Empty(t, carried)
	assert.Equal(t, graph.UnresolvedMarker+"Foo", edge.To)
	assert.True(t, graph.HasRestubProvenance(edge))
}

// A rename is a removed stable key. The old name's in-edges must be parked so
// the incoming pass can degrade them honestly.
func TestRestubFrontierRestubsRenamedSymbol(t *testing.T) {
	prior := []*graph.Node{fnNode("def.go::Foo", "Foo", nil)}
	fresh := []*graph.Node{fnNode("def.go::Renamed", "Renamed", nil)}
	edge := restubCallEdge("def.go::Foo")

	st, carried := runRestubStage(t, prior, fresh, nil, []*graph.Edge{edge}, true)

	assert.Equal(t, 1, st.restubWrites("Foo"), "a removed symbol must restub its in-edges")
	assert.Empty(t, carried)
}

// The "too eager" direction. stableSymbolKey is line-insensitive on purpose,
// so a body edit above a `name@<line>` definition keeps the key and the shape
// while rewriting the node ID. The in-edge points at the DEAD id, so the
// frontier must restub it anyway.
func TestRestubFrontierRestubsLineShiftedNodeID(t *testing.T) {
	prior := []*graph.Node{{
		ID: "def.go::Owner.member@3", Kind: graph.KindMethod, Name: "Owner.member",
		FilePath: restubDefPath,
	}}
	fresh := []*graph.Node{{
		ID: "def.go::Owner.member@7", Kind: graph.KindMethod, Name: "Owner.member",
		FilePath: restubDefPath,
	}}
	edge := restubCallEdge("def.go::Owner.member@3")

	st, carried := runRestubStage(t, prior, fresh, nil, []*graph.Edge{edge}, true)

	assert.Equal(t, 1, st.restubWrites("*.Owner.member"),
		"an in-edge pointing at a node id the reparse did not reproduce must be restubbed")
	assert.Empty(t, carried)
}

// Visibility is not part of the affected-by shape, but it decides whether a
// referrer in another file may bind here at all.
func TestRestubFrontierRestubsVisibilityChange(t *testing.T) {
	prior := []*graph.Node{fnNode("def.go::Foo", "Foo", map[string]any{"visibility": "public"})}
	fresh := []*graph.Node{fnNode("def.go::Foo", "Foo", map[string]any{"visibility": "private"})}
	edge := restubCallEdge("def.go::Foo")

	st, carried := runRestubStage(t, prior, fresh, nil, []*graph.Edge{edge}, true)

	assert.Equal(t, 1, st.restubWrites("Foo"),
		"a visibility change must restub even though the call-site shape is identical")
	assert.Empty(t, carried)
}

// A newly ADDED definition of the same name is never part of the affected-by
// delta (nothing can hold a stale reference to a symbol that did not exist),
// but it changes the candidate set an existing referrer of that name should be
// re-offered.
func TestRestubFrontierRestubsNewSameNameDefinition(t *testing.T) {
	prior := []*graph.Node{fnNode("def.go::Foo", "Foo", nil)}
	fresh := []*graph.Node{
		fnNode("def.go::Foo", "Foo", nil),
		{ID: "def.go::Foo#type", Kind: graph.KindType, Name: "Foo", FilePath: restubDefPath},
	}
	edge := restubCallEdge("def.go::Foo")

	st, carried := runRestubStage(t, prior, fresh, nil, []*graph.Edge{edge}, true)

	assert.Equal(t, 1, st.restubWrites("Foo"),
		"a second definition of the name must re-open the referrer's binding")
	assert.Empty(t, carried)
}

// The conservative fallback: with no fresh extraction to compare against, the
// frontier cannot be computed and the full restub stands. This is the shape
// evictDeletedFilesBatched relies on — its stages carry priorNodes and no
// result — so the classification itself is asserted, not just its effect.
func TestRestubFrontierConservativeWithoutExtraction(t *testing.T) {
	prior := []*graph.Node{fnNode("def.go::Foo", "Foo", map[string]any{"signature": "func Foo()"})}
	edge := restubCallEdge("def.go::Foo")

	probe := newRestubCountingStore()
	probe.AddBatch(append([]*graph.Node{restubCallerNode()}, prior...), []*graph.Edge{edge})
	stage := &incrementalBatchStage{graphPath: restubDefPath, priorNodes: prior}
	view := loadIncrementalPriorView(probe, []*incrementalBatchStage{stage})
	require.True(t, restubFrontierForStage(stage, view).conservative,
		"a stage with no fresh extraction must classify conservative")

	st, carried := runRestubStage(t, prior, nil, nil, []*graph.Edge{edge}, false)

	assert.Equal(t, 1, st.restubWrites("Foo"),
		"an uncomputable frontier must fall back to the full restub, never drop it")
	assert.Empty(t, carried)
}

// The deletion path through the production entrypoint: a deleted definition's
// referrer ends on an unresolved stub — re-derived from its own source in the
// same batch rather than parked — and the gate must not reach it.
func TestIncrementalBatchDeletedFileStillRestubsIncoming(t *testing.T) {
	idx, st, dir, defPath := restubPipelineFixture(t)

	require.NoError(t, os.Remove(defPath))
	_, err := idx.IncrementalReindexPaths(dir, []string{defPath})
	require.NoError(t, err)

	// The referrer's file is re-derived from source in the same batch
	// (deletion_importers.go), which is what a whole index of the tree
	// gives it; parking its reference under a stub first would only be
	// overwritten.
	assert.Zero(t, st.restubWrites("Foo"),
		"a deleted definition's referrer is re-derived from source, not parked")
	assert.True(t, graph.IsUnresolvedTarget(
		callTargetFrom(t, st, fnNodeID(t, st, "caller.go", "Bar"))),
		"the caller's edge must degrade to an unresolved stub once the definition is gone")
}

// --- production entrypoint -------------------------------------------------

// restubPipelineFixture writes the two-file Go corpus the pipeline tests share
// and returns the indexer, the write-audited store and the def.go path.
func restubPipelineFixture(t *testing.T) (*Indexer, *restubCountingStore, string, string) {
	t.Helper()
	dir := t.TempDir()
	defPath := filepath.Join(dir, "def.go")
	callerPath := filepath.Join(dir, "caller.go")
	writeFile(t, defPath, "package p\n\nfunc helper() {}\n\nfunc Foo() {}\n")
	writeFile(t, callerPath, "package p\n\nfunc Bar() { Foo() }\n")

	st := newRestubCountingStore()
	idx := newTestIndexer(st)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()

	require.Equal(t, fnNodeID(t, st, "def.go", "Foo"),
		callTargetFrom(t, st, fnNodeID(t, st, "caller.go", "Bar")),
		"fixture precondition: the caller must be bound to def.go::Foo")
	st.reset()
	return idx, st, dir, defPath
}

// The n-th body-only edit of a referenced file: the edit is structural (it
// adds a call edge, so the semantic fingerprint moves and the metadata-only
// arm is not taken), yet no in-edge of Foo may be parked under a stub.
//
// This is the production trace for the frontier: IncrementalReindexPaths ->
// reindexIncrementalFilesBatched -> commitStructuralIncrementalBatch ->
// restubIncomingRefsFromView.
func TestIncrementalBatchBodyOnlyEditSkipsIncomingRestub(t *testing.T) {
	idx, st, dir, defPath := restubPipelineFixture(t)

	bumpMtime(t, defPath, "package p\n\nfunc helper() {}\n\nfunc Foo() { helper() }\n")
	_, err := idx.IncrementalReindexPaths(dir, []string{defPath})
	require.NoError(t, err)

	fooID := fnNodeID(t, st, "def.go", "Foo")
	helperID := fnNodeID(t, st, "def.go", "helper")

	// The reparse really was structural — the new body call landed.
	var bodyCall bool
	for _, e := range st.GetOutEdges(fooID) {
		if e != nil && e.Kind == graph.EdgeCalls && e.To == helperID {
			bodyCall = true
		}
	}
	require.True(t, bodyCall,
		"fixture precondition: the body edit must have re-extracted def.go structurally")

	assert.Equal(t, 0, st.restubWrites("Foo"),
		"a body-only edit must not park the caller's in-edge under a stub")

	in := incomingCallEdges(t, st, fooID)
	require.Len(t, in, 1, "the caller's in-edge must survive the reparse")
	assert.Equal(t, fnNodeID(t, st, "caller.go", "Bar"), in[0].From)
	assert.Equal(t, fooID, callTargetFrom(t, st, fnNodeID(t, st, "caller.go", "Bar")))
}

// sqliteRestubFixture indexes the two-file corpus into the PRODUCTION backend
// and stamps the caller's edge compiler-grade, so any loss across the reparse
// is visible.
func sqliteRestubFixture(t *testing.T) (*Indexer, graph.Store, string, string) {
	t.Helper()
	dir := t.TempDir()
	defPath := filepath.Join(dir, "def.go")
	callerPath := filepath.Join(dir, "caller.go")
	writeFile(t, defPath, "package p\n\nfunc helper() {}\n\nfunc Foo() {}\n")
	writeFile(t, callerPath, "package p\n\nfunc Bar() { Foo() }\n")

	g := newSqliteGraph(t)
	idx := newTestIndexer(g)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()

	barID := fnNodeID(t, g, "caller.go", "Bar")
	require.Equal(t, fnNodeID(t, g, "def.go", "Foo"), callTargetFrom(t, g, barID))
	stampLSP(t, g, callEdgeFrom(t, g, barID))
	return idx, g, dir, defPath
}

// The carry on the PRODUCTION backend. The in-memory tests above count the
// writes; this one proves the round trip is lossless where it actually
// matters: SQLite hands out freshly-decoded edge structs, so a carried edge is
// re-inserted from that decode rather than updated in place. Everything the
// edge row carries — target, origin, tier, confidence — has to come back.
func TestSQLiteIncrementalBodyOnlyEditCarriesIncomingEdgeExactly(t *testing.T) {
	idx, g, dir, defPath := sqliteRestubFixture(t)

	bumpMtime(t, defPath, "package p\n\nfunc helper() {}\n\nfunc Foo() { helper() }\n")
	_, err := idx.IncrementalReindexPaths(dir, []string{defPath})
	require.NoError(t, err)

	barID := fnNodeID(t, g, "caller.go", "Bar")
	edge := callEdgeFrom(t, g, barID)
	assert.Equal(t, fnNodeID(t, g, "def.go", "Foo"), edge.To,
		"the carried in-edge must still bind the definition")
	assert.Equal(t, graph.OriginLSPResolved, edge.Origin)
	assert.Equal(t, graph.ResolvedBy(graph.OriginLSPResolved), edge.Tier)
	assert.InDelta(t, 1.0, edge.Confidence, 1e-9)
	assert.False(t, graph.HasRestubProvenance(edge),
		"a carried edge must not be left holding a restub stash")
}

// Carrying an edge changes what the eviction destroys and what the AddBatch
// re-states, so the mutation receipt must still describe the mutation exactly
// — otherwise the commit falls back to a whole-graph resolve, which is the
// cost this whole path exists to avoid.
func TestSQLiteIncrementalBodyOnlyEditKeepsMutationReceiptExact(t *testing.T) {
	idx, g, dir, defPath := sqliteRestubFixture(t)

	bumpMtime(t, defPath, "package p\n\nfunc helper() {}\n\nfunc Foo() { helper() }\n")
	result, receipt, _, err := idx.incrementalReindexPathsWithReceiptMode(
		dir, []string{defPath}, incrementalPathMode{})
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	require.NotNil(t, receipt)
	assert.Truef(t, receipt.Complete,
		"carrying an in-edge across the eviction voided the mutation receipt (%s)",
		receipt.IncompleteReason)

	// The edge itself must still exist and still point at the definition: the
	// eviction deletes every edge incident to a doomed node, so a gate that
	// only skipped the write would leave nothing to find here.
	barID := fnNodeID(t, g, "caller.go", "Bar")
	assert.Equal(t, fnNodeID(t, g, "def.go", "Foo"), callEdgeFrom(t, g, barID).To)
}

// The other direction through the same production entrypoint: a signature
// change still restubs, and the caller still ends up bound to the new
// definition.
func TestIncrementalBatchSignatureChangeRestubsIncoming(t *testing.T) {
	idx, st, dir, defPath := restubPipelineFixture(t)

	bumpMtime(t, defPath, "package p\n\nfunc helper() {}\n\nfunc Foo(n int) int { return n }\n")
	_, err := idx.IncrementalReindexPaths(dir, []string{defPath})
	require.NoError(t, err)

	assert.GreaterOrEqual(t, st.restubWrites("Foo"), 1,
		"a signature change must still park the caller's in-edge for the incoming pass")

	fooID := fnNodeID(t, st, "def.go", "Foo")
	assert.Equal(t, fooID, callTargetFrom(t, st, fnNodeID(t, st, "caller.go", "Bar")),
		"the restubbed caller edge must be re-bound to the new definition")
}

func TestSavedSignatureChangeKeepsCallLinksOfAFreshIndex(t *testing.T) {
	type source struct{ name, content string }
	cases := []struct {
		name    string
		def     string
		version func(params int) string
		callers []source
		links   int
	}{
		{
			name: "typescript",
			def:  "store.ts",
			version: func(n int) string {
				p := strings.Repeat(", extra?: string", min(n, 1)) + strings.Repeat(", more?: string", n/2) + strings.Repeat(", last?: string", n/3)
				return "export class Store {\n  load(key: string" + p + ") { return key }\n}\n\nexport function make(key: string" + p + ") { return key }\n"
			},
			callers: []source{{"use.ts", "import { Store, make } from './store';\n\nexport function load(key: string) { return key }\n\nexport function open(store) {\n  make('b');\n  return store.load('a');\n}\n"}},
			links:   2,
		},
		{
			name: "python",
			def:  "store.py",
			version: func(n int) string {
				p := strings.Repeat(", a=None", min(n, 1)) + strings.Repeat(", b=None", n/2) + strings.Repeat(", c=None", n/3)
				return "class Store:\n    def load(self, key" + p + "):\n        return key\n\n\ndef make(key" + p + "):\n    return key\n"
			},
			callers: []source{{"use.py", "from store import Store, make\n\n\ndef load(key):\n    return key\n\n\ndef open_it(store):\n    make('b')\n    return store.load('a')\n"}},
			links:   2,
		},
		{
			name: "java",
			def:  "Store.java",
			version: func(n int) string {
				p := strings.Repeat(", int a", min(n, 1)) + strings.Repeat(", int b", n/2) + strings.Repeat(", int c", n/3)
				return "public class Store {\n  public void load(String key" + p + ") {}\n}\n"
			},
			callers: []source{{"Use.java", "public class Use {\n  public void open(Object store) {\n    store.load(\"a\");\n  }\n\n  private void load(int n) {}\n}\n"}},
			links:   1,
		},
		{
			name: "csharp extension",
			def:  "Ext.cs",
			version: func(n int) string {
				p := strings.Repeat(", int a = 0", min(n, 1)) + strings.Repeat(", int b = 0", n/2) + strings.Repeat(", int c = 0", n/3)
				return "namespace App {\n  public class Box {}\n  public static class Ext {\n    public static void Pack(this Box box" + p + ") {}\n  }\n}\n"
			},
			callers: []source{{"Use.cs", "namespace App {\n  public class Use {\n    public void Run(object box) {\n      box.Pack();\n    }\n\n    private void Pack(int n) {}\n  }\n}\n"}},
			links:   1,
		},
	}

	newIndexer := func(g graph.Store) *Indexer {
		reg := parser.NewRegistry()
		reg.Register(languages.NewTypeScriptExtractor())
		reg.Register(languages.NewPythonExtractor())
		reg.Register(languages.NewJavaExtractor())
		reg.Register(languages.NewCSharpExtractor())
		cfg := config.Default().Index
		cfg.Workers = 2
		return New(g, reg, cfg, zap.NewNop())
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			index := func(dir string) (*Indexer, graph.Store) {
				g := newSqliteGraph(t)
				idx := newIndexer(g)
				_, err := idx.Index(dir)
				require.NoError(t, err)
				idx.ResolveAll()
				return idx, g
			}
			write := func(dir string, params int) {
				writeFile(t, filepath.Join(dir, tc.def), tc.version(params))
				for _, caller := range tc.callers {
					writeFile(t, filepath.Join(dir, caller.name), caller.content)
				}
			}
			links := func(g graph.Store) []string {
				var out []string
				for _, caller := range tc.callers {
					for _, n := range g.GetFileNodes(caller.name) {
						for _, e := range g.GetOutEdges(n.ID) {
							if e.Kind == graph.EdgeCalls {
								out = append(out, e.From+" -> "+e.To)
							}
						}
					}
				}
				slices.Sort(out)
				return out
			}

			dir := t.TempDir()
			write(dir, 0)
			idx, g := index(dir)
			require.Len(t, links(g), tc.links)
			for _, link := range links(g) {
				require.NotContains(t, link, "unresolved::")
			}

			for params := 1; params <= 3; params++ {
				bumpMtime(t, filepath.Join(dir, tc.def), tc.version(params))
				_, err := idx.IncrementalReindexPaths(dir, []string{filepath.Join(dir, tc.def)})
				require.NoError(t, err)

				freshDir := t.TempDir()
				write(freshDir, params)
				_, fresh := index(freshDir)
				require.Equal(t, links(fresh), links(g), "after save %d", params)
			}
		})
	}
}
