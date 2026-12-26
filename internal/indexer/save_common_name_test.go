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
	// A save that changes no declaration keeps its callers and leaves the many
	// references to the name alone.
	f.logs.TakeAll()
	require.NoError(t, awaitCarriedTicket(t, f.save(t, "file.go", types+"func (f *File) Close() { missing() }\n")).Err)
	require.Equal(t, "repo/file.go::File.Close", callee())
	paged := f.logs.FilterMessage("resolver: incoming references resolved in pages").All()
	require.NotEmpty(t, paged)
	for _, entry := range paged {
		require.Equal(t, "incoming", entry.ContextMap()["leg"], "the cross-repo pass attempted them")
		require.Less(t, entry.ContextMap()["references"], int64(10))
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

// What a save leaves past its page limit keeps the resolution uncertified, and
// the next save of any file finishes it.
func TestSavePastThePageLimitIsFinishedByTheNextSave(t *testing.T) {
	const references = 2*graph.MaxIncomingSourceCandidateRows + 1
	files := map[string]string{
		"many.go":  "package sample\nfunc Many(v any) {\n" + strings.Repeat("\tv.Close()\n", references) + "}\n",
		"file.go":  "package sample\ntype File struct{}\n",
		"other.go": "package sample\n",
	}
	f := newCatchupCarryFixture(t, files)
	require.NotNil(t, f.idx.appliedResolution.Load(), "precondition")
	f.mi.incomingBacklog.SetPagesForTest(1)
	save := func(name, content string) {
		require.NoError(t, awaitCarriedTicket(t, f.save(t, name, content)).Err)
		files[name] = content
	}
	save("file.go", "package sample\ntype File struct{}\nfunc (f *File) Close() {}\n")
	require.True(t, f.idx.owesResolution())
	require.Nil(t, f.idx.appliedResolution.Load(), "an unfinished resolution was certified")
	// The backlog alone does not make a save wait for its relations.
	require.False(t, f.idx.hasPendingResolutionRetry())
	files["file.go"] += "func Free() {}\n"
	f.park(t, "file.go", files["file.go"])
	require.True(t, f.idx.owesResolution())
	for i := 0; f.idx.owesResolution(); i++ {
		require.Less(t, i, 4, "the saves do not finish the leg")
		save("other.go", "package sample\nfunc Other() {}\n"+strings.Repeat("// more\n", i+1)+strings.Repeat("func more() {}\n", i%2))
	}
	require.NotNil(t, f.idx.appliedResolution.Load())
	require.Equal(t, catchupEdges(newCatchupCarryFixture(t, files).store), catchupEdges(f.store))
}
