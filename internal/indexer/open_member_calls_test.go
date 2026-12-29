//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/semantic"
)

// Open member calls of one name on one line share an edge key; the merge
// keeps one row and the other receivers in its graph.CoReceiversMeta (#3018).
func TestMergeOpenMemberCallsKeepsEveryReceiver(t *testing.T) {
	call := func(to string, line int, kind graph.EdgeKind, meta map[string]any) *graph.Edge {
		return &graph.Edge{From: "f.go::use", To: to, Kind: kind, FilePath: "f.go", Line: line, Meta: meta}
	}
	open := "unresolved::*.size"
	typedA := map[string]any{"receiver_type": "A"}
	typedB := map[string]any{"receiver_type": "B"}
	untyped := map[string]any{"receiver": "c"}
	phpCall := func(meta map[string]any) *graph.Edge {
		return &graph.Edge{From: "f.php::use", To: open, Kind: graph.EdgeCalls, FilePath: "f.php", Line: 3, Meta: meta}
	}

	t.Run("the typed call wins", func(t *testing.T) {
		in := []*graph.Edge{call(open, 3, graph.EdgeCalls, untyped), call(open, 3, graph.EdgeCalls, typedA)}
		before := slices.Clone(in)
		out := mergeOpenMemberCalls(in)
		require.Len(t, out, 1)
		assert.Same(t, in[1], out[0])
		assert.Equal(t, "A", out[0].Meta["receiver_type"])
		assert.Equal(t, []map[string]any{untyped}, graph.CoReceivers(out[0]))
		assert.Equal(t, before, in, "the input slice is not modified")
		assert.Equal(t, map[string]any{"receiver_type": "A"}, typedA, "the survivor's Meta is replaced, not mutated")
	})
	t.Run("otherwise the first", func(t *testing.T) {
		in := []*graph.Edge{call(open, 3, graph.EdgeCalls, typedA), call(open, 3, graph.EdgeCalls, typedB)}
		out := mergeOpenMemberCalls(in)
		require.Len(t, out, 1)
		assert.Equal(t, "A", out[0].Meta["receiver_type"])
		assert.Equal(t, []map[string]any{typedB}, graph.CoReceivers(out[0]))
	})
	t.Run("same metadata adds nothing", func(t *testing.T) {
		out := mergeOpenMemberCalls([]*graph.Edge{call(open, 3, graph.EdgeCalls, typedA), call(open, 3, graph.EdgeCalls, maps.Clone(typedA))})
		require.Len(t, out, 1)
		assert.Nil(t, graph.CoReceivers(out[0]))
	})
	t.Run("the list is capped", func(t *testing.T) {
		in := make([]*graph.Edge, 0, 300)
		for i := range 300 {
			in = append(in, call(open, 3, graph.EdgeCalls, map[string]any{"receiver_type": fmt.Sprintf("T%d", i)}))
		}
		out := mergeOpenMemberCalls(in)
		require.Len(t, out, 1)
		require.Len(t, graph.CoReceivers(out[0]), maxCoReceivers)
		assert.Equal(t, "T1", graph.CoReceivers(out[0])[0]["receiver_type"])
	})
	t.Run("numbers compare by value", func(t *testing.T) {
		out := mergeOpenMemberCalls([]*graph.Edge{call(open, 3, graph.EdgeCalls, map[string]any{"receiver_type": "A", "n": 1}), call(open, 3, graph.EdgeCalls, map[string]any{"receiver_type": "A", "n": 1.0})})
		require.Len(t, out, 1)
		assert.Nil(t, graph.CoReceivers(out[0]))
	})
	t.Run("left alone", func(t *testing.T) {
		for name, in := range map[string][]*graph.Edge{
			"other lines":   {call(open, 3, graph.EdgeCalls, typedA), call(open, 4, graph.EdgeCalls, typedB)},
			"bare names":    {call("unresolved::size", 3, graph.EdgeCalls, typedA), call("unresolved::size", 3, graph.EdgeCalls, typedB)},
			"not calls":     {call(open, 3, graph.EdgeReferences, typedA), call(open, 3, graph.EdgeReferences, typedB)},
			"bound already": {call("f.go::A.size", 3, graph.EdgeCalls, typedA), call(open, 3, graph.EdgeCalls, typedB)},
			"PHP":           {phpCall(typedA), phpCall(typedB)},
		} {
			out := mergeOpenMemberCalls(slices.Clone(in))
			assert.Equal(t, in, out, name)
		}
	})
}

