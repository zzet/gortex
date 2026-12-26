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

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/resolver"
)

// Saving any file of a partial class must leave its members and base list on
// the one class symbol a fresh index gives them.
func TestIncrementalSaveKeepsCSharpPartialClassMerged(t *testing.T) {
	const partA = "namespace App;\npublic partial class Box {\n    public void A() { }\n}\n"
	const contract = "namespace App;\npublic interface IBox { }\npublic class Crate : IBox { }\n"

	for _, tc := range []struct {
		name, partB string
		implements  int
	}{
		{"with a base list", "namespace App;\npublic partial class Box : IBox {\n    public void B() { }\n}\n", 1},
		{"without references", "namespace App;\npublic partial class Box {\n    public void B() { }\n}\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			aPath, bPath := filepath.Join(dir, "A.cs"), filepath.Join(dir, "B.cs")
			writeFile(t, aPath, partA)
			writeFile(t, bPath, tc.partB)
			writeFile(t, filepath.Join(dir, "IBox.cs"), contract)

			idx, _ := newSQLiteIndexer(t)
			idx.SetRootPath(dir)
			_, err := idx.Index(dir)
			require.NoError(t, err)

			check := func(when string) {
				t.Helper()
				members := map[string]string{}
				implements := map[string]int{}
				for _, e := range idx.Graph().AllEdges() {
					switch e.Kind {
					case graph.EdgeMemberOf:
						if e.From == "A.cs::Box.A" || e.From == "B.cs::Box.B" {
							members[e.From] = e.To
						}
					case graph.EdgeImplements:
						if e.From != "IBox.cs::Crate" {
							implements[e.From]++
						}
					}
				}
				require.Equal(t, map[string]string{
					"A.cs::Box.A": "A.cs::Box",
					"B.cs::Box.B": "A.cs::Box",
				}, members, when)
				want := map[string]int{}
				if tc.implements > 0 {
					want["A.cs::Box"] = tc.implements
				}
				require.Equal(t, want, implements, when)
			}
			check("fresh index")

			writeFile(t, bPath, tc.partB+"// saved\n")
			_, err = idx.IncrementalReindexPaths(dir, []string{bPath})
			require.NoError(t, err)
			check("after saving B.cs")

			writeFile(t, aPath, partA+"// saved\n")
			writeFile(t, bPath, tc.partB+"// saved again\n")
			_, err = idx.IncrementalReindexPaths(dir, []string{aPath, bPath})
			require.NoError(t, err)
			check("after saving both files")
		})
	}
}

// csharpTypeLinks lists the member and base links of the C# types, and the
// types that were merged into another one.
func csharpTypeLinks(g graph.Store) []string {
	var links []string
	for _, e := range g.AllEdges() {
		switch e.Kind {
		case graph.EdgeMemberOf, graph.EdgeExtends, graph.EdgeImplements:
			links = append(links, fmt.Sprintf("%s %s %s", e.From, e.Kind, e.To))
		}
	}
	for _, n := range g.AllNodes() {
		if into, ok := n.Meta["partial_merged_into"]; ok {
			links = append(links, fmt.Sprintf("%s merged into %s", n.ID, into))
		}
	}
	sort.Strings(links)
	return links
}

// nestedSample is a file whose class holds the nested classes Person and
// Employee, as every other sample file does.
func nestedSample(outer string) string {
	return "namespace Samples\n{\n    public class " + outer + "\n    {\n" +
		"        public class Person\n        {\n            public string Name() { return \"" + outer + "\"; }\n        }\n\n" +
		"        public class Employee : Person\n        {\n            public string Title() { return Name(); }\n        }\n    }\n}\n"
}

func nestedSampleLinks(file string) []string {
	return []string{
		file + "::Employee extends " + file + "::Person",
		file + "::Employee.Title member_of " + file + "::Employee",
		file + "::Person.Name member_of " + file + "::Person",
	}
}

