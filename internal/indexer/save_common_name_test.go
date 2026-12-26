//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A declaration that goes away leaves its callers unresolved, and the save that
// brings it back must bind them again. The callers are then among all unresolved
// references to the name, which can be more than one admission takes. Without
// the pages, a method moved to another file lost its callers until a whole-graph
// resolve.
func TestSaveThatBringsBackACommonNameBindsItsCallers(t *testing.T) {
	var many strings.Builder
	many.WriteString("package sample\nfunc Many(v any) {\n")
	for range graph.MaxIncomingSourceCandidateRows + 1 {
		many.WriteString("\tv.Close()\n")
	}
	many.WriteString("}\n")
	const (
		// Two more methods of the name, or a caller binds to the only one left.
		types   = "package sample\ntype File struct{}\ntype Conn struct{}\nfunc (c *Conn) Close() {}\ntype Pipe struct{}\nfunc (p *Pipe) Close() {}\n"
		method  = "func (f *File) Close() {}\n"
		renamed = "func (f *File) Shut() {}\n"
	)
	files := map[string]string{
		"many.go":   many.String(),
		"file.go":   types + method,
		"other.go":  "package sample\n",
		"caller.go": "package sample\nfunc Use(f *File, c *Conn) {\n\tf.Close()\n\tc.Close()\n}\n",
	}
	f := newCatchupCarryFixture(t, files)
	require.Greater(t, len(f.store.GetInEdges(graph.UnresolvedMarker+"*.Close")), graph.MaxIncomingSourceCandidateRows, "precondition")
	callee := func() string {
		for _, edge := range f.store.GetOutEdges("repo/caller.go::Use") {
			if edge.Kind == graph.EdgeCalls && edge.Line == 3 {
				return edge.To
			}
		}
		return ""
	}
	for _, save := range []struct{ name, content, callee string }{
		{"file.go", types + renamed, graph.UnresolvedMarker + "*.Close"},
		{"file.go", types + method, "repo/file.go::File.Close"},
		{"file.go", types, graph.UnresolvedMarker + "*.Close"},
		{"other.go", "package sample\n" + method, "repo/other.go::File.Close"},
	} {
		require.NoError(t, awaitCarriedTicket(t, f.save(t, save.name, save.content)).Err)
		require.Equal(t, save.callee, callee(), "after a save of %s", save.name)
		files[save.name] = save.content
		require.Equal(t, catchupEdges(newCatchupCarryFixture(t, files).store), catchupEdges(f.store), "a save of %s differs from a new index", save.name)
	}
}
