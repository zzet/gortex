package indexer

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// indexGoSource indexes and resolves one Go file a.go on the in-memory graph.
func indexGoSource(t *testing.T, src string) *graph.Graph {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.go"), src)
	g := graph.New()
	idx := New(g, newTestRegistry(), config.IndexConfig{Workers: 1}, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return g
}

// Given a method that passes its named receiver to a function, when the
// repository is indexed and resolved, then the receiver's dataflow starts at
// the receiver node (arg_of into use), and no edge names unresolved::s.
func TestGoReceiverReadBindsToTheReceiverNode(t *testing.T) {
	const receiver = "a.go::S.M#param:s"
	g := indexGoSource(t, `package a

type S struct{ n int }

func (s *S) M(x int) int {
	use(s)
	return x + s.n
}

func use(*S) {}
`)
	require.NotNil(t, g.GetNode(receiver))
	var argOf []string
	for _, e := range g.GetOutEdges(receiver) {
		if e.Kind == graph.EdgeArgOf {
			argOf = append(argOf, e.To)
		}
	}
	assert.Contains(t, argOf, "a.go::use")
	for _, e := range g.AllEdges() {
		assert.NotEqual(t, "unresolved::s", e.From, "%s edge %s -> %s", e.Kind, e.From, e.To)
		assert.NotEqual(t, "unresolved::s", e.To, "%s edge %s -> %s", e.Kind, e.From, e.To)
	}
}

// Given a type T used by a parameter, and methods of T whose receivers are
// named in one source and unnamed in the other, when each is indexed and
// resolved, then find_usages(T) returns the same rows: a receiver adds no
// typed_as row.
func TestGoReceiverNamesLeaveTheTypeUsages(t *testing.T) {
	const src = `package a

type T struct{}

func (%s*T) M() {}

func (%sT) V() {}

func use(x *T) {}
`
	usages := func(named bool) []string {
		recv := ""
		if named {
			recv = "t "
		}
		g := indexGoSource(t, fmt.Sprintf(src, recv, recv))
		var rows []string
		for _, e := range query.NewEngine(g).FindUsages("a.go::T").Edges {
			rows = append(rows, string(e.Kind)+" "+e.From)
		}
		slices.Sort(rows)
		return rows
	}
	named := usages(true)
	assert.Contains(t, named, "typed_as a.go::use#param:x")
	assert.Equal(t, usages(false), named)
}

// goBindingSave is one saved version of a.go and the binding nodes (receiver,
// literal and named-result nodes of F and S.M) it must leave in the graph.
type goBindingSave struct {
	src  string
	want []string
}

// goBindingIDs returns the sorted IDs of the receiver, literal-binding and
// named-result nodes in a.go.
func goBindingIDs(r graph.Reader) []string {
	var out []string
	for _, n := range r.GetFileNodes("a.go") {
		if n.Meta["receiver"] == true || n.Meta["result"] == true ||
			strings.Contains(n.ID, "#closure@") && n.Kind != graph.KindClosure {
			out = append(out, n.ID)
		}
	}
	slices.Sort(out)
	return out
}

// Given an indexed file, when it is saved as each version in turn, each save
// re-indexed through IndexFile or IncrementalReindexPaths on the in-memory
// and SQLite stores, then after each save the binding nodes are exactly those
// of the current source, and no node or edge of an earlier one remains.
func TestGoBindingNodesFollowIncrementalSaves(t *testing.T) {
	method := func(recv, body string) string {
		return "package a\n\ntype S struct{ n int }\n\nfunc (" + recv + ") M() int { return " + body + " }\n"
	}
	const m = "a.go::S.M"
	first := method("s *S", "s.n")
	saves := []goBindingSave{
		{method("t *S", "t.n"), []string{m + "#param:t"}},
		{method("*S", "0"), nil},
		{method("s S", "s.n"), []string{m + "#param:s"}},
	}
	backends := map[string]func(t *testing.T) (*Indexer, graph.Store){
		"memory": func(t *testing.T) (*Indexer, graph.Store) {
			g := graph.New()
			return newTestIndexer(g), g
		},
		"sqlite": func(t *testing.T) (*Indexer, graph.Store) {
			return newSQLiteIndexer(t)
		},
	}
	for backend, open := range backends {
		for _, path := range []string{"IndexFile", "IncrementalReindexPaths"} {
			t.Run(backend+"/"+path, func(t *testing.T) {
				dir := t.TempDir()
				file := filepath.Join(dir, "a.go")
				writeFile(t, file, first)
				idx, g := open(t)
				_, err := idx.Index(dir)
				require.NoError(t, err)
				require.Equal(t, []string{m + "#param:s"}, goBindingIDs(g))
				for i, save := range saves {
					bumpMtime(t, file, save.src)
					if path == "IndexFile" {
						require.NoError(t, idx.IndexFile(file))
					} else {
						_, err := idx.IncrementalReindexPaths(dir, []string{file})
						require.NoError(t, err)
					}
					assert.Equal(t, save.want, goBindingIDs(g), "save %d", i)
					var stale []string
					for _, e := range g.AllEdges() {
						for _, end := range []string{e.From, e.To} {
							if strings.Contains(end, "#param:") && !slices.Contains(save.want, end) {
								stale = append(stale, string(e.Kind)+" "+e.From+" -> "+e.To)
							}
						}
					}
					assert.Empty(t, stale, "save %d", i)
				}
			})
		}
	}
}