// Classes of two files are one class only as parts of the same `partial`
// type, after a fresh index and after each file is saved again.
func TestCSharpSameNamedTypesMergeOnlyAsPartsOfOneType(t *testing.T) {
	for _, tc := range []struct {
		name, one, two string
		want           []string
	}{
		{
			"nested in different classes", nestedSample("One"), nestedSample("Two"),
			append(nestedSampleLinks("One.cs"), nestedSampleLinks("Two.cs")...),
		},
		{
			"not partial",
			"namespace App;\nclass Program\n{\n    static void Main() { }\n}\n",
			"namespace App;\nclass Program\n{\n    static void Run() { }\n}\n",
			[]string{"One.cs::Program.Main member_of One.cs::Program", "Two.cs::Program.Run member_of Two.cs::Program"},
		},
		{
			"partial nested in a partial class",
			"namespace App;\npublic partial class Outer\n{\n    partial class Inner\n    {\n        void A() { }\n    }\n}\n",
			"namespace App;\npublic partial class Outer\n{\n    partial class Inner : System.IDisposable\n    {\n        public void Dispose() { }\n    }\n}\n",
			[]string{
				"One.cs::Inner implements unresolved::IDisposable",
				"One.cs::Inner.A member_of One.cs::Inner",
				"Two.cs::Inner merged into One.cs::Inner",
				"Two.cs::Inner.Dispose member_of One.cs::Inner",
				"Two.cs::Outer merged into One.cs::Outer",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]string{"One.cs": tc.one, "Two.cs": tc.two}
			for name, text := range files {
				writeFile(t, filepath.Join(dir, name), text)
			}
			idx, store := newSQLiteIndexer(t)
			idx.SetRootPath(dir)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			require.Equal(t, tc.want, csharpTypeLinks(store), "fresh index")

			for _, name := range []string{"One.cs", "Two.cs"} {
				path := filepath.Join(dir, name)
				for i, added := range []string{"// saved\n", "class Added" + name[:3] + " { }\n"} {
					files[name] += added
					writeFile(t, path, files[name])
					_, err = idx.IncrementalReindexPaths(dir, []string{path})
					require.NoError(t, err)
					require.Equal(t, tc.want, csharpTypeLinks(store), "after save %d of %s", i+1, name)
				}
			}
		})
	}
}

// An index of C# extractor version 28 holds the wrong merges, and the files
// behind them have not changed. The first pass after the update takes the
// merges back.
func TestCSharpUpgradeTakesBackWrongMerges(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "One.cs"), nestedSample("One"))
	writeFile(t, filepath.Join(dir, "Two.cs"), nestedSample("Two"))
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	want := append(nestedSampleLinks("One.cs"), nestedSampleLinks("Two.cs")...)
	require.Equal(t, want, csharpTypeLinks(store))

	// The rows version 28 stored: the types of Two.cs folded onto One.cs.
	for _, name := range []string{"Person", "Employee"} {
		canonical, fragment := "One.cs::"+name, "Two.cs::"+name
		for _, e := range store.GetInEdges(fragment) {
			e.To = canonical
			store.ReindexEdge(e, fragment)
		}
		for _, e := range store.GetOutEdges(fragment) {
			store.RemoveEdge(e.From, e.To, e.Kind)
			e.From = canonical
			store.AddEdge(e)
		}
		into, from := store.GetNode(canonical), store.GetNode(fragment)
		into.Meta["partial"] = true
		from.Meta["partial_merged_into"] = canonical
		store.AddBatch([]*graph.Node{into, from}, nil)
	}
	require.Contains(t, csharpTypeLinks(store), "Two.cs::Person.Name member_of One.cs::Person")
	state, found, err := store.GetRepoIndexState("")
	require.NoError(t, err)
	require.True(t, found)
	state.ExtractorVersions = snapshotJSON(t, map[string]int{"csharp": 28})
	require.NoError(t, store.SetRepoIndexState(state))

	res, err := idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Equal(t, 2, res.StaleFileCount)
	require.Equal(t, want, csharpTypeLinks(store))
	require.Nil(t, store.GetNode("One.cs::Person").Meta["partial"])

	res, err = idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Zero(t, res.StaleFileCount, "the files are read again once")
}

// csharpPartialSnapshot lists the hierarchy, member, and defines links of all
// C# symbols with their file and line, plus the partial merge markers.
// Base-list rows also carry confidence, the cross-repo flag, and the
// string Meta keys namespace narrowing and generic dispatch read.
func csharpPartialSnapshot(g graph.Store) []string {
	var out []string
	for _, e := range g.AllEdges() {
		switch e.Kind {
		case graph.EdgeImplements, graph.EdgeExtends, graph.EdgeOverrides, graph.EdgeMemberOf, graph.EdgeDefines:
			line := fmt.Sprintf("%s %s %s @%s:%d", e.From, e.Kind, e.To, e.FilePath, e.Line)
			if e.Kind == graph.EdgeImplements || e.Kind == graph.EdgeExtends {
				fqn, args := "", ""
				if e.Meta != nil {
					fqn, _ = e.Meta["target_fqn"].(string)
					args, _ = e.Meta["target_type_args"].(string)
				}
				line = fmt.Sprintf("%s conf=%.4f/%s xr=%t fqn=%s args=%s",
					line, e.Confidence, e.ConfidenceLabel, e.CrossRepo, fqn, args)
			}
			out = append(out, line)
		}
	}
	for _, n := range g.AllNodes() {
		if n.Language != "csharp" || n.Kind != graph.KindType {
			continue
		}
		if n.Meta["partial"] == true {
			out = append(out, fmt.Sprintf("%s partial", n.ID))
		}
		if into, ok := n.Meta["partial_merged_into"]; ok {
			out = append(out, fmt.Sprintf("%s merged into %s", n.ID, into))
		}
	}
	sort.Strings(out)
	return out
}

