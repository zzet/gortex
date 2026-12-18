//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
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

// goBindingSource is a.go with a method M of S whose receiver is recv and
// whose body returns body, and a function F (line 7) with the given result
// list and body lines, which end in a bare return.
func goBindingSource(recv, body, results string, lines ...string) string {
	return "package a\n\ntype S struct{ n int }\n\nfunc (" + recv + ") M() int { return " + body + " }\n\nfunc F() " + results + " {\n\t" + strings.Join(lines, "\n\t") + "\n\treturn\n}\n"
}

// isGoBindingNode reports a receiver or named-result node.
func isGoBindingNode(n *graph.Node) bool {
	return n.Meta["receiver"] == true || n.Meta["result"] == true
}

// isGoBindingID reports an ID shaped like a parameter, named result or
// receiver.
func isGoBindingID(id string) bool {
	return strings.Contains(id, "#param:")
}

// goBindingIDs returns the sorted IDs of the binding nodes in file.
func goBindingIDs(r graph.Reader, file string) []string {
	var out []string
	for _, n := range r.GetFileNodes(file) {
		if isGoBindingNode(n) {
			out = append(out, n.ID)
		}
	}
	slices.Sort(out)
	return out
}

// goBindingStale returns the edges of r with an end that looks like a
// binding but is not in want.
func goBindingStale(r graph.Reader, want []string) []string {
	var stale []string
	for _, e := range r.AllEdges() {
		for _, end := range []string{e.From, e.To} {
			if isGoBindingID(end) && !slices.Contains(want, end) && !strings.HasPrefix(end, "unresolved::") {
				stale = append(stale, string(e.Kind)+" "+e.From+" -> "+e.To)
			}
		}
	}
	return stale
}

const (
	goBindingM       = "a.go::S.M"
	goBindingF       = "a.go::F"
)

// Given an indexed file whose method M names its receiver and whose function
// F has a named result, when it is saved with the receiver and the result
// renamed and a result added, then with the receiver and results unnamed,
// then with the receiver named again, each save re-indexed through IndexFile
// or IncrementalReindexPaths on the in-memory and SQLite stores, then after
// each save the binding nodes are exactly those of the current source, and
// no node or edge of an earlier one remains.
func TestGoBindingNodesFollowIncrementalSaves(t *testing.T) {
	first := goBindingSource("s *S", "s.n", "(n int)", "_ = n")
	firstWant := []string{goBindingF + "#param:n", goBindingM + "#param:s"}
	saves := []struct {
		src  string
		want []string
	}{
		{goBindingSource("t *S", "t.n", "(m int, err error)", "_ = m"),
			[]string{goBindingF + "#param:err", goBindingF + "#param:m", goBindingM + "#param:t"}},
		{goBindingSource("*S", "0", "(int, error)", "_ = 1"), nil},
		{goBindingSource("s S", "s.n", "", "_ = 1"), []string{goBindingM + "#param:s"}},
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
				require.Equal(t, firstWant, goBindingIDs(g, "a.go"))
				for i, save := range saves {
					bumpMtime(t, file, save.src)
					if path == "IndexFile" {
						require.NoError(t, idx.IndexFile(file))
					} else {
						_, err := idx.IncrementalReindexPaths(dir, []string{file})
						require.NoError(t, err)
					}
					assert.Equal(t, save.want, goBindingIDs(g, "a.go"), "save %d", i)
					assert.Empty(t, goBindingStale(g, save.want), "save %d", i)
				}
			})
		}
	}
}

