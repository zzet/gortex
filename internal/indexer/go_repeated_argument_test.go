//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// `union(pair[0], pair[1])` passes `pair` to both parameters. Both links have
// to be there after an index, after a save of either file and in a store that
// is opened again.
func TestGoValuePassedTwiceKeepsBothArgumentLinks(t *testing.T) {
	const (
		callee = "package p\n\nfunc union(a, b string) {}\n\nfunc three(x, y, z int) {}\n\nfunc sum(l, r int) int { return l + r }\n\nfunc one(v int) int { return v }\n\nfunc rest(first int, more ...int) {}\n\ntype Rules struct{ Deny int }\n"
		caller = `package p

func Pair(pair [2]string) {
	union(pair[0], pair[1])
}

func Around(n, other int) {
	three(n, other, n)
}

func Rest(n int) {
	rest(n, n, n)
}

func Fields(g, t Rules) {
	three(g.Deny, 1, t.Deny)
}

func Nested(n int) {
	v := one(one(sum(n, n)))
	_ = v
}

func Once(s string) {
	union(s, "")
}
`
	)
	// "function: source -> parameter" of every argument link in use.go.
	links := func(g graph.Store) []string {
		var out []string
		for _, e := range g.AllEdges() {
			if e.Kind == graph.EdgeArgOf && e.FilePath == "use.go" {
				from := strings.TrimPrefix(strings.TrimPrefix(e.From, "use.go::"), "def.go::")
				if at := strings.Index(from, "@"); at >= 0 {
					from = from[:at]
				}
				out = append(out, from+" -> "+strings.TrimPrefix(e.To, "def.go::"))
			}
		}
		slices.Sort(out)
		return out
	}
	want := func(second string) []string {
		out := []string{
			"Pair#param:pair -> union#param:a",
			"Pair#param:pair -> union#param:" + second,
			"Around#param:n -> three#param:x",
			"Around#param:other -> three#param:y",
			"Around#param:n -> three#param:z",
			"Rest#param:n -> rest#param:first",
			"Rest#param:n -> rest#param:more",
			"Rules.Deny -> three#param:x",
			"Rules.Deny -> three#param:z",
			"Nested#param:n -> sum#param:l",
			"Nested#param:n -> sum#param:r",
			"one -> one#param:v",
			"sum -> one#param:v",
			"Once#param:s -> union#param:a",
		}
		slices.Sort(out)
		return out
	}

	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			def, use := filepath.Join(dir, "def.go"), filepath.Join(dir, "use.go")
			writeFile(t, def, callee)
			writeFile(t, use, caller)

			var idx *Indexer
			var store *store_sqlite.Store
			if backend == "sqlite" {
				idx, store = newSQLiteIndexer(t)
			} else {
				idx = newTestIndexer(graph.New())
			}
			_, err := idx.Index(dir)
			require.NoError(t, err)
			require.Equal(t, want("b"), links(idx.Graph()), "after the index")

			save := func(path, body string) {
				t.Helper()
				bumpMtime(t, path, body)
				_, err := idx.IncrementalReindexPaths(dir, []string{path})
				require.NoError(t, err)
			}
			save(use, caller+"\n// saved\n")
			require.Equal(t, want("b"), links(idx.Graph()), "after saving the caller")
			save(def, callee+"\n// saved\n")
			require.Equal(t, want("b"), links(idx.Graph()), "after saving the callee")

			// The callers are not read again when a parameter gets a new name.
			save(def, strings.Replace(callee, "a, b string", "a, c string", 1))
			require.Equal(t, want("c"), links(idx.Graph()), "after renaming a parameter")
			save(def, strings.Replace(callee, "a, b string", "a string", 1))
			save(def, callee)
			require.Equal(t, want("b"), links(idx.Graph()), "after removing a parameter and adding it again")

			require.NoError(t, idx.IndexFile(use))
			require.Equal(t, want("b"), links(idx.Graph()), "after a single-file save")
			if store != nil {
				require.True(t, materializeDataflowParamsInGraph(store))
				require.Equal(t, want("b"), links(store), "after a second whole pass")
			}
		})
	}
}
