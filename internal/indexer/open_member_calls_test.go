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

	t.Run("Go keeps the first typed call", func(t *testing.T) {
		in := []*graph.Edge{call(open, 3, graph.EdgeCalls, untyped), call(open, 3, graph.EdgeCalls, typedA), call(open, 3, graph.EdgeCalls, typedB)}
		before := slices.Clone(in)
		out := mergeOpenMemberCalls(in)
		require.Len(t, out, 1)
		assert.Same(t, in[1], out[0])
		assert.Equal(t, "A", out[0].Meta["receiver_type"])
		assert.Equal(t, []map[string]any{untyped, typedB}, graph.CoReceivers(out[0]))
		assert.Equal(t, before, in, "the input slice is not modified")
		assert.Equal(t, map[string]any{"receiver_type": "A"}, typedA, "the survivor's Meta is replaced, not mutated")
	})
	t.Run("Go keeps the first without a typed call", func(t *testing.T) {
		other := map[string]any{"receiver": "d"}
		in := []*graph.Edge{call(open, 3, graph.EdgeCalls, untyped), call(open, 3, graph.EdgeCalls, other)}
		out := mergeOpenMemberCalls(in)
		require.Len(t, out, 1)
		assert.Same(t, in[0], out[0])
		assert.Equal(t, []map[string]any{other}, graph.CoReceivers(out[0]))
	})
	t.Run("other languages keep the last", func(t *testing.T) {
		pyCall := func(meta map[string]any) *graph.Edge {
			return &graph.Edge{From: "f.py::use", To: open, Kind: graph.EdgeCalls, FilePath: "f.py", Line: 3, Meta: meta}
		}
		in := []*graph.Edge{pyCall(typedA), pyCall(typedB), pyCall(untyped)}
		out := mergeOpenMemberCalls(in)
		require.Len(t, out, 1)
		assert.Same(t, in[2], out[0])
		assert.Equal(t, []map[string]any{typedA, typedB}, graph.CoReceivers(out[0]))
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
		// The first call's type is not declared and the only Len method is
		// A's: the first call binds there by name and gives way to a's link.
		{name: "after an undeclared type", want: []string{"repo/p.go::A.Len"},
			src: "package p\n\ntype A struct{}\n\nfunc (A) Len() int { return 1 }\n\n" +
				"func use(b Ext, a A) int { return b.Len() + a.Len() }\n"},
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
	registry.Register(languages.NewKotlinExtractor())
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
		"python, untyped first": {"p.py", "class A:\n    def size(self): return 1\n\nclass B:\n    def size(self): return 2\n\ndef use(x, a: A, s: Lib):\n    return x.size() + a.size() + s.size()\n", "# saved\n", "A.size line="},
		// The only size method: the last call is the survivor, as on main,
		// so the row carries a's typed payload, not s's guess by name.
		"python, one method": {"p.py", "class A:\n    def size(self): return 1\n\ndef use(s: Lib, a: A):\n    return s.size() + a.size()\n", "# saved\n", "A.size line=5 origin=\"ast_resolved\""},
		"java":               {"P.java", "class A { int size() { return 1; } }\nclass B { int size() { return 2; } }\nclass P {\n  int use(Lib s, A a) { return s.size() + a.size(); }\n}\n", "// saved\n", ""},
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

// The receiver that can bind is declared in a later save, so the merged row
// waits on a stub of another file: binding it there tries the listed
// receivers too, and a later save of the caller matches a fresh index.
func TestOpenMemberCallsBindPastAnOpenSurvivorOnALaterDeclaration(t *testing.T) {
	const before = "class B:\n    def size(self): return 2\n\nclass C:\n    def size(self): return 3\n"
	const after = "class A:\n    def size(self): return 1\n\n" + before
	const use = "from ab import A, B, C\nfrom ext import Ext\n\n\ndef use(x, a: A, s: Ext):\n    return x.size() + a.size() + s.size()\n"
	for _, storeKind := range []string{"memory", "sqlite"} {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/batch=%v", storeKind, batch), func(t *testing.T) {
				dir := t.TempDir()
				writeFileMk(t, filepath.Join(dir, "ab.py"), before)
				writeFileMk(t, filepath.Join(dir, "use.py"), use)
				store, idx := indexOpenMemberRepo(t, storeKind, dir)
				writeFileMk(t, filepath.Join(dir, "ab.py"), after)
				saveOpenMemberFile(t, idx, dir, "ab.py", batch)
				writeFileMk(t, filepath.Join(dir, "use.py"), use+"# saved\n")
				saveOpenMemberFile(t, idx, dir, "use.py", batch)
				fresh, _ := indexOpenMemberRepo(t, storeKind, dir)
				want := openMemberEdgeState(fresh, graph.EdgeCalls)
				assert.True(t, slices.ContainsFunc(want, func(s string) bool { return strings.Contains(s, "A.size line=") }), "a fresh index links A.size: %v", want)
				assert.Equal(t, want, openMemberEdgeState(store, graph.EdgeCalls))
			})
		}
	}
}