func freshCSharpPartialSnapshot(t *testing.T, files map[string]string) []string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		writeFile(t, filepath.Join(dir, name), content)
	}
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return csharpPartialSnapshot(store)
}

const csharpPartialContracts = "namespace App;\n\n" +
	"public interface IHalf { int Half(); }\n" +
	"public interface IOther { int Other(); }\n" +
	"public class Base { public virtual int Kind() { return 0; } }\n" +
	"public class AltBase { public virtual int Alt() { return 9; } }\n"

// csharpPartialMutation saves and deletes files of a project with partial classes.
type csharpPartialMutation struct {
	name    string
	initial map[string]string
	write   map[string]string
	remove  []string
	evict   bool // use EvictFile when deleting a single file
}

// runCSharpPartialMutations compares the links after each mutation with those of a
// new index of the same files.
func runCSharpPartialMutations(t *testing.T, cases []csharpPartialMutation) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			current := make(map[string]string, len(tc.initial))
			for name, content := range tc.initial {
				current[name] = content
				writeFile(t, filepath.Join(dir, name), content)
			}
			idx, store := newSQLiteIndexer(t)
			idx.SetRootPath(dir)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			require.Equal(t, freshCSharpPartialSnapshot(t, current), csharpPartialSnapshot(store), "initial index")

			var paths []string
			for name, content := range tc.write {
				current[name] = content
				p := filepath.Join(dir, name)
				writeFile(t, p, content)
				paths = append(paths, p)
			}
			for _, name := range tc.remove {
				delete(current, name)
				p := filepath.Join(dir, name)
				require.NoError(t, os.Remove(p))
				if tc.evict {
					idx.EvictFile(p)
				}
			}
			sort.Strings(paths)

			if len(tc.remove) > 0 && !tc.evict {
				res, err := idx.IncrementalReindexPaths(dir, nil)
				require.NoError(t, err)
				require.Equal(t, len(tc.write), res.StaleFileCount, "only written files are re-read from disk")
			} else if len(paths) > 0 {
				res, err := idx.IncrementalReindexPaths(dir, paths)
				require.NoError(t, err)
				require.Equal(t, len(paths), res.StaleFileCount, "only saved files are re-read from disk")
			}

			require.Equal(t, freshCSharpPartialSnapshot(t, current), csharpPartialSnapshot(store), "after save")
		})
	}
}

func TestCSharpPartialClassLinksMatchFreshIndexAfterSave(t *testing.T) {
	runCSharpPartialMutations(t, []csharpPartialMutation{
		{
			name: "remove interface in second part",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n}\n",
			},
			write: map[string]string{
				"B.cs": "namespace App;\n\npublic partial class Box\n{\n    public int Half() { return 2; }\n}\n",
			},
		},
		{
			name: "replace interface in second part",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box\n{\n    public int Other() { return 3; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n}\n",
			},
			write: map[string]string{
				"B.cs": "namespace App;\n\npublic partial class Box : IOther\n{\n    public int Half() { return 2; }\n}\n",
			},
		},
		{
			name: "remove base class in second part",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box\n{\n    public override int Kind() { return 1; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : Base\n{\n    public int Area() { return 2; }\n}\n",
			},
			write: map[string]string{
				"B.cs": "namespace App;\n\npublic partial class Box\n{\n    public int Area() { return 2; }\n}\n",
			},
		},
		{
			name: "replace base class in second part",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box\n{\n    public override int Alt() { return 4; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : Base\n{\n    public override int Kind() { return 1; }\n}\n",
			},
			write: map[string]string{
				"B.cs": "namespace App;\n\npublic partial class Box : AltBase\n{\n    public override int Kind() { return 1; }\n}\n",
			},
		},
		{
			name: "save first part keeps defines and base list from second part",
			initial: map[string]string{
				"A.cs": "namespace App;\n\npublic interface IHalf { int Half(); }\n\npublic partial class Box\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs": "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n}\n",
			},
			write: map[string]string{
				"A.cs": "namespace App;\n\npublic interface IHalf { int Half(); }\n\npublic partial class Box\n{\n    public int Area() { return 1; }\n    public int Volume() { return 3; }\n}\n",
			},
		},
		{
			name: "both parts name interface and second drops it",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n}\n",
			},
			write: map[string]string{
				"B.cs": "namespace App;\n\npublic partial class Box\n{\n    public int Half() { return 2; }\n}\n",
			},
		},
		{
			name: "both parts name interface and first drops it",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs":         "// offset\nnamespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n}\n",
			},
			write: map[string]string{
				"A.cs": "namespace App;\n\npublic partial class Box\n{\n    public int Area() { return 1; }\n}\n",
			},
		},
		{
			name: "remove second part of class",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box\n{\n    public int Half() { return 2; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Area() { return 1; }\n}\n",
			},
			write: map[string]string{
				"B.cs": "namespace App;\n\npublic class Unrelated { }\n",
			},
		},
		{
			name: "remove first part of class",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box : IOther\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n    public int Other() { return 3; }\n}\n",
			},
			write: map[string]string{
				"A.cs": "namespace App;\n\npublic class Unrelated { }\n",
			},
		},
		{
			name: "remove partial keyword in first part",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n}\n",
			},
			write: map[string]string{
				"A.cs": "namespace App;\n\npublic class Box\n{\n    public int Area() { return 1; }\n}\n",
			},
		},
	})
}

