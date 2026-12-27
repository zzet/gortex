//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// Reading a field is no use of a method of the same name in a package the file
// doesn't import. The link follows the import when a save adds or removes it.
func TestGoFieldReadIsNoUseOfAnUnrelatedMethod(t *testing.T) {
	const (
		field  = "package report\n\ntype entry struct{ Caption string }\n\nfunc title(e entry) string { return e.Caption }\n"
		method = "package report\n\nimport \"example.com/p/shapes\"\n\nfunc title(e *shapes.Shape) func() string {\n\tf := e.Caption\n\treturn f\n}\n"
	)
	root := t.TempDir()
	path := filepath.Join(root, "report", "report.go")
	writeFile(t, filepath.Join(root, "go.mod"), "module example.com/p\n\ngo 1.22\n")
	writeFileMk(t, filepath.Join(root, "shapes", "shape.go"), "package shapes\n\ntype Shape struct{}\n\nfunc (s *Shape) Caption() string { return \"shape\" }\n")
	writeFileMk(t, path, field)
	mi, store := fnValueSQLiteMultiIndexer(t, root)
	usesIn := func(store graph.Store) int {
		n := 0
		for _, edge := range store.GetInEdges("repo/shapes/shape.go::Shape.Caption") {
			if edge.Kind == graph.EdgeReferences && edge.From == "repo/report/report.go::title" {
				n++
			}
		}
		return n
	}
	uses := func() int { return usesIn(store) }
	require.Zero(t, uses(), "new index")
	for i, save := range []struct {
		body   string
		want   int
		reused bool
	}{{"// saved\n" + field, 0, false}, {method, 1, false}, {"// saved\n" + method, 1, true}, {field, 0, false}} {
		writeFile(t, path, save.body)
		before, _ := resolver.FnValueGateCounts()
		_, err := mi.IncrementalReindexRepo("repo", []string{path})
		require.NoError(t, err)
		require.Equal(t, save.want, uses(), "save %d", i)
		if reused, _ := resolver.FnValueGateCounts(); save.reused {
			require.Greater(t, reused, before, "save %d keeps the earlier link", i)
		}
	}

	writeFile(t, path, method)
	_, fresh := fnValueSQLiteMultiIndexer(t, root)
	require.Equal(t, 1, usesIn(fresh), "new index with the import")
}

// A function of the standard library passed as a value keeps its link, in a new
// index and after a save.
func TestGoStdlibFunctionValueIsLinked(t *testing.T) {
	const (
		value = "package clock\n\nimport \"time\"\n\nfunc source() func() time.Time {\n\t_ = time.Now()\n\tf := time.Now\n\treturn f\n}\n"
		field = "package clock\n\ntype tick struct{ Now int }\n\nfunc read(x tick) int {\n\ty := x.Now\n\treturn y\n}\n"
	)
	root := t.TempDir()
	path := filepath.Join(root, "clock", "clock.go")
	writeFile(t, filepath.Join(root, "go.mod"), "module example.com/p\n\ngo 1.22\n")
	writeFileMk(t, path, value)
	writeFileMk(t, filepath.Join(root, "clock", "tick.go"), field)
	mi, store := fnValueSQLiteMultiIndexer(t, root)
	uses := func() (from []string) {
		for _, edge := range store.GetInEdges("repo::stdlib::time::Now") {
			if edge.Kind == graph.EdgeReferences {
				from = append(from, edge.From)
			}
		}
		return from
	}
	want := []string{"repo/clock/clock.go::source"}
	require.Equal(t, want, uses(), "new index")
	writeFile(t, path, "// saved\n"+value)
	_, err := mi.IncrementalReindexRepo("repo", []string{path})
	require.NoError(t, err)
	require.Equal(t, want, uses(), "after a save")
}
