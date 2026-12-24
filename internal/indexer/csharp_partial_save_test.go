package indexer

import (
	"fmt"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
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
