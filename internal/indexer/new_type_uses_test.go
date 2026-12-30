//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A type moves to a new file with imports. Its uses in the files that nobody saved follow
// it, although more calls wait for the names of its methods than a pass looks at.
func TestSaveMovesUsesWithTheirType(t *testing.T) {
	for _, tc := range []struct {
		name, ending, area, calls string
		language                  parser.Extractor
	}{
		{"java", ".java", "package shop;\n\nimport java.util.List;\n\nclass Area {\n    int size() { return 1; }\n}\n",
			"package shop;\n\npublic class Calls {\n    Area made() { return new Area(); }\n    int typed(Area a) { return 1; }\n}\n",
			languages.NewJavaExtractor()},
		{"csharp", ".cs", "using System.Linq;\n\nnamespace Shop;\n\nclass Area\n{\n    public int size() { return 1; }\n}\n",
			"namespace Shop;\n\npublic class Calls\n{\n    Area made() { return new Area(); }\n    int typed(Area a) { return 1; }\n}\n",
			languages.NewCSharpExtractor()},
	} {
		files := map[string]string{"app/shop/Area" + tc.ending: tc.area, "app/shop/Calls" + tc.ending: tc.calls,
			"app/shop/Many" + tc.ending: "class Many {}\n"}
		uses := func(w *startWorkspace) []string {
			var out []string
			for _, e := range w.store.AllEdges() {
				if e.FilePath == "app/shop/Calls"+tc.ending && strings.HasSuffix(e.To, "Area") {
					out = append(out, fmt.Sprintf("%d %s %s -> %s", e.Line, e.Kind, e.From, e.To))
				}
			}
			slices.Sort(out)
			return out
		}
		for _, how := range []string{"one file", "a batch"} {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				w := newStartWorkspace(t, files, tc.language)
				var waiting []*graph.Edge
				for i := range graph.MaxIncomingSourceCandidateRows {
					waiting = append(waiting, &graph.Edge{From: "app/shop/Many" + tc.ending + "::Many", To: graph.UnresolvedMarker + "*.size",
						Kind: graph.EdgeCalls, FilePath: "app/shop/Many" + tc.ending, Line: i + 1})
				}
				w.store.AddBatch(nil, waiting)
				old, moved := filepath.Join(w.repos[0].Path, "shop/Area"+tc.ending), filepath.Join(w.repos[0].Path, "shop/Shapes"+tc.ending)
				require.NoError(t, os.Remove(old))
				_, _, err := w.mi.incrementalEvictRepoRaw("app", "shop/Area"+tc.ending)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(moved, []byte(tc.area), 0o600))
				if how == "one file" {
					err = w.mi.GetIndexer("app").IndexFile(moved)
				} else {
					_, err = w.mi.IncrementalReindexRepo("app", []string{moved})
				}
				require.NoError(t, err)

				fresh := newStartWorkspace(t, map[string]string{"app/shop/Shapes" + tc.ending: tc.area, "app/shop/Calls" + tc.ending: tc.calls}, tc.language)
				want := uses(fresh)
				require.NotContains(t, strings.Join(want, "\n"), graph.UnresolvedMarker)
				require.Greater(t, len(want), 1)
				require.Equal(t, want, uses(w), "a new index of the same files")
			})
		}
	}
}

// A file is deleted and comes back as it was, as when a branch without it is looked at for
// a moment. The files that call its methods are read again without it, so their calls are
// new ones. They are linked when the file is back, although more references wait for one of
// its names than a pass looks at.
func TestCallsReturnWithTheirDeletedFile(t *testing.T) {
	schema := "class Schema:\n    def create_all(self):\n        return 1\n\n    def drop_all(self):\n        return 2\n\n    def get(self):\n        return 3\n"
	files := map[string]string{"app/shop/__init__.py": "", "app/shop/schema.py": schema, "app/shop/many.py": "class Many:\n    pass\n",
		"app/shop/calls.py": "def build(schema):\n    schema.create_all()\n    return schema.drop_all()\n"}
	calls := func(w *startWorkspace) []string {
		var out []string
		for _, e := range w.store.AllEdges() {
			if e.FilePath == "app/shop/calls.py" && e.Kind == graph.EdgeCalls {
				out = append(out, fmt.Sprintf("%d %s -> %s", e.Line, e.From, e.To))
			}
		}
		slices.Sort(out)
		return out
	}
	for _, how := range []string{"one file", "a batch"} {
		t.Run(how, func(t *testing.T) {
			w := newStartWorkspace(t, files, languages.NewPythonExtractor())
			want := calls(w)
			require.NotContains(t, strings.Join(want, "\n"), graph.UnresolvedMarker)
			require.Greater(t, len(want), 1)
			var waiting []*graph.Edge
			for i := range graph.MaxIncomingSourceCandidateRows {
				waiting = append(waiting, &graph.Edge{From: "app/shop/many.py::Many", To: graph.UnresolvedMarker + "*.get",
					Kind: graph.EdgeCalls, FilePath: "app/shop/many.py", Line: i + 1})
			}
			w.store.AddBatch(nil, waiting)
			path := filepath.Join(w.repos[0].Path, "shop/schema.py")
			require.NoError(t, os.Remove(path))
			_, err := w.mi.IncrementalReindexRepo("app", []string{path})
			require.NoError(t, err)
			require.Contains(t, strings.Join(calls(w), "\n"), graph.UnresolvedMarker, "the calls lead nowhere without the file")
			require.NoError(t, os.WriteFile(path, []byte(schema), 0o600))
			if how == "one file" {
				err = w.mi.GetIndexer("app").IndexFile(path)
			} else {
				_, err = w.mi.IncrementalReindexRepo("app", []string{path})
			}
			require.NoError(t, err)
			require.Equal(t, want, calls(w))
		})
	}
}