// `a.size() + b.size()` keeps both calls, in a fresh index and after a save
// that changes only a comment, for Go and Python. TypeScript leaves both calls
// on one open row, as before: it has no receiver type for them.
func TestOpenMemberCallsOnOneLineSurviveASave(t *testing.T) {
	cases := []struct {
		lang, file, src, caller string
		targets                 []string // where the two calls on one line go; nil: one open row
		single                  string   // the caller of one call, which keeps its link
	}{
		{lang: "go", file: "p.go", caller: "repo/p.go::use", single: "repo/p.go::one",
			src: "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\ntype B struct{}\n\nfunc (B) Size() int { return 2 }\n\n" +
				"func use(a A, b B) int { return a.Size() + b.Size() }\n\nfunc one(a A) int { return a.Size() }\n",
			targets: []string{"repo/p.go::A.Size", "repo/p.go::B.Size"}},
		{lang: "python", file: "p.py", caller: "repo/p.py::use", single: "repo/p.py::one",
			src: "class A:\n    def size(self):\n        return 1\n\n\nclass B:\n    def size(self):\n        return 2\n\n\n" +
				"def use(a: A, b: B):\n    return a.size() + b.size()\n\n\ndef one(a: A):\n    return a.size()\n",
			targets: []string{"repo/p.py::A.size", "repo/p.py::B.size"}},
		{lang: "typescript", file: "p.ts", caller: "repo/p.ts::use", single: "repo/p.ts::one",
			src: "class A { size(): number { return 1; } }\nclass B { size(): number { return 2; } }\n\n" +
				"export function use(a: A, b: B): number { return a.size() + b.size(); }\n\nexport function one(a: A): number { return a.size(); }\n"},
	}
	for _, tc := range cases {
		for _, storeKind := range []string{"memory", "sqlite"} {
			for _, batch := range []bool{false, true} {
				for _, where := range []string{"end", "top"} {
					t.Run(fmt.Sprintf("%s/%s/batch=%v/%s", tc.lang, storeKind, batch, where), func(t *testing.T) {
						dir := t.TempDir()
						writeFileMk(t, filepath.Join(dir, tc.file), tc.src)
						store, idx := indexOpenMemberRepo(t, storeKind, dir)
						calls := openMemberCallTargets(store, tc.caller)
						if tc.targets == nil {
							require.Len(t, calls, 1, "one open row: %v", calls)
							require.True(t, graph.IsUnresolvedTarget(calls[0]), "%v", calls)
						} else {
							require.Equal(t, tc.targets, calls, "a fresh index binds both")
						}
						singleBefore := openMemberCallTargets(store, tc.single)

						comment := map[string]string{"go": "// saved\n", "python": "# saved\n", "typescript": "// saved\n"}[tc.lang]
						saved := tc.src + comment
						if where == "top" {
							saved = comment + tc.src
						}
						writeFileMk(t, filepath.Join(dir, tc.file), saved)
						saveOpenMemberFile(t, idx, dir, tc.file, batch)
						if tc.targets != nil {
							assert.Equal(t, tc.targets, openMemberCallTargets(store, tc.caller), "both links are there after the save")
						}
						fresh, _ := indexOpenMemberRepo(t, storeKind, dir)
						assert.Equal(t, openMemberCallState(fresh), openMemberCallState(store), "the save matches a fresh index")
						assert.Equal(t, singleBefore, openMemberCallTargets(store, tc.single), "a single call keeps its link")
					})
				}
			}
		}
	}
}

