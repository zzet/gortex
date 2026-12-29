//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// park moves the edge from -> to onto placeholder and records it, as a restub
// does.
func park(t *testing.T, g *graph.Graph, e *graph.Edge, placeholder string) {
	t.Helper()
	old := e.To
	e.To = placeholder
	batch := []graph.EdgeReindex{{Edge: e, OldTo: old}}
	require.Empty(t, graph.ApplyEdgeReindexes(g, batch))
	recordParkedReferences(g, batch)
}

// Given a reference parked off Target, then it counts while it waits, also
// after its caller moved the call to another line, and it is forgotten once
// the edge is bound again. A pruning pass that checked an entry before it was
// recorded again leaves the new record in place.
func TestParkedReferencesFollowTheEdge(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "a.go::Target", Name: "Target", Kind: graph.KindFunction, FilePath: "a.go"})
	g.AddNode(&graph.Node{ID: "b.go::Caller", Name: "Caller", Kind: graph.KindFunction, FilePath: "b.go"})
	e := &graph.Edge{From: "b.go::Caller", To: "a.go::Target", Kind: graph.EdgeCalls, FilePath: "b.go", Line: 3}
	g.AddEdge(e)
	placeholder := graph.UnresolvedMarker + "Target"

	park(t, g, e, placeholder)
	require.Len(t, ParkedReferences(g, "a.go::Target"), 1)

	moved := g.GetOutEdges("b.go::Caller")[0]
	moved.Line = 9
	g.ReindexEdge(moved, placeholder)
	assert.Len(t, ParkedReferences(g, "a.go::Target"), 1, "a moved call still waits")

	ledger := ledgerFor(g, false)
	ledger.mu.Lock()
	snapshot := map[string][]parkedEntry{"a.go::Target": append([]parkedEntry(nil), ledger.byTarget["a.go::Target"]...)}
	ledger.compacting = true
	ledger.mu.Unlock()
	bound := g.GetOutEdges("b.go::Caller")[0]
	bound.To = "a.go::Target"
	g.ReindexEdge(bound, placeholder)
	park(t, g, g.GetOutEdges("b.go::Caller")[0], placeholder) // parked again while the pass ran
	bound = g.GetOutEdges("b.go::Caller")[0]
	bound.To = "a.go::Target"
	g.ReindexEdge(bound, placeholder)
	ledger.compact(g, snapshot) // sees the edge bound: the snapshot's entry is gone
	ledger.mu.Lock()
	assert.Len(t, ledger.byTarget["a.go::Target"], 1, "the record made during the pass survives it")
	ledger.mu.Unlock()

	assert.Empty(t, ParkedReferences(g, "a.go::Target"), "bound again")
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	assert.Empty(t, ledger.byTarget)
	assert.Zero(t, ledger.size)
}

// Given a JS/TS module whose export f changes so that its callers' exact
// calls park on the caller's own spelling (here unresolved::f or the alias
// unresolved::k), held at the deferred resolver catch-up, when the ledger is
// lost as a restart loses it, then PersistedParkedReferences still finds the
// parked call in the SQLite store. Once resolution binds the call again it
// finds nothing, and the bound edge keeps no parked record.
func TestPersistedParkedReferencesFindJSExactCallsAfterARestart(t *testing.T) {
	for _, tc := range []struct {
		name      string
		files     map[string]string
		edit      string // new content of the module holding f
		caller    string // the file whose g calls f
		module    string
		placehold string
	}{
		{
			name: "javascript",
			files: map[string]string{
				"a.js": "export function f(a) { return 1 }\n",
				"b.js": "import { f } from './a'\nexport function g() { return f(1) }\n",
			},
			edit: "export const f = (a, b) => 1\n", caller: "b.js", module: "a.js", placehold: "unresolved::f",
		},
		{
			name: "typescript, aliased import",
			files: map[string]string{
				"a.ts": "export function f(a: number): number { return 1 }\n",
				"b.ts": "import { f as k } from './a'\nexport function g(): number { return k(1) }\n",
			},
			edit: "export function f(a: number, b?: number): number { return 1 }\n", caller: "b.ts", module: "a.ts", placehold: "unresolved::k",
		},
		{
			name: "typescript, aliased import through a barrel",
			files: map[string]string{
				"lib/a.ts":     "export function f(a: number): number { return 1 }\n",
				"lib/index.ts": "export { f } from './a'\n",
				"b.ts":         "import { f as k } from './lib'\nexport function g(): number { return k(1) }\n",
			},
			edit: "export function f(a: number, b?: number): number { return 1 }\n", caller: "b.ts", module: "lib/a.ts", placehold: "unresolved::k",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for name, content := range tc.files {
				writeFileMk(t, filepath.Join(root, name), content)
			}
			idx, store := newSQLiteIndexer(t)
			_, err := idx.Index(root)
			require.NoError(t, err)
			target := tc.module + "::f"
			require.Equal(t, target, callTargetForName(t, store, tc.caller, "g"))

			type observed struct{ ledger, persisted []ParkedReference }
			var once sync.Once
			seen := make(chan observed, 1)
			t.Cleanup(SetStructuralReplaceHookForTest(func(writer string, paths []string) {
				if writer != "resolverCatchup" || !slices.ContainsFunc(paths, func(p string) bool { return strings.HasSuffix(p, tc.module) }) {
					return
				}
				once.Do(func() {
					ledger := ParkedReferences(store, target)
					ForgetParkedReferencesForTest(store)
					seen <- observed{ledger: ledger, persisted: PersistedParkedReferences(store, store.GetNode(target), "")}
				})
			}))
			bumpMtime(t, filepath.Join(root, tc.module), tc.edit)
			_, err = idx.IncrementalReindexPaths(root, []string{filepath.Join(root, tc.module)})
			require.NoError(t, err)
			require.Len(t, seen, 1, "the edit reached the resolver catch-up")
			got := <-seen
			require.Len(t, got.ledger, 1, "the ledger recorded the parked call")
			require.Len(t, got.persisted, 1, "the parked call survives the lost ledger")
			assert.Equal(t, tc.caller, got.persisted[0].FilePath)
			assert.Equal(t, tc.placehold, got.persisted[0].Placeholder)

			assert.Equal(t, target, callTargetForName(t, store, tc.caller, "g"), "resolution bound the call again")
			assert.Empty(t, PersistedParkedReferences(store, store.GetNode(target), ""))
			for _, e := range store.GetOutEdges(fnNodeID(t, store, tc.caller, "g")) {
				assert.Empty(t, graph.RestubPrevTo(e), "a bound edge keeps no parked record: %v", e.Meta)
			}
		})
	}
}
