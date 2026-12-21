//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// The consumer imports through a tsconfig alias: only an alias-resolved
// per-binding import records the specifier a carried edge is checked by.
const exportDeltaConsumer = "import { foo } from '@/lib'\nexport function run(){ return foo() }\n"

// indexedLib cold-indexes lib.ts (and the consumer importing foo from it)
// and returns lib.ts's stored nodes, their out-edges and the graph.
func indexedLib(t *testing.T, lib string) ([]*graph.Node, []*graph.Edge, graph.Store) {
	t.Helper()
	root := t.TempDir()
	writeFileMk(t, filepath.Join(root, "tsconfig.json"), `{"compilerOptions":{"baseUrl":".","paths":{"@/*":["*"]}}}`)
	writeFileMk(t, filepath.Join(root, "lib.ts"), lib)
	writeFileMk(t, filepath.Join(root, "consumer.ts"), exportDeltaConsumer)
	writeFileMk(t, filepath.Join(root, "other.ts"), "export function other(){}\n")
	idx, _ := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	g := idx.Graph()
	nodes := g.GetFileNodesByPaths([]string{"lib.ts"})["lib.ts"]
	require.NotEmpty(t, nodes)
	var edges []*graph.Edge
	for _, n := range nodes {
		edges = append(edges, g.GetOutEdges(n.ID)...)
	}
	return nodes, edges, g
}

// The exact export delta is empty for edits that leave every export's
// identity alone, and otherwise names exactly what callers must rebind.
func TestJSModuleExportDelta(t *testing.T) {
	for _, tc := range []struct {
		name         string
		prior, fresh string
		all, created bool
		added        []string
		changed      []string
	}{
		{name: "body edit", prior: "export function foo(){ return 1 }\n", fresh: "export function foo(){ return 2 }\n"},
		{name: "private helper added", prior: "export function foo(){ return 1 }\n", fresh: "export function foo(){ return 1 }\nfunction helper(){ return 2 }\n"},
		{name: "signature change", prior: "export function foo(a: number){ return a }\n", fresh: "export function foo(a: number, b: string){ return a + b.length }\n"},
		{name: "export added", prior: "export function foo(){}\n", fresh: "export function foo(){}\nexport function bar(){}\n", added: []string{"bar"}},
		{name: "export removed", prior: "export function foo(){}\nexport function bar(){}\n", fresh: "function foo(){}\nexport function bar(){}\n", changed: []string{"lib.ts::foo"}},
		{name: "default repointed", prior: "function alpha(){}\nfunction beta(){}\nexport default alpha\n", fresh: "function alpha(){}\nfunction beta(){}\nexport default beta\n", added: []string{graph.JSDefaultBinding}, changed: []string{"lib.ts::alpha"}},
		{name: "forwarding added", prior: "export function foo(){}\n", fresh: "export function foo(){}\nexport * from './other'\n", all: true},
		{name: "local export shadows a star barrel", prior: "export * from './other'\n", fresh: "export * from './other'\nexport function other(){}\n", all: true},
		{name: "module created", fresh: "export function foo(){}\n", all: true, created: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var prior []*graph.Node
			if tc.prior != "" {
				prior, _, _ = indexedLib(t, tc.prior)
			}
			fresh, freshEdges, _ := indexedLib(t, tc.fresh)
			delta := jsModuleExportDelta("lib.ts", prior, fresh, freshEdges, false)
			require.Equal(t, tc.all, delta.allExportsChanged, "allExportsChanged")
			require.Equal(t, tc.created, delta.createdOrDeleted, "createdOrDeleted")
			if tc.all {
				return
			}
			require.Equal(t, tc.added, nilIfEmpty(sortedKeys(delta.addedNames)), "addedNames")
			require.Equal(t, tc.changed, nilIfEmpty(sortedKeys(delta.changedPriorIDs)), "changedPriorIDs")
			require.Equal(t, len(tc.added)+len(tc.changed) == 0, delta.empty())
		})
	}
	require.True(t, jsModuleExportDelta("main.go", nil, nil, nil, false).empty(), "a non-JS/TS file has no export delta")
}

func nilIfEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

// An importer's per-binding import is carried exactly when a cold index of
// the fresh module binds it to the same node; a signature never matters.
func TestCanCarryJSImportEdge(t *testing.T) {
	priorNodes, _, priorGraph := indexedLib(t, "export function foo(){ return 1 }\n")
	var foo *graph.Node
	for _, n := range priorNodes {
		if n.ID == "lib.ts::foo" {
			foo = n
		}
	}
	require.NotNil(t, foo)
	var imp *graph.Edge
	for _, e := range priorGraph.GetInEdges(foo.ID) {
		if e.Kind == graph.EdgeImports {
			imp = e
		}
	}
	require.NotNil(t, imp, "the consumer imports foo")

	for _, tc := range []struct {
		name  string
		fresh string
		carry bool
	}{
		{"body edit", "export function foo(){ return 2 }\n", true},
		{"signature change", "export function foo(a: number){ return a }\n", true},
		{"export list", "function foo(){ return 1 }\nexport { foo }\n", true},
		// Plain TS import resolution binds the declaration whether or not
		// it is still exported (only the call parks), so these carry too.
		{"unexported", "function foo(){ return 1 }\nexport function bar(){}\n", true},
		{"aliased away", "function foo(){ return 1 }\nexport { foo as bar }\n", true},
		{"renamed", "export function foo2(){ return 1 }\n", false},
		{"removed", "export function bar(){}\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh, _, freshGraph := indexedLib(t, tc.fresh)
			var coldBinds bool
			for _, e := range freshGraph.GetOutEdges("consumer.ts") {
				coldBinds = coldBinds || (e.Kind == graph.EdgeImports && e.To == foo.ID)
			}
			require.Equal(t, tc.carry, coldBinds, "a cold index binds the import")
			require.Equal(t, tc.carry, canCarryJSImportEdge(newJSFreshImportIndex(fresh, nil), foo, imp))
		})
	}

	fresh, _, _ := indexedLib(t, "export function foo(){ return 2 }\n")
	index := newJSFreshImportIndex(fresh, nil)
	call := *imp
	call.Kind = graph.EdgeCalls
	require.False(t, canCarryJSImportEdge(index, foo, &call), "only import edges are carried")
	elsewhere := *imp
	elsewhere.To = "lib.ts::other"
	require.False(t, canCarryJSImportEdge(index, foo, &elsewhere), "the edge must target the node")
	noSpec := *imp
	noSpec.Meta = map[string]any{}
	require.False(t, canCarryJSImportEdge(index, foo, &noSpec), "an import without its specifier re-resolves")
	prefixed := newJSFreshImportIndex(fresh, func(id string) string { return "app/" + id })
	require.False(t, canCarryJSImportEdge(prefixed, foo, imp), "a prefixed fresh ID must match the node's ID")
}
