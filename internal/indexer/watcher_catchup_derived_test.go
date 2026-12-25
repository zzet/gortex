//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const derivedRowsBox = `package sample

import "os/exec"

type Box struct {
	Base
	n int
}

func (b *Box) Area() int { return b.n }

func (b *Box) Set(v int) { b.n = v }

func (b *Box) Grow() { b.Set(1) }

func List() error { return exec.Command("ls").Run() }

func handle() {}

func Wire() {
	fn := handle
	register(fn)
}
`

const derivedRowsEnv = "package sample\n\nimport \"os\"\n\nfunc Home() string { return os.Getenv(\"SAMPLE_HOME\") }\n"

func derivedRowsFiles() map[string]string {
	return map[string]string{
		// Environment reads are derived only with this domain on.
		".gortex.yaml": "index:\n  coverage:\n    configs:\n      enabled: true\n",
		"go.mod":       "module sample.test/sample\n",
		"shape.go":     "package sample\n\ntype Shape interface{ Area() int }\n\ntype Base struct{}\n\nfunc (Base) Area() int { return 0 }\n\nfunc register(func()) {}\n",
		"box.go":       derivedRowsBox,
		"extra.go":     "package sample\n\ntype Wide interface{ Set(int) }\n\nfunc Clear(b *Box) { b.n = 0 }\n",
		// An environment read is a contract, and a save of a file with one is
		// never handed over before its resolve step.
		"env.go": derivedRowsEnv,
	}
}

// allEdges is every edge of the store, with what tells derived rows apart.
func allEdges(g graph.Store) []string {
	var out []string
	for _, edge := range g.AllEdges() {
		via, _ := edge.Meta["via"].(string)
		out = append(out, fmt.Sprintf("%s -%s-> %s @%s:%d %s", edge.From, edge.Kind, edge.To, edge.FilePath, edge.Line, via))
	}
	sort.Strings(out)
	return out
}

// requireFactsOfEdges checks that the stored reference facts are the ones the
// stored edges give.
func requireFactsOfEdges(t *testing.T, store *store_sqlite.Store) {
	t.Helper()
	stored := storedFacts(t, store)
	require.NoError(t, store.RebuildRefFactsForRepos([]string{"repo"}))
	require.Equal(t, storedFacts(t, store), stored)
}

// A declaration binds a call that waits in a file no save touched. That file's
// facts are written with the catch-up, also when it was parked before or after
// the resolver ran, or a later save joined it.
func TestParkedCatchupWritesReboundFacts(t *testing.T) {
	const declared = "package sample\n\nfunc Added() {}\n"
	for name, tc := range map[string]struct {
		saves  []string
		stages int
	}{
		"parked once":            {saves: []string{declared}},
		"joined":                 {saves: []string{declared, declared + "\n// note\n"}},
		"parked after resolving": {saves: []string{declared}, stages: 1},
		"parked before facts":    {saves: []string{declared}, stages: 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCatchupCarryFixture(t, map[string]string{
				"main.go":  "package sample\n",
				"other.go": "package sample\n\nfunc Use() { Added() }\n\nfunc Again() { Use() }\n",
			})
			var hold *catchupHold
			for _, content := range tc.saves {
				hold = f.park(t, "main.go", content)
			}
			for range tc.stages {
				parked, err := f.idx.resumeCatchup(hold)
				require.NoError(t, err)
				require.True(t, parked)
			}
			_, err := f.idx.resumeCatchup(nil)
			require.NoError(t, err)
			require.Contains(t, catchupEdges(f.store), "repo/other.go::Use -calls-> repo/main.go::Added @3")
			requireFactsOfEdges(t, f.store)
		})
	}
}

// A re-parse evicts the rows derived from a file. A save that changes nothing
// they are derived from flags none of their passes, so they come back from the
// state read before the eviction, or by deriving them again when a later save
// or a retry joined the mutation.
func TestDerivedRowsSurviveJoinedSaves(t *testing.T) {
	comment := func(n int) string { return derivedRowsBox + fmt.Sprintf("\n// note %d\n", n) }
	shifted := "// moved down\n" + derivedRowsBox
	twice := "// moved\n// further\n// down\n" + derivedRowsBox
	body := func(box string) string { return strings.Replace(box, "return b.n", "return b.n + 1", 1) }
	// Another type of the same shape above Box.
	joined := func(box string) string {
		return strings.Replace(box, "type Box struct", "type Crate struct{ Base }\n\nfunc (Crate) Area() int { return 3 }\n\ntype Box struct", 1)
	}
	extra := derivedRowsFiles()["extra.go"]
	// Passed by name, handle is also a plain read on the registration's line.
	byName := strings.Replace(derivedRowsBox, "fn := handle\n	register(fn)", "register(handle)", 1)
	require.NotEqual(t, derivedRowsBox, byName)
	type save struct{ name, content string } // empty content deletes the file
	for name, tc := range map[string]struct {
		box   string            // box.go before the saves, derivedRowsBox if empty
		more  map[string]string // files beside the sample
		saves []save
		retry func(*Indexer)
	}{
		"callback moves out of the call, then a comment": {box: byName, saves: []save{{"box.go", derivedRowsBox}, {"box.go", comment(1)}}},
		"a comment, then callback moves out of the call": {box: byName, saves: []save{{"box.go", byName + "\n// note\n"}, {"box.go", derivedRowsBox}}},
		"callback moves out of the call and back":        {box: byName, saves: []save{{"box.go", derivedRowsBox}, {"box.go", byName}}},
		"callback moves into the call and back":          {saves: []save{{"box.go", byName}, {"box.go", derivedRowsBox}}},
		"two comments":                                   {saves: []save{{"box.go", comment(1)}, {"box.go", comment(2)}}},
		"three comments":                                 {saves: []save{{"box.go", comment(1)}, {"box.go", shifted}, {"box.go", comment(3)}}},
		"moved twice":                                    {saves: []save{{"box.go", shifted}, {"box.go", twice}}},
		"moved and back":                                 {saves: []save{{"box.go", shifted}, {"box.go", derivedRowsBox}}},
		"moved, then a body changed":                     {saves: []save{{"box.go", shifted}, {"box.go", body(shifted)}}},
		"moved, then moved with a body changed":          {saves: []save{{"box.go", shifted}, {"box.go", body(twice)}}},
		"a body changed, then moved":                     {saves: []save{{"box.go", body(derivedRowsBox)}, {"box.go", body(twice)}}},
		"moved, then a type added above":                 {saves: []save{{"box.go", shifted}, {"box.go", joined(shifted)}}},
		"a type added above, then moved":                 {saves: []save{{"box.go", joined(derivedRowsBox)}, {"box.go", joined(twice)}}},
		"two files":                                      {saves: []save{{"box.go", comment(1)}, {"extra.go", extra + "\n// note\n"}}},
		"second removes a method": {saves: []save{{"box.go", comment(1)}, {"box.go", `package sample