// Two calls on a line bind to one method, and a later save declares one
// call's own method. After that save the line has main's links, and the
// graph matches a fresh index except where gap says. In the gaps, the calls
// bind to one method before the declaration exists and share one row, as on
// main; the save moves that row as main does and has no row left for the
// others. A fresh index, which sees the declaration from the start, keeps
// them all.
func TestOpenMemberCallsAfterALaterDeclarationMatchAFreshIndex(t *testing.T) {
	cases := map[string]struct {
		files       map[string]string
		save, later string
		want        []string
		gap         []string // targets a fresh index links that the save cannot
	}{
		// Main keeps a's row: use -> A.size.
		"python": {
			files: map[string]string{
				"a.py":   "class A:\n    def size(self): return 1\n",
				"use.py": "from a import A\nfrom lib import Lib\n\n\ndef use(s: Lib, a: A):\n    return s.size() + a.size()\n",
			},
			save: "lib.py", later: "class Lib:\n    def size(self): return 9\n",
			want: []string{"a.py::A.size", "lib.py::Lib.size"},
		},
		// Main keeps b's row, which the declaration moves to B.Len.
		"go": {
			files: map[string]string{
				"a.go":   "package p\n\ntype A struct{}\n\nfunc (A) Len() int { return 1 }\n",
				"b.go":   "package p\n\ntype B struct{ A }\n",
				"use.go": "package p\n\nfunc use(b B, a A) int { return b.Len() + a.Len() }\n",
			},
			save: "b.go", later: "package p\n\ntype B struct{ A }\n\nfunc (B) Len() int { return 2 }\n",
			want: []string{"a.go::A.Len", "b.go::B.Len"},
			gap:  []string{"repo/a.go::A.Len"},
		},
		// Main keeps s's typed row behind the untyped m["k"] call, and the
		// declaration of Ext moves it to Ext.Size. All three calls bind to
		// A.Size before Ext exists, so the save has no row left for a or m.
		"go, untyped first": {
			files: map[string]string{
				"a.go":   "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n",
				"use.go": "package p\n\nfunc use(m map[string]A, s Ext, a A) int { return m[\"k\"].Size() + s.Size() + a.Size() }\n",
			},
			save: "ext.go", later: "package p\n\ntype Ext struct{}\n\nfunc (Ext) Size() int { return 2 }\n",
			want: []string{"ext.go::Ext.Size"},
			gap:  []string{"repo/a.go::A.Size", "unresolved::*.Size"},
		},
		// Java records no receiver type: the line stays open, as on main.
		"java": {
			files: map[string]string{
				"A.java":   "class A {\n    int size() { return 1; }\n}\n",
				"Use.java": "class Use {\n    int use(Lib s, A a) {\n        return s.size() + a.size();\n    }\n}\n",
			},
			save: "Lib.java", later: "class Lib {\n    int size() { return 9; }\n}\n",
		},
		// Main keeps a's row, the last: use -> A.size. As in Go's case, s's
		// call shares that row before Lib exists, so the save has no row left
		// for Lib.size.
		"kotlin": {
			files: map[string]string{
				"A.kt":   "class A {\n    fun size(): Int = 1\n}\n",
				"Use.kt": "fun use(s: Lib, a: A): Int {\n    return s.size() + a.size()\n}\n",
			},
			save: "Lib.kt", later: "class Lib {\n    fun size(): Int = 9\n}\n",
			want: []string{"A.kt::A.size", "Lib.kt::Lib.size"},
			gap:  []string{"repo/Lib.kt::Lib.size"},
		},
	}
	for _, name := range slices.Sorted(maps.Keys(cases)) {
		c := cases[name]
		for _, storeKind := range []string{"memory", "sqlite"} {
			for _, batch := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/batch=%v", name, storeKind, batch), func(t *testing.T) {
					dir := t.TempDir()
					for f, src := range c.files {
						writeFileMk(t, filepath.Join(dir, f), src)
					}
					store, idx := indexOpenMemberRepo(t, storeKind, dir)
					writeFileMk(t, filepath.Join(dir, c.save), c.later)
					saveOpenMemberFile(t, idx, dir, c.save, batch)
					fresh, _ := indexOpenMemberRepo(t, storeKind, dir)
					want := openMemberEdgeState(fresh, graph.EdgeCalls)
					for _, target := range c.want {
						assert.True(t, slices.ContainsFunc(want, func(s string) bool { return strings.Contains(s, "-> repo/"+target+" ") }), "a fresh index links %s: %v", target, want)
					}
					for _, gap := range c.gap {
						want = slices.DeleteFunc(want, func(s string) bool { return strings.Contains(s, "-> "+gap+" ") })
					}
					assert.Equal(t, want, openMemberEdgeState(store, graph.EdgeCalls))
				})
			}
		}
	}
}

