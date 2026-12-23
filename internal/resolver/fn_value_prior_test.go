package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A candidate whose registration gave way to a promoted read in the prior is
// reused while the read is there, and resolved once it is gone.
func TestFnValuePriorResolvesOnceThePromotedReadIsGone(t *testing.T) {
	const file = "src.go"
	for _, tc := range []struct {
		name, handler, from string
	}{
		{"same_registrar", file + "::handle", file + "::register"},
		{"renamed_registrar", file + "::handle", file + "::registerAll"},
		{"duplicate_declaration", file + "::T.handle_L9", file + "::register"},
	} {
		for _, readStays := range []bool{true, false} {
			name := tc.name + "/read_gone"
			if readStays {
				name = tc.name + "/read_stays"
			}
			t.Run(name, func(t *testing.T) {
				rows := func(from string, line int) (candidate, read *graph.Edge) {
					candidate = &graph.Edge{
						From: from, To: graph.FnValuePlaceholderMarker + "handle",
						Kind: graph.EdgeReferences, FilePath: file, Line: line,
						Meta: map[string]any{"via": fnValueCandidateVia, metaFnValueName: "handle"},
					}
					read = &graph.Edge{From: from, To: tc.handler, Kind: graph.EdgeReferences, FilePath: file, Line: line}
					return candidate, read
				}
				function := func(id, name string) *graph.Node {
					return &graph.Node{ID: id, Kind: graph.KindFunction, Name: name, FilePath: file}
				}
				handler := function(tc.handler, "handle")

				const priorFrom = file + "::register"
				candidate, read := rows(priorFrom, 3)
				prior := NewFnValuePrior()
				prior.AddFile(file, []*graph.Node{function(priorFrom, "register"), handler},
					map[string][]*graph.Edge{priorFrom: {candidate, read}})

				g := graph.New()
				candidate, read = rows(tc.from, 5)
				edges := []*graph.Edge{candidate}
				if readStays {
					edges = append(edges, read)
				}
				g.AddBatch([]*graph.Node{function(tc.from, "register"), handler}, edges)

				landed := ResolveFnValueCallbacksForFiles(g, []string{file}, prior)
				if readStays {
					require.Zero(t, landed)
					return
				}
				require.Equal(t, 1, landed)
				in := g.GetInEdges(tc.handler)
				require.Len(t, in, 1)
				require.True(t, isFnValueRegistration(in[0]))
				require.Equal(t, 5, in[0].Line)
			})
		}
	}
}