func TestCSharpPartialClassLinksMatchFreshIndexAfterDeletion(t *testing.T) {
	runCSharpPartialMutations(t, []csharpPartialMutation{
		{
			name: "delete second part file via reconcile",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box\n{\n    public int Half() { return 2; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Area() { return 1; }\n}\n",
			},
			remove: []string{"B.cs"},
		},
		{
			name: "delete first part file promotes remaining part",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box : IOther\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n    public int Other() { return 3; }\n}\n",
			},
			remove: []string{"A.cs"},
			evict:  true,
		},
		{
			name: "delete first of three parts promotes second as canonical",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box : IOther\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box\n{\n    public int Other() { return 3; }\n}\n",
				"C.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n}\n",
			},
			remove: []string{"A.cs"},
			evict:  true,
		},
		{
			name: "delete first part rebinds subclass extends to promoted part",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box\n{\n    public virtual int Area() { return 1; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n}\n",
				"Sub.cs":       "namespace App;\n\npublic class Crate : Box\n{\n}\n",
			},
			remove: []string{"A.cs"},
			evict:  true,
		},
	})
}

func TestCSharpPartialClassBaseNamesMatchFreshIndexAfterSave(t *testing.T) {
	runCSharpPartialMutations(t, []csharpPartialMutation{
		{
			name: "qualified base stays on the named namespace after saving one part",
			initial: map[string]string{
				"Other.cs": "namespace Other;\npublic interface IHalf { int Half(); }\n",
				"Rival.cs": "namespace Rival;\npublic interface IHalf { int Half(); }\n",
				"A.cs":     "namespace App;\n\npublic partial class Box\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs":     "namespace App;\n\npublic partial class Box : Other.IHalf\n{\n    public int Half() { return 2; }\n}\n",
			},
			write: map[string]string{
				"A.cs": "namespace App;\n\npublic partial class Box\n{\n    public int Area() { return 1; }\n    public int Volume() { return 3; }\n}\n",
			},
		},
		{
			name: "both parts name qualified base and second drops it",
			initial: map[string]string{
				"Other.cs": "namespace Other;\npublic interface IHalf { int Half(); }\n",
				"Rival.cs": "namespace Rival;\npublic interface IHalf { int Half(); }\n",
				"A.cs":     "namespace App;\n\npublic partial class Box : Other.IHalf\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs":     "namespace App;\n\npublic partial class Box : Other.IHalf\n{\n    public int Half() { return 2; }\n}\n",
			},
			write: map[string]string{
				"B.cs": "namespace App;\n\npublic partial class Box\n{\n    public int Half() { return 2; }\n}\n",
			},
		},
		{
			name: "both parts name generic base and first drops it",
			initial: map[string]string{
				"IHandler.cs": "namespace App;\npublic interface IHandler<T> { }\n",
				"Crate.cs":    "namespace App;\npublic class Crate { }\n",
				"A.cs":        "namespace App;\n\npublic partial class Box : IHandler<Crate>\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs":        "namespace App;\n\npublic partial class Box : IHandler<Crate>\n{\n    public int Half() { return 2; }\n}\n",
			},
			write: map[string]string{
				"A.cs": "namespace App;\n\npublic partial class Box\n{\n    public int Area() { return 1; }\n}\n",
			},
		},
		{
			name: "each part keeps its own file-scoped using resolution after save",
			initial: map[string]string{
				"One.cs": "namespace Lib1;\n\npublic interface ITag { }\n",
				"Two.cs": "namespace Lib2;\n\npublic interface ITag { }\n",
				"A.cs":   "using Lib1;\nnamespace App;\n\npublic partial class Box : ITag\n{\n}\n",
				"B.cs":   "using Lib2;\nnamespace App;\n\npublic partial class Box : ITag\n{\n}\n",
			},
			write: map[string]string{
				"A.cs": "// edited\nusing Lib1;\nnamespace App;\n\npublic partial class Box : ITag\n{\n}\n",
			},
		},
	})
}