// Both calls on one line keep their type-checked links over a save that
// changes only a comment: each gets its own earlier link back before the
// merge runs.
func TestOpenMemberCallsStayConfirmedOverASave(t *testing.T) {
	cases := []struct {
		name, src string
		want      []string
	}{
		{name: "both", want: []string{"repo/p.go::A.Size", "repo/p.go::B.Size"},
			src: "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\ntype B struct{}\n\nfunc (B) Size() int { return 2 }\n\n" +
				"func use(a A, b B) int { return a.Size() + b.Size() }\n"},
		// The second receiver's type is not declared: only the first call
		// has a link to get back.
		{name: "one", want: []string{"repo/p.go::A.Size"},
			src: "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\n" +
				"func use(a A, b Ext) int { return a.Size() + b.Size() }\n"},
		// An open call first on the line was open before the save too: it
		// takes no row from the typed calls after it.
		{name: "after an open call", want: []string{"repo/p.go::A.Size", "repo/p.go::B.Size"},
			src: "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\ntype B struct{}\n\nfunc (B) Size() int { return 2 }\n\n" +
				"func use(m map[string]A, a A, b B) int { return m[\"k\"].Size() + a.Size() + b.Size() }\n"},
	}
	for _, tc := range cases {
		src := tc.src
		for _, storeKind := range []string{"memory", "sqlite"} {
			for _, batch := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/batch=%v", tc.name, storeKind, batch), func(t *testing.T) {
					dir := t.TempDir()
					writeFileMk(t, filepath.Join(dir, "p.go"), src)
					store, idx := indexOpenMemberRepo(t, storeKind, dir)
					var calls []*graph.Edge
					for _, e := range store.GetOutEdges("repo/p.go::use") {
						if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) {
							semantic.ConfirmEdge(e, "go-types")
							calls = append(calls, e)
						}
					}
					require.Len(t, calls, len(tc.want))
					if persister, ok := store.(graph.EdgeMetaBatchPersister); ok {
						persister.PersistEdgeAttributesBatch(calls)
					}

					writeFileMk(t, filepath.Join(dir, "p.go"), src+"// saved\n")
					saveOpenMemberFile(t, idx, dir, "p.go", batch)
					var confirmed []string
					for _, e := range store.GetOutEdges("repo/p.go::use") {
						if e.Kind == graph.EdgeCalls && e.Origin == graph.OriginLSPResolved && e.Confidence == 1 {
							confirmed = append(confirmed, e.To)
						}
					}
					sort.Strings(confirmed)
					assert.Equal(t, tc.want, confirmed)
				})
			}
		}
	}
}

// When the file declaring both receiver types is deleted, the two calls go
// back to one open row that keeps the other receiver; restoring the file
// binds both again, as a fresh index does.
func TestOpenMemberCallsComeBackWithTheirTypes(t *testing.T) {
	cases := []struct {
		lang, types, typesSrc, use, useSrc, caller string
		targets                                    []string
	}{
		{lang: "go", types: "types.go", use: "use.go", caller: "repo/use.go::use",
			targets:  []string{"repo/types.go::A.Size", "repo/types.go::B.Size"},
			typesSrc: "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\ntype B struct{}\n\nfunc (B) Size() int { return 2 }\n",
			useSrc:   "package p\n\nfunc use(a A, b B) int { return a.Size() + b.Size() }\n"},
		{lang: "python", types: "shapes.py", use: "use.py", caller: "repo/use.py::use",
			targets:  []string{"repo/shapes.py::A.size", "repo/shapes.py::B.size"},
			typesSrc: "class A:\n    def size(self):\n        return 1\n\n\nclass B:\n    def size(self):\n        return 2\n",
			useSrc:   "from shapes import A, B\n\n\ndef use(a: A, b: B):\n    return a.size() + b.size()\n"},
	}
	for _, tc := range cases {
		for _, storeKind := range []string{"memory", "sqlite"} {
			t.Run(tc.lang+"/"+storeKind, func(t *testing.T) {
				dir := t.TempDir()
				writeFileMk(t, filepath.Join(dir, tc.types), tc.typesSrc)
				writeFileMk(t, filepath.Join(dir, tc.use), tc.useSrc)
				store, idx := indexOpenMemberRepo(t, storeKind, dir)

				require.NoError(t, os.Remove(filepath.Join(dir, tc.types)))
				saveOpenMemberFile(t, idx, dir, tc.types, true)
				var open []*graph.Edge
				for _, e := range store.GetOutEdges(tc.caller) {
					if e.Kind == graph.EdgeCalls {
						open = append(open, e)
					}
				}
				require.Len(t, open, 1, "one open row")
				assert.Len(t, graph.CoReceivers(open[0]), 1, "the row keeps the other receiver")

				writeFileMk(t, filepath.Join(dir, tc.types), tc.typesSrc)
				saveOpenMemberFile(t, idx, dir, tc.types, true)
				assert.Equal(t, tc.targets, openMemberCallTargets(store, tc.caller), "both links are back")
				fresh, _ := indexOpenMemberRepo(t, storeKind, dir)
				assert.Equal(t, openMemberCallState(fresh), openMemberCallState(store))
			})
		}
	}
}

