package analysis

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// Given unexported Go code extracted as the indexer stores it: a method and
// functions whose only incoming edges are the member_of edges of their own
// receiver, local, closure or type parameter, and a method of the same type that a
// function calls, when dead code is found through the candidate capability and
// through the fallback re-check, then the unused method and functions are
// reported, and neither the called method nor the type (its methods are
// member_of it) is reported.
func TestDeadCodeIgnoresOwnBindings(t *testing.T) {
	result, err := languages.NewGoExtractor().Extract("pkg/foo.go", []byte(`package foo

type server struct{}

func (s *server) handle() {
	y := 2
	_ = y
}

func (s *server) used() {}

func run(s *server) {
	x := 1
	f := func() int { return x }
	_ = f
	s.used()
}

func generic[T any]() {}
`))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(result.Nodes, result.Edges)
	for _, id := range []string{"pkg/foo.go::server.handle#param:s", "pkg/foo.go::server.handle#local:y@+2", "pkg/foo.go::run#closure@+3", "pkg/foo.go::generic#tparam:T"} {
		require.NotNil(t, g.GetNode(id), id)
	}
	g.AddEdge(&graph.Edge{From: "pkg/foo.go::run", To: "pkg/foo.go::server.used", Kind: graph.EdgeCalls, FilePath: "pkg/foo.go", Line: 16})
	for name, reader := range map[string]graph.Reader{"candidator": g, "fallback": legacyDeadCodeReader{g}} {
		reported := map[string]bool{}
		for _, entry := range FindDeadCode(reader, nil, nil) {
			reported[entry.ID] = true
		}
		for _, id := range []string{"pkg/foo.go::server.handle", "pkg/foo.go::run", "pkg/foo.go::generic"} {
			require.True(t, reported[id], fmt.Sprintf("%s: %s is used only by its own bindings", name, id))
		}
		require.False(t, reported["pkg/foo.go::server.used"], "%s: a called method is used", name)
		require.False(t, reported["pkg/foo.go::server"], "%s: a type with methods is used", name)
	}
}