func TestCSharpPartialClassLinksMatchFreshIndexAfterSavingSeveralFiles(t *testing.T) {
	runCSharpPartialMutations(t, []csharpPartialMutation{
		{
			name: "remove interface in B and add method in A at once",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n}\n",
			},
			write: map[string]string{
				"A.cs": "namespace App;\n\npublic partial class Box\n{\n    public int Area() { return 1; }\n    public int Volume() { return 3; }\n}\n",
				"B.cs": "namespace App;\n\npublic partial class Box\n{\n    public int Half() { return 2; }\n}\n",
			},
		},
		{
			name: "replace base and move interface from B to A at once",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box : Base\n{\n    public override int Kind() { return 1; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n    public override int Alt() { return 4; }\n}\n",
			},
			write: map[string]string{
				"A.cs": "// header\nnamespace App;\n\npublic partial class Box : AltBase, IHalf\n{\n    public override int Kind() { return 1; }\n}\n",
				"B.cs": "namespace App;\n\npublic partial class Box\n{\n    public int Half() { return 2; }\n    public override int Alt() { return 4; }\n}\n",
			},
		},
		{
			name: "both parts name interface and first drops it while third adds method at once",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs":         "// second\nnamespace App;\n\npublic partial class Box : IHalf\n{\n}\n",
				"C.cs":         "namespace App;\n\npublic partial class Box\n{\n    public int Volume() { return 3; }\n}\n",
			},
			write: map[string]string{
				"A.cs": "namespace App;\n\npublic partial class Box\n{\n    public int Area() { return 1; }\n}\n",
				"C.cs": "namespace App;\n\npublic partial class Box\n{\n    public int Half() { return 2; }\n}\n",
			},
		},
		{
			name: "remove part in B and shift line in A at once",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box : Base\n{\n    public override int Kind() { return 1; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n}\n",
			},
			write: map[string]string{
				"A.cs": "// shifted\nnamespace App;\n\npublic partial class Box : Base\n{\n    public override int Kind() { return 1; }\n}\n",
				"B.cs": "namespace App;\n\npublic class Other { }\n",
			},
		},
		{
			name: "delete B and edit A at once",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box\n{\n    public int Half() { return 2; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Area() { return 1; }\n}\n",
			},
			write: map[string]string{
				"A.cs": "// edited\nnamespace App;\n\npublic partial class Box\n{\n    public int Half() { return 2; }\n}\n",
			},
			remove: []string{"B.cs"},
		},
		{
			name: "delete A and edit C at once promotes B",
			initial: map[string]string{
				"Contracts.cs": csharpPartialContracts,
				"A.cs":         "namespace App;\n\npublic partial class Box : IOther\n{\n    public int Area() { return 1; }\n}\n",
				"B.cs":         "namespace App;\n\npublic partial class Box : Base\n{\n    public override int Kind() { return 1; }\n}\n",
				"C.cs":         "namespace App;\n\npublic partial class Box : IHalf\n{\n    public int Other() { return 3; }\n}\n",
			},
			write: map[string]string{
				"C.cs": "// edited\nnamespace App;\n\npublic partial class Box : IHalf\n{\n    public int Half() { return 2; }\n    public int Other() { return 3; }\n}\n",
			},
			remove: []string{"A.cs"},
		},
	})
}