// Two calls on receivers of one type share a row. A save of the caller that
// gives one of them another type, not yet declared, leaves that call's link
// to the save's bind: the other call's resolved link is no claim on the row.
// Once the type is declared, its method gets the row, as on main.
func TestOpenMemberCallsOfOneTypeClaimNoRow(t *testing.T) {
	const a = "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n"
	use := func(params string) string {
		return "package p\n\nfunc use(" + params + ") int { return b.Size() + a.Size() }\n"
	}
	for _, storeKind := range []string{"memory", "sqlite"} {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/batch=%v", storeKind, batch), func(t *testing.T) {
				dir := t.TempDir()
				writeFileMk(t, filepath.Join(dir, "a.go"), a)
				writeFileMk(t, filepath.Join(dir, "use.go"), use("b A, a A"))
				store, idx := indexOpenMemberRepo(t, storeKind, dir)
				writeFileMk(t, filepath.Join(dir, "use.go"), use("b Ext, a A"))
				saveOpenMemberFile(t, idx, dir, "use.go", batch)
				writeFileMk(t, filepath.Join(dir, "ext.go"), "package p\n\ntype Ext struct{}\n\nfunc (Ext) Size() int { return 3 }\n")
				saveOpenMemberFile(t, idx, dir, "ext.go", batch)
				got := openMemberEdgeState(store, graph.EdgeCalls)
				assert.True(t, slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, "-> repo/ext.go::Ext.Size ") }), "Ext.Size is linked: %v", got)
			})
		}
	}
}