func saveOpenMemberFile(t *testing.T, idx *Indexer, dir, file string, batch bool) {
	t.Helper()
	if batch {
		_, err := idx.IncrementalReindexPaths(dir, []string{file})
		require.NoError(t, err)
		return
	}
	require.NoError(t, idx.IndexFile(filepath.Join(dir, file)))
}

func indexOpenMemberRepo(t *testing.T, storeKind, dir string) (graph.Store, *Indexer) {
	t.Helper()
	var store graph.Store = graph.New()
	if storeKind == "sqlite" {
		_, store = newSQLiteIndexer(t)
	}
	registry := newTestRegistry()
	registry.Register(languages.NewPythonExtractor())
	registry.Register(languages.NewTypeScriptExtractor())
	registry.Register(languages.NewJavaExtractor())
	idx := New(store, registry, config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("repo")
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()
	return store, idx
}

func openMemberCallTargets(store graph.Store, from string) []string {
	var out []string
	for _, e := range store.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls {
			out = append(out, e.To)
		}
	}
	sort.Strings(out)
	return out
}

// openMemberCallState lists every call edge with the fields a save could
// leave behind.
func openMemberCallState(store graph.Store) []string {
	return openMemberEdgeState(store, graph.EdgeCalls)
}

// openMemberEdgeState is openMemberCallState for the given kinds, or for
// every edge when none is given.
func openMemberEdgeState(store graph.Store, kinds ...graph.EdgeKind) []string {
	out := []string{}
	for _, e := range store.AllEdges() {
		if len(kinds) > 0 && !slices.Contains(kinds, e.Kind) {
			continue
		}
		meta := make([]string, 0, len(e.Meta))
		for _, k := range slices.Sorted(maps.Keys(e.Meta)) {
			meta = append(meta, fmt.Sprintf("%s=%v", k, e.Meta[k]))
		}
		out = append(out, fmt.Sprintf("%s -[%s]-> %s line=%d origin=%q tier=%q label=%q confidence=%.2f meta=%v",
			e.From, e.Kind, e.To, e.Line, e.Origin, e.Tier, e.ConfidenceLabel, e.Confidence, meta))
	}
	sort.Strings(out)
	return out
}

// Open calls of one name on one line get their earlier links back together or
// not at all. Here `s.Size()` would get its link back and `t.Size()`, whose
// receiver type changed, would not; both bind to A.Size, and the row a fresh
// index keeps is the one the merge keeps (`t`, the first typed call).
func TestOpenMemberCallsPartlyReusedMatchAFreshIndex(t *testing.T) {
	head := "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\nfunc use(s Ext, t Ext2, a A) int { return "
	for _, storeKind := range []string{"memory", "sqlite"} {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/batch=%v", storeKind, batch), func(t *testing.T) {
				dir := t.TempDir()
				writeFileMk(t, filepath.Join(dir, "p.go"), head+"s.Size() + t.Size() }\n")
				store, idx := indexOpenMemberRepo(t, storeKind, dir)
				writeFileMk(t, filepath.Join(dir, "p.go"), strings.Replace(head, "t Ext2", "t A", 1)+"t.Size() + s.Size() }\n")
				saveOpenMemberFile(t, idx, dir, "p.go", batch)
				fresh, _ := indexOpenMemberRepo(t, storeKind, dir)
				assert.Equal(t, openMemberCallState(fresh), openMemberCallState(store))
			})
		}
	}
}

