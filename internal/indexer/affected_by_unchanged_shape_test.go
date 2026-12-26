//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// reportedChanges saves content over name and returns the names whose callers
// the save re-resolves.
func reportedChanges(t *testing.T, f *catchupCarryFixture, name, content string) []string {
	t.Helper()
	changed, saves := []string{}, 0
	f.idx.affectedByDeltaHook = func(_ string, keys []string) {
		saves++
		for _, key := range keys {
			changed = append(changed, stableSymbolKeyName(key))
		}
	}
	path := filepath.Join(f.root, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	_, err := f.mi.incrementalReindexRepoRawMode("repo", []string{path}, f.watcher.pointRelationsMode(path, 0, nil))
	require.NoError(t, err)
	_, err = f.idx.resumeCatchup(nil)
	require.NoError(t, err)
	require.NotZero(t, saves, "the save compared nothing")
	return changed
}

// A save that adds a function leaves every other declaration as it was, so it
// must re-resolve nobody. The fresh extraction is compared with stored rows,
// and the store keeps one row for all results of one type.
func TestAddingAFunctionChangesNoOtherShape(t *testing.T) {
	for name, file := range map[string]struct{ content, added string }{
		"lib.go": {`package sample

import "io"

type T struct{}
type I interface{ M(a, b int) (x, y int) }

func init() {}
func init() {}

func Plain(a, b int) int                                   { return a }
func Named(in []*T) (kept, dropped []*T)                   { return in, nil }
func Anonymous() (string, string)                          { return "", "" }
func Apart() (T, error, *T)                                { return T{}, nil, nil }
func Blank(_ int, _ int) error                             { return nil }
func Unnamed(int, int, string) (int, error)                { return 0, nil }
func Generic[K comparable, V any](m map[K]V) (K, V)        { panic(0) }
func Callback(f func(int) (int, int)) (func(), func())     { return nil, nil }
func Same(r io.Reader, w io.Reader) (io.Reader, io.Reader) { return r, w }
func (t *T) Method(a, b *T) (*T, *T)                       { return a, b }
func (t *T) Twice(a int)                                   {}
func (a A) Twice() int                                     { return 0 }

type A struct{}
`, "\nfunc Added() {}\n"},
		"lib.rs": {"pub struct T;\n\npub fn pair(a: T, b: T) -> (T, T) {\n    (a, b)\n}\n\nimpl T {\n    pub fn both(&self, a: T) -> (T, T) {\n        (T, a)\n    }\n    pub fn twice(&self, a: u8) {}\n}\n\npub struct A {\n    size: u8,\n}\n\nimpl A {\n    pub fn twice(&self) -> u8 {\n        1\n    }\n    pub fn size(&self, more: u8) -> u8 {\n        self.size + more\n    }\n}\n",
			"\npub fn added() {}\n"},
		"lib.py": {"class T:\n    pass\n\nlimit = 1\nlimit = 2\n\ndef one(a: T, b: T) -> T:\n    return a\n\ndef one(a: T) -> T:\n    return a\n",
			"\ndef added():\n    pass\n"},
		"Lib.java": {"class T {\n    int size;\n    void twice(int a) {}\n    int twice(String b, int c) { return 1; }\n    int size(int more) { return size + more; }\n}\n\nclass A {\n    String twice() { return null; }\n}\n",
			"\nclass Added {\n    void added() {}\n}\n"},
		"lib.ts": {"export class T {}\nexport function pair(a: T): T;\nexport function pair(a: T, b: T): Map<T, T>;\nexport function pair(a: any, b?: any): any { return a }\n",
			"\nexport function added(): void {}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			registry := parser.NewRegistry()
			languages.RegisterAll(registry)
			f := newCatchupCarryFixtureFor(t, registry, map[string]string{"go.mod": "module sample.test/sample\n", name: file.content})
			require.Empty(t, reportedChanges(t, f, name, file.content+file.added))
		})
	}
}

// Among several declarations of one name a change is found in each, and so is another
// order of overloads: the first of them has the plain ID, whichever it is.
func TestAChangeInOneOfSeveralDeclarationsIsFound(t *testing.T) {
	const rust = "pub struct T;\nimpl T {\n    pub fn twice(&self, a: u8) {}\n}\npub struct A;\nimpl A {\n    pub fn twice(&self) {}\n}\n"
	const one, two = "    void twice(int a) {}\n", "    void twice(String b, int c) {}\n"
	java := func(methods string) string { return "class T {\n" + methods + "}\n" }
	for name, tc := range map[string]struct{ file, before, after string }{
		"rust, the first":     {"lib.rs", rust, strings.Replace(rust, "a: u8", "a: u16", 1)},
		"rust, the second":    {"lib.rs", rust, strings.Replace(rust, "(&self) {}", "(&self, b: u8) {}", 1)},
		"java, an overload":   {"Lib.java", java(one + two), java(one + strings.Replace(two, "int c", "long c", 1))},
		"java, another order": {"Lib.java", java(one + two), java(two + one)},
	} {
		t.Run(name, func(t *testing.T) {
			registry := parser.NewRegistry()
			languages.RegisterAll(registry)
			f := newCatchupCarryFixtureFor(t, registry, map[string]string{tc.file: tc.before})
			require.Equal(t, []string{"twice"}, reportedChanges(t, f, tc.file, tc.after))
		})
	}
}

