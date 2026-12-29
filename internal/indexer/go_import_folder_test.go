//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A call into the standard library or another module never ends at a function
// of the repository that only stands in a folder of a similar name, with and
// without a go.mod, in a new index and after a save.
func TestGoCallEndsOnlyInTheImportedPackage(t *testing.T) {
	const body = `package use

import (
	"go/parser"
	"path"

	st "example.com/p/scheduler/testing"
)

func a() { path.Dir("a") }

func b() { parser.ParseFile(nil, "", nil, 0) }

func c() { st.MakePod() }
`
	files := map[string]string{
		"internal/graphpath/dir.go": "package graphpath\n\nfunc Dir(p string) string { return p }\n",
		"internal/parser/parse.go":  "package parser\n\nfunc ParseFile(p string) string { return p }\n",
		"api/pod/testing/make.go":   "package testing\n\nfunc MakePod() {}\n",
		"scheduler/testing/make.go": "package testing\n\nfunc MakePod() {}\n",
		"use/use.go":                body,
	}
	want := []string{"c -> scheduler/testing/make.go::MakePod"}
	for name, module := range map[string]string{"module": "module example.com/p\n\ngo 1.22\n", "no module": ""} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for file, src := range files {
				writeFileMk(t, filepath.Join(root, filepath.FromSlash(file)), src)
			}
			if module != "" {
				writeFile(t, filepath.Join(root, "go.mod"), module)
			}
			mi, store := fnValueSQLiteMultiIndexer(t, root)
			links := func() []string {
				var got []string
				for edge := range store.EdgesByKind(graph.EdgeCalls) {
					if store.GetNode(edge.To) != nil && !graph.IsStub(edge.To) && strings.HasPrefix(edge.From, "repo/use/") {
						got = append(got, strings.TrimPrefix(edge.From, "repo/use/use.go::")+" -> "+strings.TrimPrefix(edge.To, "repo/"))
					}
				}
				return got
			}
			require.ElementsMatch(t, want, links(), "new index")
			path := filepath.Join(root, "use", "use.go")
			writeFile(t, path, "// saved\n"+body)
			_, err := mi.IncrementalReindexRepo("repo", []string{path})
			require.NoError(t, err)
			require.ElementsMatch(t, want, links(), "after a save")
		})
	}
}
