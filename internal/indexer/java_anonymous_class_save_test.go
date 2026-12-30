//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestReuseFromDropsTheLineOfAnonymousClasses(t *testing.T) {
	for id, want := range map[string]string{
		"a/A.java::A.run":                        "a/A.java::A.run",
		"a/A.java::Runnable$anon@12.run":         "a/A.java::Runnable$anon@.run",
		"a/A.java::Runnable$anon@7.run_L9":       "a/A.java::Runnable$anon@.run_L9",
		"a/A.java::X$anon@7.Y$anon@120.call":     "a/A.java::X$anon@.Y$anon@.call",
		"a/A.java::Runnable$anon@12.run#local:x": "a/A.java::Runnable$anon@.run#local:x",
	} {
		require.Equal(t, want, reuseFrom(id))
	}
}

// A line added above an anonymous class changes the names of its members. The
// calls the type check has linked stay linked.
func TestSaveKeepsConfirmedCallsOfMovedJavaAnonymousClass(t *testing.T) {
	const use = `package shop;

public class Use {
    Runnable make(final Source source) {
        return new Runnable() {
            @Override
            public void run() {
                source.open().next();
            }
        };
    }
}
`
	dir := t.TempDir()
	path := filepath.Join(dir, "Use.java")
	writeFile(t, path, use)
	writeFile(t, filepath.Join(dir, "Left.java"), "package shop;\n\npublic class Left {\n    public void next() {\n    }\n}\n")
	writeFile(t, filepath.Join(dir, "Right.java"), "package shop;\n\npublic class Right {\n    public void next() {\n    }\n}\n")
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	calls := func() []*graph.Edge {
		var out []*graph.Edge
		for _, e := range store.AllEdges() {
			if e.Kind == graph.EdgeCalls && strings.Contains(e.From, "$anon@") && strings.HasSuffix(e.To, ".next") {
				out = append(out, e)
			}
		}
		return out
	}
	before := calls()
	require.Len(t, before, 1)
	require.Equal(t, "Use.java::Runnable$anon@5.run", before[0].From)
	linked := *before[0]
	linked.To, linked.Origin, linked.Confidence = "Right.java::Right.next", graph.OriginASTResolved, 0.95
	require.True(t, store.RemoveEdge(before[0].From, before[0].To, before[0].Kind))
	store.AddEdge(&linked)

	writeFile(t, path, "// a line above\n"+use)
	_, err = idx.IncrementalReindexPaths(dir, []string{path})
	require.NoError(t, err)
	after := calls()
	require.Len(t, after, 1)
	require.Equal(t, "Use.java::Runnable$anon@6.run", after[0].From)
	require.Equal(t, "Right.java::Right.next", after[0].To)
	require.Equal(t, 9, after[0].Line)
}