// A save that renames a method resolves its callers again although their files
// were not saved. If a caller is part of a partial class, the class keeps its
// base list and overrides, in that save and in later ones.
func TestCSharpPartialClassKeepsBasesWhenMethodItCallsIsRenamed(t *testing.T) {
	check := func(method string) string {
		return "namespace App;\npublic static class Check { public static void " + method + "(object value) { } }\n"
	}
	part := func(bases, method, member string) string {
		return "namespace App;\npublic partial class Box" + bases + " {\n    public void " + method +
			"(object value) { Check.NotNull(value); }\n" + member + "}\n"
	}
	const kind = "    public override int Kind() { return 1; }\n"
	const alt = "    public override int Alt() { return 1; }\n"
	const half = "    public int Half() { return 2; }\n"
	type files = map[string]string
	renames := []files{{"Check.cs": check("NotNullOther")}, {"Check.cs": check("NotNullThird")}, {"Check.cs": check("NotNull")}}
	rename := renames[0]

	for _, tc := range []struct {
		name  string
		files files
		saves []files
	}{
		{"base in the first part", files{"A.cs": part(" : Base", "One", kind), "B.cs": part("", "Two", "")}, renames},
		{"base in the second part", files{"A.cs": part("", "One", ""), "B.cs": part(" : Base", "Two", kind)}, renames},
		{"interface and base in different parts", files{"A.cs": part(" : IHalf", "One", half), "B.cs": part(" : Base", "Two", kind)}, renames},
		{
			"base is partial as well",
			files{
				"A.cs":  part("", "One", ""),
				"B.cs":  part(" : Lid", "Two", kind),
				"L1.cs": "namespace App;\npublic partial class Lid { public void Three(object value) { Check.NotNull(value); } }\n",
				"L2.cs": "namespace App;\npublic partial class Lid : Base { public void Four(object value) { Check.NotNull(value); } }\n",
			},
			renames,
		},
		{
			"base in both parts, then in one",
			files{"A.cs": part(" : Base", "One", ""), "B.cs": part(" : Base", "Two", kind)},
			append(slices.Clone(renames), files{"A.cs": part("", "One", "")}, files{"A.cs": part(" : Base", "One", "")}, files{"B.cs": part("", "Two", kind)}),
		},
		{
			"second part saved in the same pass",
			files{"A.cs": part("", "One", ""), "B.cs": part(" : Base", "Two", kind)},
			[]files{{"Check.cs": check("NotNullOther"), "B.cs": part(" : AltBase", "Two", alt)}, {"Check.cs": check("NotNull")}},
		},
		{
			"first part saved in the same pass",
			files{"A.cs": part("", "One", ""), "B.cs": part(" : Base", "Two", kind)},
			[]files{{"Check.cs": check("NotNullOther"), "A.cs": part(" : IHalf", "One", half)}, {"Check.cs": check("NotNull")}},
		},
		{
			"lines of the second part move, then its base changes",
			files{"A.cs": part("", "One", ""), "B.cs": part(" : Base", "Two", kind)},
			[]files{{"B.cs": "// moved\n" + part(" : Base", "Two", kind)}, rename, {"B.cs": "// moved\n" + part(" : AltBase", "Two", alt)}},
		},
		{
			"lines of the first part move, then it gets a base",
			files{"A.cs": part("", "One", ""), "B.cs": part(" : Base", "Two", kind)},
			[]files{{"A.cs": "// moved\n" + part("", "One", "")}, rename, {"A.cs": "// moved\n" + part(" : IHalf", "One", half)}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			current := files{"Contracts.cs": csharpPartialContracts, "Check.cs": check("NotNull")}
			maps.Copy(current, tc.files)
			for name, content := range current {
				writeFile(t, filepath.Join(dir, name), content)
			}
			idx, store := newSQLiteIndexer(t)
			idx.SetRootPath(dir)
			_, err := idx.Index(dir)
			require.NoError(t, err)

			for i, saved := range tc.saves {
				maps.Copy(current, saved)
				var paths []string
				for name, content := range saved {
					paths = append(paths, filepath.Join(dir, name))
					writeFile(t, filepath.Join(dir, name), content)
				}
				sort.Strings(paths)
				_, err = idx.IncrementalReindexPaths(dir, paths)
				require.NoError(t, err)
				require.Equal(t, freshCSharpPartialSnapshot(t, current), csharpPartialSnapshot(store), "after save %d", i+1)
			}
		})
	}
}

// Every part of a partial class gives the parents and children of the class,
// each once, also when a part has a copy of its base rows, as after an index
// with semantic enrichment.
func TestCSharpClassHierarchyIsTheSameForEveryPart(t *testing.T) {
	dir := t.TempDir()
	class := func(namespace, declaration string) string {
		return "namespace " + namespace + ";\npublic " + declaration + " { }\n"
	}
	for name, content := range map[string]string{
		"Base.cs":  class("One", "class Base"),
		"IOne.cs":  class("One", "interface IOne"),
		"A.cs":     class("One", "partial class Box"),
		"B.cs":     class("One", "partial class Box : Base, IOne"),
		"Child.cs": class("One", "class Child : Box"),
		"Other.cs": class("Two", "class Other"),
		"C.cs":     class("Two", "partial class Box"),
		"D.cs":     class("Two", "partial class Box : Other"),
	} {
		writeFile(t, filepath.Join(dir, name), content)
	}
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	check := func() {
		t.Helper()
		for part, want := range map[string][][]string{
			"A.cs::Box": {{"A.cs::Box", "Base.cs::Base", "IOne.cs::IOne"}, {"A.cs::Box", "Child.cs::Child"}},
			"B.cs::Box": {{"A.cs::Box", "Base.cs::Base", "IOne.cs::IOne"}, {"A.cs::Box", "Child.cs::Child"}},
			"C.cs::Box": {{"C.cs::Box", "Other.cs::Other"}, {"C.cs::Box"}},
			"D.cs::Box": {{"C.cs::Box", "Other.cs::Other"}, {"C.cs::Box"}},
		} {
			for i, direction := range []query.HierarchyDirection{query.HierarchyUp, query.HierarchyDown} {
				sg := query.NewEngine(store).ClassHierarchy(part, direction, 1, false, query.QueryOptions{})
				var got []string
				for _, n := range sg.Nodes {
					got = append(got, n.ID)
				}
				require.ElementsMatch(t, want[i], got, "%s %s", part, direction)
				require.Len(t, sg.Edges, len(want[i])-1, "%s %s", part, direction)
			}
		}
	}
	check()
	store.AddEdge(&graph.Edge{From: "B.cs::Box", To: "Base.cs::Base", Kind: graph.EdgeExtends, FilePath: "B.cs", Line: 2})
	check()
	writeFile(t, filepath.Join(dir, "B.cs"), "// moved\n"+class("One", "partial class Box : Base, IOne"))
	_, err = idx.IncrementalReindexPaths(dir, []string{filepath.Join(dir, "B.cs")})
	require.NoError(t, err)
	check()
}

