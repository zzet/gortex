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
`, "\nfunc Added() {}\n"},
		"lib.rs": {"pub struct T;\n\npub fn pair(a: T, b: T) -> (T, T) {\n    (a, b)\n}\n\nimpl T {\n    pub fn both(&self, a: T) -> (T, T) {\n        (T, a)\n    }\n}\n",
			"\npub fn added() {}\n"},
		"lib.py": {"class T:\n    pass\n\nlimit = 1\nlimit = 2\n\ndef one(a: T, b: T) -> T:\n    return a\n\ndef one(a: T) -> T:\n    return a\n",
			"\ndef added():\n    pass\n"},
		"lib.ts": {"export class T {}\nexport function pair(a: T): T;\nexport function pair(a: T, b: T): Map<T, T>;\nexport function pair(a: any, b?: any): any { return a }\n",
			"\nexport function added(): void {}\n"},
		// Methods of one name whose types don't stand in alphabetical order.
		"types.go": {"package sample\n\ntype Writer struct{}\ntype Reader struct{}\n\nfunc (*Writer) Close(force bool) error { return nil }\nfunc (*Reader) Close() error { return nil }\n",
			"\nfunc Added() {}\n"},
		"types.rs": {"pub struct Writer;\npub struct Reader;\n\nimpl Writer {\n    pub fn close(&self, force: bool) {}\n}\n\nimpl Reader {\n    fn close(&self) {}\n}\n",
			"\npub fn added() {}\n"},
		"types.py": {"class Writer:\n    def close(self, force):\n        pass\n\nclass Reader:\n    def close(self):\n        pass\n",
			"\ndef added():\n    pass\n"},
		"types.ts": {"export class Writer {\n  constructor(path: string) {}\n  close(force: boolean): void {}\n}\nexport class Reader {\n  constructor() {}\n  close(): void {}\n}\n",
			"\nexport function added(): void {}\n"},
		"Types.java": {"class Writer {\n    Writer(String path) {}\n    public void close(boolean force) {}\n}\n\nclass Reader {\n    Reader() {}\n    void close() {}\n}\n",
			"\nclass Added {}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			registry := parser.NewRegistry()
			languages.RegisterAll(registry)
			f := newCatchupCarryFixtureFor(t, registry, map[string]string{"go.mod": "module sample.test/sample\n", name: file.content})
			require.Empty(t, reportedChanges(t, f, name, file.content+file.added))
		})
	}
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

// Two methods of one name that exchange their parameters have changed, although
// the file holds the same declarations as before. Classes that only trade places
// have not.
func TestMethodsOfOneNameAreComparedByTheirClass(t *testing.T) {
	registry := parser.NewRegistry()
	languages.RegisterAll(registry)
	class := func(name, parameters string) string {
		return "export class " + name + " {\n  close(" + parameters + "): void {}\n}\n"
	}
	const force = "force: boolean"
	for _, classes := range [][2]string{{"Writer", "Reader"}, {"Reader", "Writer"}} {
		first, second := classes[0], classes[1]
		for name, c := range map[string]struct {
			content string
			changed []string
		}{
			"parameters exchanged": {class(first, "") + class(second, force), []string{"close"}},
			"names exchanged":      {class(second, force) + class(first, ""), []string{"close"}},
			"places exchanged":     {class(second, "") + class(first, force), []string{}},
		} {
			t.Run(first+" first/"+name, func(t *testing.T) {
				f := newCatchupCarryFixtureFor(t, registry, map[string]string{"types.ts": class(first, force) + class(second, "")})
				require.Equal(t, c.changed, reportedChanges(t, f, "types.ts", c.content+"export function added(): void {}\n"))
			})
		}
	}
}

// Who may use a method is compared the same way as its parameters.
func TestVisibilityOfOneNameDoesNotDependOnTheOrderGiven(t *testing.T) {
	writer := &graph.Node{ID: "Types.java::Writer.close", Kind: graph.KindMethod, Name: "close", StartLine: 2, Meta: map[string]any{"visibility": "public"}}
	reader := &graph.Node{ID: "Types.java::Reader.close", Kind: graph.KindMethod, Name: "close", StartLine: 6, Meta: map[string]any{"visibility": "private"}}
	require.Equal(t, visibilityByStableKey([]*graph.Node{writer, reader}), visibilityByStableKey([]*graph.Node{reader, writer}))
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