// Three receivers on one line: the split hands the slot on twice.
func TestOpenMemberCallsThreeReceiversSurviveASave(t *testing.T) {
	src := "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\ntype B struct{}\n\nfunc (B) Size() int { return 2 }\n\ntype C struct{}\n\nfunc (C) Size() int { return 3 }\n\n" +
		"func use(a A, b B, c C) int { return a.Size() + b.Size() + c.Size() }\n"
	for _, storeKind := range []string{"memory", "sqlite"} {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/batch=%v", storeKind, batch), func(t *testing.T) {
				dir := t.TempDir()
				writeFileMk(t, filepath.Join(dir, "p.go"), src)
				store, idx := indexOpenMemberRepo(t, storeKind, dir)
				assert.Equal(t, []string{"repo/p.go::A.Size", "repo/p.go::B.Size", "repo/p.go::C.Size"},
					openMemberCallTargets(store, "repo/p.go::use"))
				writeFileMk(t, filepath.Join(dir, "p.go"), "// top\n"+src)
				saveOpenMemberFile(t, idx, dir, "p.go", batch)
				assert.Equal(t, []string{"repo/p.go::A.Size", "repo/p.go::B.Size", "repo/p.go::C.Size"},
					openMemberCallTargets(store, "repo/p.go::use"), "all three links are there after the save")
				fresh, _ := indexOpenMemberRepo(t, storeKind, dir)
				assert.Equal(t, openMemberCallState(fresh), openMemberCallState(store))
			})
		}
	}
}

// The methods are renamed away and back: the restub parks both links on one
// open row that keeps the other receiver.
func TestOpenMemberCallsComeBackAfterTheirMethodsDo(t *testing.T) {
	cases := []struct {
		lang, types, typesSrc, gone, use, useSrc, caller string
		targets                                          []string
	}{
		{lang: "go", types: "types.go", use: "use.go", caller: "repo/use.go::use",
			targets:  []string{"repo/types.go::A.Size", "repo/types.go::B.Size"},
			typesSrc: "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\ntype B struct{}\n\nfunc (B) Size() int { return 2 }\n",
			gone:     "package p\n\ntype A struct{}\n\nfunc (A) Len() int { return 1 }\n\ntype B struct{}\n\nfunc (B) Len() int { return 2 }\n",
			useSrc:   "package p\n\nfunc use(a A, b B) int { return a.Size() + b.Size() }\n"},
		{lang: "python", types: "shapes.py", use: "use.py", caller: "repo/use.py::use",
			targets:  []string{"repo/shapes.py::A.size", "repo/shapes.py::B.size"},
			typesSrc: "class A:\n    def size(self):\n        return 1\n\n\nclass B:\n    def size(self):\n        return 2\n",
			gone:     "class A:\n    def length(self):\n        return 1\n\n\nclass B:\n    def length(self):\n        return 2\n",
			useSrc:   "from shapes import A, B\n\n\ndef use(a: A, b: B):\n    return a.size() + b.size()\n"},
	}
	for _, tc := range cases {
		for _, storeKind := range []string{"memory", "sqlite"} {
			for _, batch := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/batch=%v", tc.lang, storeKind, batch), func(t *testing.T) {
					dir := t.TempDir()
					writeFileMk(t, filepath.Join(dir, tc.types), tc.typesSrc)
					writeFileMk(t, filepath.Join(dir, tc.use), tc.useSrc)
					store, idx := indexOpenMemberRepo(t, storeKind, dir)
					writeFileMk(t, filepath.Join(dir, tc.types), tc.gone)
					saveOpenMemberFile(t, idx, dir, tc.types, batch)
					var open []*graph.Edge
					for _, e := range store.GetOutEdges(tc.caller) {
						if e.Kind == graph.EdgeCalls {
							open = append(open, e)
						}
					}
					require.Len(t, open, 1, "one open row")
					assert.Len(t, graph.CoReceivers(open[0]), 1, "the row keeps the other receiver")
					writeFileMk(t, filepath.Join(dir, tc.types), tc.typesSrc)
					saveOpenMemberFile(t, idx, dir, tc.types, batch)
					assert.Equal(t, tc.targets, openMemberCallTargets(store, tc.caller), "both links are back")
					fresh, _ := indexOpenMemberRepo(t, storeKind, dir)
					assert.Equal(t, openMemberCallState(fresh), openMemberCallState(store))
				})
			}
		}
	}
}