func TestCSharpPartialSaveCostDoesNotReadUntouchedParts(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"Contracts.cs": "namespace App;\npublic interface IHalf { int Half(); }\n",
		"A.cs":         "namespace App;\npublic partial class Box { public int Area() { return 1; } }\n",
		"B.cs":         "namespace App;\npublic partial class Box { public int Width() { return 2; } }\n",
		"C.cs":         "namespace App;\npublic partial class Box : IHalf { public int Half() { return 3; } }\n",
		"Unrelated.cs": "namespace App;\npublic partial class Other { public void M() { } }\n",
	}
	for name, content := range files {
		writeFile(t, filepath.Join(dir, name), content)
	}
	baseStore := graph.New()
	reg := parser.NewRegistry()
	reg.Register(languages.NewCSharpExtractor())
	cfg := config.Default().Index
	cfg.Workers = 1
	idx := New(baseStore, reg, cfg, zap.NewNop())
	idx.SetRootPath(dir)
	t.Cleanup(idx.Close)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	// Run a DeltaWriter save that removes C.cs's part of Box while A.cs and
	// B.cs remain untouched and contribute no base list. Make untouched files
	// unreadable on disk so any attempt to re-read them fails immediately.
	// chmod 0o000 does not block a read on Windows or when the test runs as
	// root; StaleFileCount below is what shows only C.cs was parsed.
	for _, untouched := range []string{"Contracts.cs", "A.cs", "B.cs", "Unrelated.cs"} {
		p := filepath.Join(dir, untouched)
		require.NoError(t, os.Chmod(p, 0o000))
		t.Cleanup(func() { _ = os.Chmod(p, 0o644) })
	}
	dw := graph.NewDeltaWriter(baseStore, graph.New())
	idx.graph = dw
	idx.resolver = resolver.New(dw)

	cPath := filepath.Join(dir, "C.cs")
	writeFile(t, cPath, "namespace App;\npublic class Standalone { }\n")
	files["C.cs"] = "namespace App;\npublic class Standalone { }\n"

	res, err := idx.IncrementalReindexPaths(dir, []string{cPath})
	require.NoError(t, err)
	require.Equal(t, 1, res.StaleFileCount, "only C.cs is parsed from disk")
	require.Equal(t, []string{cPath}, res.ReparsedFiles)

	stats := dw.DeltaStats()
	require.Zero(t, stats.SlowReads["AllNodes"], "partial reconciliation must not scan all nodes")
	require.Zero(t, stats.SlowReads["NodesByKind"], "partial reconciliation must not scan all types")
	require.Zero(t, stats.SlowReads["NodesByKindLang"], "partial reconciliation must not scan all C# types")
	require.False(t, dw.CoversPath("A.cs"), "A.cs keeps partial=true and must not be covered")
	require.False(t, dw.CoversPath("B.cs"), "B.cs contributes no base list and stays merged into A.cs, so its file is not read")
	require.False(t, dw.CoversPath("Unrelated.cs"))
	require.Equal(t, freshCSharpPartialSnapshot(t, files), csharpPartialSnapshot(dw))
}

func goCrossFileLinks(g graph.Store) []string {
	var out []string
	for _, e := range g.AllEdges() {
		switch e.Kind {
		case graph.EdgeMemberOf, graph.EdgeDefines, graph.EdgeCalls:
			out = append(out, fmt.Sprintf("%s %s %s @%s:%d", e.From, e.Kind, e.To, e.FilePath, e.Line))
		}
	}
	sort.Strings(out)
	return out
}

// A save that removes a type whose methods live in another file must leave the
// same member and call links a fresh index of the remaining files produces.
func TestGoSaveRemovingTypeWithMethodsInAnotherFileMatchesFreshIndex(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":      "module example.com/box\n\ngo 1.22\n",
		"box.go":      "package box\n\ntype Box struct{}\n",
		"box_area.go": "package box\n\nfunc (b Box) Area() int { return 1 }\n",
		"use.go":      "package box\n\nfunc Use() int { return Box{}.Area() }\n",
	}
	for name, content := range files {
		writeFile(t, filepath.Join(dir, name), content)
	}
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	files["box.go"] = "package box\n"
	writeFile(t, filepath.Join(dir, "box.go"), files["box.go"])
	_, err = idx.IncrementalReindexPaths(dir, []string{filepath.Join(dir, "box.go")})
	require.NoError(t, err)

	freshDir := t.TempDir()
	for name, content := range files {
		writeFile(t, filepath.Join(freshDir, name), content)
	}
	fresh, freshStore := newSQLiteIndexer(t)
	fresh.SetRootPath(freshDir)
	_, err = fresh.Index(freshDir)
	require.NoError(t, err)
	require.Equal(t, goCrossFileLinks(freshStore), goCrossFileLinks(store))
}

