package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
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

// A re-parse evicts the rows derived from a file. A save that changes nothing
// they are derived from flags none of their passes, so they come back from the
// state read before the eviction, or by deriving them again when a later save
// or a retry joined the mutation.
func TestDerivedRowsSurviveJoinedSaves(t *testing.T) {
	comment := func(n int) string { return derivedRowsBox + fmt.Sprintf("\n// note %d\n", n) }
	shifted := "// moved down\n" + derivedRowsBox
	extra := derivedRowsFiles()["extra.go"]
	type save struct{ name, content string }
	for name, tc := range map[string]struct {
		saves []save
		retry func(*Indexer)
	}{
		"two comments":   {saves: []save{{"box.go", comment(1)}, {"box.go", comment(2)}}},
		"three comments": {saves: []save{{"box.go", comment(1)}, {"box.go", shifted}, {"box.go", comment(3)}}},
		"two files":      {saves: []save{{"box.go", comment(1)}, {"extra.go", extra + "\n// note\n"}}},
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
		"one save":                {saves: []save{{"box.go", comment(1)}}},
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
			f := newCatchupCarryFixture(t, files)
			before := allEdges(f.store)
			for _, kind := range []graph.EdgeKind{graph.EdgeAccessesField, graph.EdgeReadsEnv, graph.EdgeExecutesProcess, graph.EdgeImplements, graph.EdgeOverrides} {
				require.Contains(t, fmt.Sprint(before), fmt.Sprintf(" -%s-> ", kind), "the sample derives no such row")
			}
			require.Contains(t, fmt.Sprint(before), "callback_registration")

			for _, s := range tc.saves {
				files[s.name] = s.content
				if tc.retry == nil {
					f.park(t, s.name, s.content)
					continue
				}
				tc.retry(f.idx)
				path := filepath.Join(f.root, s.name)
				require.NoError(t, os.WriteFile(path, []byte(s.content), 0600))
				_, err := f.mi.incrementalReindexRepoRawMode("repo", []string{path}, f.watcher.pointRelationsMode(path, 0, nil))
				require.NoError(t, err)
			}
			_, err := f.idx.resumeCatchup(nil)
			require.NoError(t, err)
			require.Equal(t, allEdges(newCatchupCarryFixture(t, files).store), allEdges(f.store))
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