// Calls of one name on one line whose receivers do not all get a link back,
// or all land on one method, or feed one call's arguments: after a comment
// save every edge equals a fresh index. The comment save tries the metadata
// refresh first and falls back to the structural path, which runs the merge
// a second time.
func TestOpenMemberCallsOfMixedReceiversMatchAFreshIndex(t *testing.T) {
	ab := "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\ntype B struct{}\n\nfunc (B) Size() int { return 2 }\n\nfunc f(x, y int) int { return x + y }\n\n"
	abc := ab + "type C struct{}\n\nfunc (C) Size() int { return 3 }\n\n"
	pyABC := "class A:\n    def size(self): return 1\n\nclass B:\n    def size(self): return 2\n\nclass C:\n    def size(self): return 3\n\n"
	type source struct{ file, src, comment string }
	gofile := func(src string) source { return source{"p.go", src, "// saved\n"} }
	cases := map[string]source{
		"unknown second": gofile("package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\nfunc use(a A, b Ext) int { return a.Size() + b.Size() }\n"),
		"unknown first":  gofile("package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\nfunc use(b Ext, a A) int { return b.Size() + a.Size() }\n"),
		"stdlib":         gofile("package p\n\nimport \"bytes\"\n\ntype A struct{}\n\nfunc (A) Len() int { return 1 }\n\nfunc use(a A, b *bytes.Buffer) int { return a.Len() + b.Len() }\n"),
		"arguments":      gofile(ab + "func use(a A, b B) int { return f(a.Size(), b.Size()) }\n"),
		"one method":     gofile(ab + "func use(a, a2 A) int { v := a.Size() + a2.Size(); return f(v, a.Size()) }\n"),
		// The typed call binds first; the untyped one before it then keeps
		// the open row, and the last call stays in its list.
		"untyped before typed":        gofile(abc + "func use(m map[string]A, a A, b B) int { return m[\"k\"].Size() + a.Size() + b.Size() }\n"),
		"python untyped before typed": {"p.py", pyABC + "def use(x, a: A, b: B):\n    return x.size() + a.size() + b.size()\n", "# saved\n"},
	}
	for _, name := range slices.Sorted(maps.Keys(cases)) {
		c := cases[name]
		for _, storeKind := range []string{"memory", "sqlite"} {
			for _, batch := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/batch=%v", name, storeKind, batch), func(t *testing.T) {
					dir := t.TempDir()
					writeFileMk(t, filepath.Join(dir, c.file), c.src)
					store, idx := indexOpenMemberRepo(t, storeKind, dir)
					writeFileMk(t, filepath.Join(dir, c.file), c.src+c.comment)
					saveOpenMemberFile(t, idx, dir, c.file, batch)
					fresh, _ := indexOpenMemberRepo(t, storeKind, dir)
					assert.Equal(t, openMemberEdgeState(fresh), openMemberEdgeState(store))
				})
			}
		}
	}
}

// A receiver waiting in a merged row's list was never tried, so a save does
// not count it as open before: once an edit leaves it on a line of its own,
// or another line of the caller makes the same call, it binds as in a fresh
// index.
func TestOpenMemberCallsBindAfterAnEditLikeAFreshIndex(t *testing.T) {
	abc := "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\ntype B struct{}\n\nfunc (B) Size() int { return 2 }\n\ntype C struct{}\n\nfunc (C) Size() int { return 3 }\n\n"
	goUse := func(sig, body string) string { return abc + "func use(" + sig + ") int {\n\t" + body + "\n}\n" }
	pyABC := "class A:\n    def size(self): return 1\n\nclass B:\n    def size(self): return 2\n\nclass C:\n    def size(self): return 3\n\n"
	untyped := goUse("m map[string]A, a A, b B", `return m["k"].Size() + a.Size() + b.Size()`)
	ext := goUse("s Ext, a A", "return s.Size() + a.Size()")
	cases := map[string]struct{ file, before, after, want string }{
		"untyped call dropped": {"p.go", untyped, goUse("m map[string]A, a A, b B", "return a.Size() + b.Size()"), "B.Size line="},
		"same call added":      {"p.go", untyped, goUse("m map[string]A, a A, b B", "_ = b.Size()\n\treturn m[\"k\"].Size() + a.Size() + b.Size()"), "B.Size line="},
		"one call left":        {"p.go", ext, goUse("s Ext, a A", "return a.Size()"), "A.Size line="},
		"python untyped call dropped": {"p.py", pyABC + "def use(x, a: A, b: B):\n    return x.size() + a.size() + b.size()\n",
			pyABC + "def use(x, a: A, b: B):\n    return a.size() + b.size()\n", "B.size line="},
	}
	for _, name := range slices.Sorted(maps.Keys(cases)) {
		c := cases[name]
		for _, storeKind := range []string{"memory", "sqlite"} {
			for _, batch := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/batch=%v", name, storeKind, batch), func(t *testing.T) {
					dir := t.TempDir()
					writeFileMk(t, filepath.Join(dir, c.file), c.before)
					store, idx := indexOpenMemberRepo(t, storeKind, dir)
					writeFileMk(t, filepath.Join(dir, c.file), c.after)
					saveOpenMemberFile(t, idx, dir, c.file, batch)
					fresh, _ := indexOpenMemberRepo(t, storeKind, dir)
					want := openMemberEdgeState(fresh, graph.EdgeCalls)
					assert.Equal(t, want, openMemberEdgeState(store, graph.EdgeCalls))
					assert.True(t, slices.ContainsFunc(want, func(s string) bool { return strings.Contains(s, c.want) }), "fresh index binds %s: %v", c.want, want)
				})
			}
		}
	}
}

