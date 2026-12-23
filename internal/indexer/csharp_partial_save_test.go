package indexer

import (
	"path/filepath"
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