// Given a committed checkout whose method M names its receiver s and whose
// function F has a named result n, when the working copy renames s to t and
// n to m and adds a result err, and the working-tree generation is built by
// the edit-delta path, then the composed view holds exactly the binding
// nodes a clean index of the edited tree holds, and nothing is left of the
// old receiver or result: no node and no edge.
func TestGoBindingNodesFollowEditDelta(t *testing.T) {
	builderIsolateGit(t)
	store := builderOpenStore(t, "binding")
	repoDir := builderTempDir(t, "checkout-binding")
	builderGit(t, repoDir, "init", "--initial-branch=main")
	builderWriteTree(t, repoDir, map[string]string{
		"go.mod": "module example.com/a\n\ngo 1.22\n",
		"a.go":   goBindingSource("s *S", "s.n", "(n int)", "_ = n"),
	})
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-q", "-m", "base")
	builderIndex(t, store, repoDir)
	path := builderGraphPath(builderRepoPrefix, "a.go")
	m, f := path+"::S.M", path+"::F"
	require.Equal(t, []string{f + "#param:n", m + "#param:s"}, goBindingIDs(store, path))

	builder := builderNewBuilder(store)
	h := newDirtyChainBuilder(t, builder, store, repoDir, false)
	builderWriteFile(t, repoDir, "a.go", goBindingSource("t *S", "t.n", "(m int, err error)", "_ = m"))
	id, _, err := builder.BuildDirtyLayer(context.Background(), h.request())
	require.NoError(t, err)
	composed := dirtyChainComposed(t, store, []int64{id})
	clean := builderOpenStore(t, "binding-clean")
	builderIndex(t, clean, repoDir)

	want := []string{f + "#param:err", f + "#param:m", m + "#param:t"}
	assert.Equal(t, want, goBindingIDs(clean, path))
	assert.Equal(t, want, goBindingIDs(composed, path))
	for _, old := range []string{m + "#param:s", f + "#param:n"} {
		assert.Nil(t, composed.GetNode(old), old)
		assert.Empty(t, composed.GetOutEdges(old), old)
		assert.Empty(t, composed.GetInEdges(old), old)
	}
}

// Given an indexed function F(x) with two named results and a caller G,
// then F's signature shape is the one it has without the results' nodes, F's
// parameter position index holds only x, and G's argument flows into F's x:
// a named result is no declared parameter.
func TestGoNamedResultsLeaveTheFunctionShape(t *testing.T) {
	g := indexGoSource(t, `package a

func F(x int) (n int, err error) {
	n = x
	return
}

func G(k int) int { n, _ := F(k); return n }
`)
	const fn = "a.go::F"
	node := g.GetNode(fn)
	require.NotNil(t, node)
	results := []string{fn + "#param:n", fn + "#param:err"}
	for _, id := range results {
		require.NotNil(t, g.GetNode(id), id)
	}
	assert.Equal(t, map[string]map[int]string{fn: {0: fn + "#param:x"}}, buildParamPositionIndex(g, map[string]struct{}{fn: {}}))
	with := symbolShapeFor(g, node)
	for _, id := range results {
		g.RemoveEdgesExact(g.GetOutEdges(id))
	}
	assert.Equal(t, symbolShapeFor(g, node), with)
	var argOf []string
	for _, e := range g.GetInEdges(fn + "#param:x") {
		if e.Kind == graph.EdgeArgOf {
			argOf = append(argOf, e.From)
		}
	}
	assert.Contains(t, argOf, "a.go::G#param:k", "G's argument reaches F's x")
}

// Given a function whose named result out is read before an inner block
// declares its own out, and read again inside that block, when the
// repository is indexed and resolved, then the outer read binds to the
// result node and the inner read to the inner local.
func TestGoNamedResultReadsBindInScope(t *testing.T) {
	g := indexGoSource(t, `package a

func use(string) {}

func F() (out string) {
	use(out)
	if true {
		out := "x"
		use(out)
	}
	return
}
`)
	require.NotNil(t, g.GetNode("a.go::F#param:out"))
	reads := map[int]string{}
	for _, e := range g.GetOutEdges("a.go::F") {
		if e.Kind == graph.EdgeReads && strings.Contains(e.To, "out") {
			reads[e.Line] = e.To
		}
	}
	assert.Equal(t, "a.go::F#param:out", reads[6])
	assert.Equal(t, "a.go::F#local:out@+4", reads[9])
}