// Deleting the canonical part while resolver catch-up is deferred must still
// rebind a subclass that pointed at the removed canonical node.
func TestDeferredCatchupRebindsSubclassAfterDeletingFirstPartial(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"A.cs":   "namespace App;\npublic partial class Box { public virtual int Area() { return 1; } }\n",
		"B.cs":   "namespace App;\npublic partial class Box : IHalf { public int Half() { return 2; } }\n",
		"I.cs":   "namespace App;\npublic interface IHalf { int Half(); }\n",
		"Sub.cs": "namespace App;\npublic class Crate : Box { }\n",
	}
	for name, content := range files {
		writeFile(t, filepath.Join(dir, name), content)
	}
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(dir, "A.cs")))
	delete(files, "A.cs")
	mode := incrementalPathMode{detectDeletions: true, forceExplicitFiles: true}
	_, err = idx.incrementalWatcherPaths(dir, []string{filepath.Join(dir, "A.cs")}, mode)
	require.NoError(t, err)

	var extends string
	for _, e := range store.AllEdges() {
		if e.Kind == graph.EdgeExtends && strings.Contains(e.From, "Crate") {
			extends = e.To
		}
	}
	require.Equal(t, "B.cs::Box", extends)
	require.Nil(t, store.GetNode("A.cs::Box"))
	require.NotNil(t, store.GetNode("B.cs::Box"))
}

// Two types share a name in different namespaces. A partial class names one of
// them as its base. Saving one part must leave the same resolved base, Meta,
// and confidence a fresh index produces.
func TestCSharpPartialQualifiedBaseMatchesFreshIndexAfterSave(t *testing.T) {
	files := map[string]string{
		"Other.cs": "namespace Other;\npublic interface IHalf { int Half(); }\n",
		"Rival.cs": "namespace Rival;\npublic interface IHalf { int Half(); }\n",
		"A.cs":     "namespace App;\npublic partial class Box { public int Area() { return 1; } }\n",
		"B.cs":     "namespace App;\npublic partial class Box : Other.IHalf { public int Half() { return 2; } }\n",
	}
	dir := t.TempDir()
	for name, content := range files {
		writeFile(t, filepath.Join(dir, name), content)
	}
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	require.Equal(t, freshCSharpPartialSnapshot(t, files), csharpPartialSnapshot(store), "fresh index")

	files["A.cs"] = files["A.cs"] + "// saved\n"
	writeFile(t, filepath.Join(dir, "A.cs"), files["A.cs"])
	_, err = idx.IncrementalReindexPaths(dir, []string{filepath.Join(dir, "A.cs")})
	require.NoError(t, err)
	require.Equal(t, freshCSharpPartialSnapshot(t, files), csharpPartialSnapshot(store), "after saving A.cs")

	var implements *graph.Edge
	for _, e := range store.AllEdges() {
		if e.Kind == graph.EdgeImplements && strings.Contains(e.From, "Box") {
			implements = e
		}
	}
	require.NotNil(t, implements)
	require.Equal(t, "Other.cs::IHalf", implements.To)
	require.Equal(t, "Other.IHalf", implements.Meta["target_fqn"])
}

// A Go metadata-only stage stays independent when an evicted sibling method
// points at its type. The C# partial incoming-edge check must not apply here.
func TestMetadataStageIndependentGoMemberOfFromEvictedSibling(t *testing.T) {
	stage := &incrementalBatchStage{
		graphPath: "box.go",
		priorNodes: []*graph.Node{{
			ID: "box.go::Box", Kind: graph.KindType, Name: "Box",
			FilePath: "box.go", Language: "go",
		}},
	}
	incoming := map[string][]*graph.Edge{
		"box.go::Box": {{
			From: "box_area.go::Box.Area", To: "box.go::Box",
			Kind: graph.EdgeMemberOf, FilePath: "box_area.go", Line: 3,
		}},
	}
	evicted := map[string]struct{}{"box_area.go::Box.Area": {}}
	require.True(t, metadataStageIndependent(stage, nil, evicted, incoming))
}

func TestCSharpPartialNodeFalseForPlainClass(t *testing.T) {
	plain := &graph.Node{
		ID: "A.cs::Box", Kind: graph.KindType, Name: "Box",
		FilePath: "A.cs", Language: "csharp",
		Meta: map[string]any{"scope_ns": "App"},
	}
	require.False(t, csharpPartialNode(plain))
}