// A method renamed away and back. After each save the line keeps at least as
// many links and confirmations as main, which keeps one row per line from the
// start (want: main's count of each); the line may end on the other method of
// the two (Not covered). The caller's next save, with both methods there,
// brings back every link a fresh index has.
func TestOpenMemberCallsKeepTheirLinksOverARenameAwayAndBack(t *testing.T) {
	goAB := "package p\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n\ntype B struct{}\n\nfunc (B) Size() int { return 2 }\n"
	pyAB := "class A:\n    def size(self): return 1\n\nclass B:\n    def size(self): return 2\n"
	goTwo := "package p\n\nfunc use(a A, b B) int { return a.Size() + b.Size() }\n"
	type step struct{ links, confirmed int } // main's, after the save
	cases := map[string]struct {
		caller, src, decl, declSrc, renamed, from, comment string
		confirm                                            bool
		away, back                                         step
	}{
		// Main: A.Size after both saves.
		"go": {
			caller: "use.go", src: goTwo, decl: "ab.go", declSrc: goAB, comment: "// saved\n",
			renamed: strings.Replace(goAB, "(B) Size()", "(B) Size2()", 1), from: "repo/use.go::use",
			away: step{1, 0}, back: step{1, 0},
		},
		// Main: A.Size after both saves; the untyped call's open row was there
		// before the save (mergeRestubbedMemberCalls).
		"go, untyped first": {
			caller: "use.go", src: "package p\n\nfunc use(m map[string]A, a A, b B) int { return m[\"k\"].Size() + a.Size() + b.Size() }\n",
			decl: "ab.go", declSrc: goAB, comment: "// saved\n",
			renamed: strings.Replace(goAB, "(B) Size()", "(B) Size2()", 1), from: "repo/use.go::use",
			away: step{1, 0}, back: step{1, 0},
		},
		// Main: A.size by name after the rename away, none after the rename back.
		"python, untyped last": {
			caller: "use.py", src: "from ab import A, B\n\ndef use(a: A, b: B, x):\n    return a.size() + b.size() + x.size()\n",
			decl: "ab.py", declSrc: pyAB, comment: "# saved\n",
			renamed: strings.Replace(pyAB, "def size(self): return 2", "def size2(self): return 2", 1), from: "repo/use.py::use",
			away: step{1, 0}, back: step{0, 0},
		},
		// Confirmed by the type check, then A.Size renamed away and back. Main:
		// B.Size by name, then A.Size confirmed again.
		"go, confirmed, the other method renamed": {
			caller: "use.go", src: goTwo, decl: "ab.go", declSrc: goAB, comment: "// saved\n", confirm: true,
			renamed: strings.Replace(goAB, "(A) Size()", "(A) Size2()", 1), from: "repo/use.go::use",
			away: step{1, 0}, back: step{1, 1},
		},
	}
	links := func(store graph.Store, from string) (n, confirmed int) {
		for _, e := range store.GetOutEdges(from) {
			if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) {
				n++
				if e.Origin == "lsp_resolved" {
					confirmed++
				}
			}
		}
		return n, confirmed
	}
	for _, name := range slices.Sorted(maps.Keys(cases)) {
		c := cases[name]
		for _, storeKind := range []string{"memory", "sqlite"} {
			for _, batch := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/batch=%v", name, storeKind, batch), func(t *testing.T) {
					dir := t.TempDir()
					writeFileMk(t, filepath.Join(dir, c.caller), c.src)
					writeFileMk(t, filepath.Join(dir, c.decl), c.declSrc)
					store, idx := indexOpenMemberRepo(t, storeKind, dir)
					if c.confirm {
						var calls []*graph.Edge
						for _, e := range store.GetOutEdges(c.from) {
							if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) {
								semantic.ConfirmEdge(e, "go-types")
								calls = append(calls, e)
							}
						}
						if persister, ok := store.(graph.EdgeMetaBatchPersister); ok {
							persister.PersistEdgeAttributesBatch(calls)
						}
					}
					for _, s := range []struct {
						label, src string
						main       step
					}{{"after the rename away", c.renamed, c.away}, {"after the rename back", c.declSrc, c.back}} {
						writeFileMk(t, filepath.Join(dir, c.decl), s.src)
						saveOpenMemberFile(t, idx, dir, c.decl, batch)
						n, confirmed := links(store, c.from)
						assert.GreaterOrEqual(t, n, s.main.links, "links %s", s.label)
						assert.GreaterOrEqual(t, confirmed, s.main.confirmed, "confirmations %s", s.label)
					}

					writeFileMk(t, filepath.Join(dir, c.caller), c.src+c.comment)
					saveOpenMemberFile(t, idx, dir, c.caller, batch)
					fresh, _ := indexOpenMemberRepo(t, storeKind, dir)
					assert.Subset(t, openMemberCallTargets(store, c.from), openMemberCallTargets(fresh, c.from), "after the caller's next save")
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

// A save that gives one call of a shared line its earlier link back through
// its receiver type marks the other, left open, as the resolver's split does
// (#3591). A link bound by name marks nothing, and neither does another
// language.
func TestReuseMarksTheCallLeftOpenBesideALinkedOne(t *testing.T) {
	for name, tc := range map[string]struct {
		file, origin string
		marked       bool
	}{
		"go receiver typed":   {"p/t.go", graph.OriginASTResolved, true},
		"go by name":          {"p/t.go", graph.OriginTextMatched, false},
		"java receiver typed": {"p/T.java", graph.OriginASTResolved, false},
	} {
		t.Run(name, func(t *testing.T) {
			call := func(meta map[string]any) *graph.Edge {
				return &graph.Edge{From: tc.file + "::use", To: "unresolved::*.Code", Kind: graph.EdgeCalls, FilePath: tc.file, Line: 3, Meta: meta}
			}
			untyped := call(map[string]any{"return_usage": "condition"})
			typed := call(map[string]any{"receiver_type": "Status"})
			out, reused := reuseThenMergeOpenMemberCalls([]*graph.Edge{untyped, typed}, nil, func(edges []*graph.Edge) int {
				n := 0
				for _, e := range edges {
					if e.Meta["receiver_type"] == "Status" {
						e.To, e.Origin = "p/status.go::Status.Code", tc.origin
						n++
					}
				}
				return n
			})
			require.Equal(t, 1, reused)
			require.Len(t, out, 2)
			for _, e := range out {
				if graph.IsUnresolvedTarget(e.To) {
					assert.Equal(t, tc.marked, graph.CoReceiverSplit(e), "the call left open")
					assert.Nil(t, graph.CoReceivers(e))
				} else {
					assert.False(t, graph.CoReceiverSplit(e), "the linked call")
				}
			}
		})
	}
}