// A survivor that cannot bind (its type is not in the index) does not hide
// the receivers in its list: `a` binds although `s` comes first, in a fresh
// index and after a save. Two declared `size` methods keep the name fallback
// from choosing. Java records no receiver type on these calls, so both stay
// on one open row, as on main; the save still matches a fresh index.
func TestOpenMemberCallsBindPastAnOpenSurvivor(t *testing.T) {
	cases := map[string]struct{ file, src, comment, want string }{
		"python": {"p.py", "class A:\n    def size(self): return 1\n\nclass B:\n    def size(self): return 2\n\ndef use(s: Lib, a: A):\n    return s.size() + a.size()\n", "# saved\n", "A.size line="},
		"go":     {"p.go", "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\ntype B struct{}\n\nfunc (B) Size() int { return 2 }\n\nfunc use(s Lib, a A) int { return s.Size() + a.Size() }\n", "// saved\n", "A.Size line="},
		// The untyped call comes first: after a save, the open row still
		// belongs to s, as in a fresh index.
		"python, untyped first": {"p.py", "class A:\n    def size(self): return 1\n\nclass B:\n    def size(self): return 2\n\ndef use(x, s: Lib, a: A):\n    return x.size() + s.size() + a.size()\n", "# saved\n", "A.size line="},
		"java":                  {"P.java", "class A { int size() { return 1; } }\nclass B { int size() { return 2; } }\nclass P {\n  int use(Lib s, A a) { return s.size() + a.size(); }\n}\n", "// saved\n", ""},
	}
	for _, name := range slices.Sorted(maps.Keys(cases)) {
		c := cases[name]
		for _, storeKind := range []string{"memory", "sqlite"} {
			for _, batch := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/batch=%v", name, storeKind, batch), func(t *testing.T) {
					dir := t.TempDir()
					writeFileMk(t, filepath.Join(dir, c.file), c.src)
					store, idx := indexOpenMemberRepo(t, storeKind, dir)
					linked := func(state []string) bool {
						return slices.ContainsFunc(state, func(s string) bool { return strings.Contains(s, c.want) })
					}
					if c.want != "" {
						assert.True(t, linked(openMemberEdgeState(store, graph.EdgeCalls)), "a fresh index links %s", c.want)
					}
					writeFileMk(t, filepath.Join(dir, c.file), c.src+c.comment)
					saveOpenMemberFile(t, idx, dir, c.file, batch)
					fresh, _ := indexOpenMemberRepo(t, storeKind, dir)
					want := openMemberEdgeState(fresh, graph.EdgeCalls)
					assert.Equal(t, want, openMemberEdgeState(store, graph.EdgeCalls))
					if c.want != "" {
						assert.True(t, linked(want), "a fresh index of the saved file links %s: %v", c.want, want)
					}
				})
			}
		}
	}
}