// An overload has its line in its ID. Two lines above some that are two lines apart give
// one the ID that its neighbour had, which is news for the callers of both. One line does
// not, and those callers are not looked up again.
func TestAnOverloadThatGetsTheIDOfAnotherIsAChange(t *testing.T) {
	const above, more = "class T {\n", "    void f(int a) {}\n\n    void f(string b) {}\n\n    void f(int a, int b) {}\n}\n"
	for lines, want := range map[string][]string{"    //\n": {}, "    //\n    //\n": {"f"}} {
		registry := parser.NewRegistry()
		languages.RegisterAll(registry)
		f := newCatchupCarryFixtureFor(t, registry, map[string]string{"T.cs": above + more})
		require.Equal(t, want, reportedChanges(t, f, "T.cs", above+lines+more))
	}
}

// The store keeps the last node of an ID, an extraction can have several.
func TestTwoDeclarationsWithOneIDAreNoChange(t *testing.T) {
	method := func(line int, signature string) *graph.Node {
		return &graph.Node{ID: "lib.py::A.size", Kind: graph.KindMethod, Name: "size", FilePath: "lib.py", StartLine: line, Meta: map[string]any{"signature": signature}}
	}
	fresh := []*graph.Node{method(2, "def size(self)"), method(5, "def size(self, to)")}
	g := graph.New()
	g.AddBatch(fresh, nil)
	snap := &affectedBySnapshot{symbols: semanticShapeSet(g.GetFileNodes("lib.py"), symbolShapeAdjacency{})}
	require.Empty(t, affectedByDelta(g, snap, fresh))
	fresh[1] = method(5, "def size(self, to, by)")
	require.Len(t, affectedByDelta(g, snap, fresh), 1)
}

// A changed list of results is a change, also when it only repeats a type, and
// the callers end as a fresh index has them.
func TestChangedResultsReachTheCallers(t *testing.T) {
	lib := func(results string) string {
		return strings.ReplaceAll("package sample\n\ntype T struct{}\ntype U struct{}\n\nfunc (T) M() {}\nfunc (U) M() {}\n\nfunc Target() RESULTS { panic(0) }\nfunc (T) Method() RESULTS { panic(0) }\n", "RESULTS", results)
	}
	for _, change := range [][2]string{{"(T)", "(T, T)"}, {"(T, T)", "(T)"}, {"(T, U)", "(U, T)"}} {
		t.Run(change[0]+" to "+change[1], func(t *testing.T) {
			files := map[string]string{
				"go.mod": "module sample.test/sample\n",
				"lib.go": lib(change[0]),
				"one.go": "package sample\n\nfunc One() {\n\tx := Target()\n\tx.M()\n\tTarget().M()\n}\n",
				"two.go": "package sample\n\nfunc Two(t T) {\n\tx, y := Target()\n\tx.M()\n\ty.M()\n\tv, _ := t.Method()\n\tv.M()\n}\n",
			}
			f := newCatchupCarryFixture(t, files)
			files["lib.go"] = lib(change[1])
			require.ElementsMatch(t, []string{"Target", "Method"}, reportedChanges(t, f, "lib.go", files["lib.go"]))
			require.Equal(t, catchupEdges(newCatchupCarryFixture(t, files).store), catchupEdges(f.store))
		})
	}
}

// Which of two results of one type the stored row stands for depends on how
// it was written, so either has to compare equal to the fresh extraction.
func TestResultShapeIgnoresWhichRepeatedResultIsStored(t *testing.T) {
	shape := func(language string, position int) string {
		fn := &graph.Node{ID: "lib::F", Kind: graph.KindFunction, Name: "F", Language: language, Meta: map[string]any{"signature": "F() (T, T)"}}
		edge := &graph.Edge{From: fn.ID, To: "unresolved::T", Kind: graph.EdgeReturns, Meta: map[string]any{"position": position}}
		return symbolShapeFromAdjacency(fn, symbolShapeAdjacency{outEdges: map[string][]*graph.Edge{fn.ID: {edge}}})
	}
	require.Equal(t, shape("go", 0), shape("go", 1))
	require.Equal(t, shape("rust", 0), shape("rust", 1))
}
