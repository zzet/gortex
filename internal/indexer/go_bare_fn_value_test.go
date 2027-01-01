//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A bare name in a Go file is never a method: a struct key, a variable or a
// parameter named like one is no reference to it, in a new index and after a
// save. A function and a member are linked as before.
func TestGoBareNameIsNoReferenceToAMethod(t *testing.T) {
	const body = `package p

type tree struct{ path, label string }

func (t *tree) root() string { return t.path }

func (t *tree) label2() string { return "" }

func (t *tree) handler() {}

func handler() {}

type opts struct{ label2 string }

func param(root string) *tree { return &tree{path: root} }

func key() opts { return opts{label2: "x"} }

func variable() string {
	root := "x"
	return root
}

func function() { register(handler) }

func member(t *tree) {
	root := t.root
	register(root)
}
`
	root := t.TempDir()
	path := filepath.Join(root, "p.go")
	writeFile(t, filepath.Join(root, "go.mod"), "module example.com/p\n\ngo 1.22\n")
	writeFile(t, filepath.Join(root, "use.go"), "package p\n\nfunc register(any) {}\n")
	writeFile(t, path, body)
	mi, store := fnValueSQLiteMultiIndexer(t, root)

	check := func(when string) {
		t.Helper()
		var got []string
		for edge := range store.EdgesByKind(graph.EdgeReferences) {
			switch strings.TrimPrefix(edge.To, "repo/p.go::") {
			case "tree.root", "tree.label2", "tree.handler", "handler":
				got = append(got, strings.TrimPrefix(edge.From, "repo/p.go::")+" -> "+strings.TrimPrefix(edge.To, "repo/p.go::"))
			}
		}
		require.ElementsMatch(t, []string{"function -> handler", "member -> tree.root"}, got, when)
	}
	check("new index")

	writeFile(t, path, "// comment\n"+body)
	_, err := mi.IncrementalReindexRepo("repo", []string{path})
	require.NoError(t, err)
	check("comment saved")

	writeFile(t, path, strings.Replace(body, `return &tree{path: root}`, `return &tree{label: "y", path: root}`, 1))
	_, err = mi.IncrementalReindexRepo("repo", []string{path})
	require.NoError(t, err)
	check("body saved")
}