// A generated line with hundreds of calls of one name keeps a bounded list,
// and a save still matches a fresh index.
func TestOpenMemberCallsOfALongLineAreCapped(t *testing.T) {
	var types, params, calls strings.Builder
	for i := range 200 {
		fmt.Fprintf(&types, "type T%d struct{}\n\n", i)
		if i > 0 {
			params.WriteString(", ")
			calls.WriteString(" + ")
		}
		fmt.Fprintf(&params, "p%d T%d", i, i)
		fmt.Fprintf(&calls, "p%d.Size()", i)
	}
	src := "package p\n\n" + types.String() + "func use(" + params.String() + ") int { return " + calls.String() + " }\n"
	for _, storeKind := range []string{"memory", "sqlite"} {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/batch=%v", storeKind, batch), func(t *testing.T) {
				dir := t.TempDir()
				writeFileMk(t, filepath.Join(dir, "p.go"), src)
				store, idx := indexOpenMemberRepo(t, storeKind, dir)
				var open []*graph.Edge
				for _, e := range store.GetOutEdges("repo/p.go::use") {
					if e.Kind == graph.EdgeCalls && graph.IsUnresolvedTarget(e.To) {
						open = append(open, e)
					}
				}
				require.Len(t, open, 1)
				assert.Len(t, graph.CoReceivers(open[0]), maxCoReceivers)
				writeFileMk(t, filepath.Join(dir, "p.go"), src+"// saved\n")
				saveOpenMemberFile(t, idx, dir, "p.go", batch)
				fresh, _ := indexOpenMemberRepo(t, storeKind, dir)
				assert.Equal(t, openMemberEdgeState(fresh, graph.EdgeCalls), openMemberEdgeState(store, graph.EdgeCalls))
			})
		}
	}
}

// When the resolver leaves a merged row open and the Go type check binds both
// calls, the check adds a link for each next to the open row, as it does for
// main's one open row. A later resolve pass keeps the three rows: the links,
// and the open row with the other receiver in its list.
func TestOpenMemberCallsKeepTheTypeCheckLinksBesideAnOpenRow(t *testing.T) {
	src := "package p\n\ntype X struct{}\n\nfunc (X) Size() int { return 1 }\n\ntype Y struct{}\n\nfunc (Y) Size() int { return 2 }\n\n" +
		"func use(a Ext, b Ext2) int { return a.Size() + b.Size() }\n"
	for _, storeKind := range []string{"memory", "sqlite"} {
		t.Run(storeKind, func(t *testing.T) {
			dir := t.TempDir()
			writeFileMk(t, filepath.Join(dir, "p.go"), src)
			store, idx := indexOpenMemberRepo(t, storeKind, dir)
			var open *graph.Edge
			for _, e := range store.GetOutEdges("repo/p.go::use") {
				if e.Kind == graph.EdgeCalls && graph.IsUnresolvedTarget(e.To) {
					require.Nil(t, open, "one open row")
					open = e
				}
			}
			require.NotNil(t, open)
			require.Len(t, graph.CoReceivers(open), 1)
			store.AddBatch(nil, []*graph.Edge{
				semantic.NewSemanticEdge("repo/p.go::use", "repo/p.go::X.Size", graph.EdgeCalls, "repo/p.go", open.Line, "go-types"),
				semantic.NewSemanticEdge("repo/p.go::use", "repo/p.go::Y.Size", graph.EdgeCalls, "repo/p.go", open.Line, "go-types"),
			})
			idx.ResolveAll()
			var links []string
			opens := 0
			for _, e := range store.GetOutEdges("repo/p.go::use") {
				if e.Kind != graph.EdgeCalls {
					continue
				}
				if graph.IsUnresolvedTarget(e.To) {
					opens++
					assert.Len(t, graph.CoReceivers(e), 1)
					continue
				}
				links = append(links, e.To)
			}
			sort.Strings(links)
			assert.Equal(t, 1, opens)
			assert.Equal(t, []string{"repo/p.go::X.Size", "repo/p.go::Y.Size"}, links)
		})
	}
}

// The trial reuse and the real one read node existence from the store once.
func TestExistenceMemoReadsTheStoreOnce(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "f.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "f.go"})
	counted := &countingExistence{Store: g}
	memo := newExistenceMemo(counted)
	for range 2 {
		got := graph.LookupExistingNodeIDs(memo, []string{"f.go::A", "f.go::B"})
		assert.Equal(t, map[string]struct{}{"f.go::A": {}}, got)
	}
	assert.Equal(t, 1, counted.reads)
}

type countingExistence struct {
	graph.Store
	reads int
}

func (c *countingExistence) ExistingNodeIDs(ids []string) map[string]struct{} {
	c.reads++
	return graph.LookupExistingNodeIDs(c.Store, ids)
}