type Box struct {
	Base
	n int
}

func (b *Box) Set(v int) { b.n = v }

func (b *Box) Grow() { b.Set(1) }

func handle() {}

func Wire() {
	fn := handle
	register(fn)
}
`}}},
		"second undoes the first": {saves: []save{{"box.go", "package sample\n\ntype Box struct{ n int }\n"}, {"box.go", derivedRowsBox}}},
		// The row read before the type's save says that it implements Shape.
		"a type saved, then its method's file deleted": {more: map[string]string{
			"crate.go":      "package sample\n\ntype Crate struct{}\n\nfunc Crates() any { return nil }\n",
			"crate_area.go": "package sample\n\nfunc (Crate) Area() int { return 3 }\n",
		}, saves: []save{{"crate.go", "package sample\n\ntype Crate struct{}\n\nfunc Crates() any { return Crate{} }\n"}, {"crate_area.go", ""}}},
		"one save": {saves: []save{{"box.go", comment(1)}}},
		"a retry joins": {saves: []save{{"box.go", comment(1)}}, retry: func(idx *Indexer) {
			idx.recordPendingResolutionRetry([]string{"repo/box.go"}, false, DerivedInvalidationPlan{Files: []string{"repo/box.go"}})
		}},
		"a retry joins an environment read": {saves: []save{{"env.go", derivedRowsEnv + "\n// note\n"}}, retry: func(idx *Indexer) {
			idx.recordPendingResolutionRetry([]string{"repo/env.go"}, false, DerivedInvalidationPlan{Files: []string{"repo/env.go"}})
		}},
		"a retry of another file joins": {saves: []save{{"box.go", comment(1)}}, retry: func(idx *Indexer) {
			idx.recordPendingResolutionRetry([]string{"repo/extra.go"}, false, DerivedInvalidationPlan{Files: []string{"repo/extra.go"}})
		}},
		"a full retry joins": {saves: []save{{"box.go", comment(1)}}, retry: func(idx *Indexer) {
			idx.recordPendingResolutionRetry(nil, true, DerivedInvalidationPlan{})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			files := derivedRowsFiles()
			if tc.box != "" {
				files["box.go"] = tc.box
			}
			maps.Copy(files, tc.more)
			f := newCatchupCarryFixture(t, files)
			before := allEdges(f.store)
			for _, kind := range []graph.EdgeKind{graph.EdgeAccessesField, graph.EdgeReadsEnv, graph.EdgeExecutesProcess, graph.EdgeImplements, graph.EdgeOverrides} {
				require.Contains(t, fmt.Sprint(before), fmt.Sprintf(" -%s-> ", kind), "the sample derives no such row")
			}
			if tc.box == "" {
				require.Contains(t, fmt.Sprint(before), "callback_registration")
			}
			if tc.more != nil {
				require.Contains(t, fmt.Sprint(before), "::Crate -implements-> ")
			}

			for _, s := range tc.saves {
				files[s.name] = s.content
				if tc.retry == nil && s.content != "" {
					f.park(t, s.name, s.content)
					continue
				}
				path := filepath.Join(f.root, s.name)
				if s.content == "" {
					delete(files, s.name)
					require.NoError(t, os.Remove(path))
				} else {
					tc.retry(f.idx)
					require.NoError(t, os.WriteFile(path, []byte(s.content), 0600))
				}
				_, err := f.mi.incrementalReindexRepoRawMode("repo", []string{path}, f.watcher.pointRelationsMode(path, 0, nil))
				require.NoError(t, err)
			}
			_, err := f.idx.resumeCatchup(nil)
			require.NoError(t, err)
			require.Equal(t, allEdges(newCatchupCarryFixture(t, files).store), allEdges(f.store))
		})
	}
}

// The type check links `res.StatusCode` to the field of net/http. Saves of
// several files that share one catch-up must not link it to the repository's
// only method of that name, whether they change a file's code or only its last
// comment. A function used as a value keeps its link for as long as it exists.
func TestJoinedSavesLinkNoFieldUseToAMethodOfTheSameName(t *testing.T) {
	const (
		serve = "package p\n\nimport (\n\t\"net/http\"\n\n\t\"example.com/p/sub\"\n)\n\n" +
			"func Good(res *http.Response) bool {\n\treturn res.StatusCode < 300\n}\n\n" +
			"func Keep() {\n\tfn := sub.Shared\n\tfn()\n}\n"
		limit  = "package p\n\ntype Limit struct{}\n\nfunc (Limit) StatusCode() int { return 413 }\n"
		sub    = "package sub\n\nfunc Shared() {}\n"
		note   = "\n// saved\n"
		field  = "ext::go:net/http::Response.StatusCode"
		method = "repo/limit.go::Limit.StatusCode"
		shared = "repo/sub/sub.go::Shared"
	)
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0") // check the types of a project this small too
	more := func(content, name string) string { return content + "\nfunc " + name + "() {}\n" }
	for _, tc := range []struct {
		name  string
		saves [][2]string
		gone  bool // the function used as a value
	}{
		{"the use first", [][2]string{{"serve.go", more(serve, "a")}, {"limit.go", more(limit, "b")}}, false},
		{"the use last", [][2]string{{"limit.go", more(limit, "b")}, {"serve.go", more(serve, "a")}}, false},
		{"the use twice", [][2]string{{"serve.go", more(serve, "a")}, {"limit.go", more(limit, "b")}, {"serve.go", more("// moved\n"+serve, "c")}}, false},
		{"a comment after the use", [][2]string{{"serve.go", more(serve, "a")}, {"limit.go", limit + note}}, false},
		{"a comment before the use", [][2]string{{"limit.go", limit + note}, {"serve.go", more(serve, "a")}}, false},
		{"a comment in the file of the use", [][2]string{{"serve.go", more(serve, "a")}, {"limit.go", more(limit, "b")}, {"serve.go", more(serve, "a") + note}}, false},
		{"the function's file first", [][2]string{{"sub/sub.go", more(sub, "b")}, {"serve.go", more(serve, "a")}}, false},
		{"the function's file last", [][2]string{{"serve.go", more(serve, "a")}, {"sub/sub.go", more(sub, "b")}}, false},
		{"without the function after the use", [][2]string{{"serve.go", more(serve, "a")}, {"sub/sub.go", "package sub\n"}}, true},
		{"without the function before the use", [][2]string{{"sub/sub.go", "package sub\n"}, {"serve.go", more(serve, "a")}}, true},
		{"without the function at the second save", [][2]string{{"sub/sub.go", more(sub, "b")}, {"serve.go", more(serve, "a")}, {"sub/sub.go", "package sub\n"}}, true},
		{"used no more", [][2]string{{"serve.go", more(serve, "a")}, {"limit.go", more(limit, "b")}, {"serve.go", strings.Replace(serve, "fn := sub.Shared", "fn := func() {}", 1)}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCatchupCarryFixtureFor(t, newTestRegistry(), map[string]string{
				"go.mod": "module example.com/p\n\ngo 1.22\n", "serve.go": serve, "limit.go": limit, "sub/sub.go": sub,
			}, goTypesManager(t))
			references := func(from string) []string {
				var out []string
				for _, edge := range f.store.GetOutEdges(from) {
					if edge.Kind == graph.EdgeReferences {
						out = append(out, edge.To)
					}
				}
				return out
			}
			require.Contains(t, references("repo/serve.go::Good"), field)
			require.NotContains(t, references("repo/serve.go::Good"), method)
			require.Contains(t, references("repo/serve.go::Keep"), shared)
			for _, s := range tc.saves {
				f.park(t, s[0], s[1])
			}
			_, err := f.idx.resumeCatchup(nil)
			require.NoError(t, err)
			require.NotContains(t, references("repo/serve.go::Good"), method)
			if tc.gone {
				require.NotContains(t, references("repo/serve.go::Keep"), shared)
			} else {
				require.Contains(t, references("repo/serve.go::Keep"), shared)
			}
		})
	}
}

// A go.mod can rebind edges of files nothing names, so the impact index must
// not be told a frontier when a later save took the work over.
func TestGoModuleChangeSurvivesAJoinedSave(t *testing.T) {
	f := newCatchupCarryFixture(t, derivedRowsFiles())
	f.park(t, "go.mod", "module sample.test/renamed\n")
	f.park(t, "box.go", derivedRowsBox+"\n// note\n")
	topology := &catchupTopology{}
	parked, err := f.idx.runCatchup(nil, true, topology)
	require.NoError(t, err)
	require.False(t, parked)
	require.True(t, topology.changed)
	require.Nil(t, topology.repoFrontier())
}

// A file can declare methods and no type. What it changes about them belongs
// to a type declared in another file, whose hierarchy must follow.
func TestMethodsOnlyFileUpdatesItsTypesHierarchy(t *testing.T) {
	const add = "package sample\n\nfunc (b *Box) Area() int { return 2 }\n"
	for name, tc := range map[string]struct{ before, after string }{
		"adds a method":            {"package sample\n\nfunc (b *Box) Other() {}\n", add},
		"changes a method's shape": {add, "package sample\n\nfunc (b *Box) Area(int) int { return 2 }\n"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{
				"go.mod":   "module sample.test/sample\n",
				"shape.go": "package sample\n\ntype Shape interface{ Area() int }\n\ntype Base struct{}\n\nfunc (Base) Area() int { return 0 }\n",
				"box.go":   "package sample\n\ntype Box struct{ Base }\n\ntype Plain struct{}\n",
				"area.go":  tc.before,
			}
			f := newCatchupCarryFixture(t, files)
			files["area.go"] = tc.after
			path := filepath.Join(f.root, "area.go")
			require.NoError(t, os.WriteFile(path, []byte(tc.after), 0600))
			_, err := f.mi.incrementalReindexRepoRawMode("repo", []string{path}, f.watcher.pointRelationsMode(path, 0, nil))
			require.NoError(t, err)
			hierarchy := func(g graph.Store) (out []string) {
				for _, edge := range allEdges(g) {
					if strings.Contains(edge, " -implements-> ") || strings.Contains(edge, " -overrides-> ") {
						out = append(out, edge)
					}
				}
				return out
			}
			require.Equal(t, hierarchy(newCatchupCarryFixture(t, files).store), hierarchy(f.store))
		})
	}
}
