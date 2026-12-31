package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A reference on the skip list in a file named by SetCarryOverFiles stays open
// in the incoming leg, reached by a method of that name another file of the
// pass declares, as the outgoing leg left it. Here the caller's file reaches
// only that method's package, so a name-only pick would take it. In a file not
// so named (one whose own bytes changed) the incoming leg still binds it, and
// so it does when the pass removed another declaration of the name (a deleted
// competitor leaves one candidate, as in a fresh index).
func TestIncomingLegKeepsTheCarryOversOfThePass(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, mode := range []string{"carry-over", "changed-file", "competitor-deleted"} {
			carryOver := mode != "changed-file"
			name := backend + "/" + mode
			t.Run(name, func(t *testing.T) {
				var g graph.Store = graph.New()
				if backend == "sqlite" {
					s, err := store_sqlite.Open(t.TempDir() + "/graph.sqlite")
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, s.Close()) })
					g = s
				}
				for _, n := range []*graph.Node{
					{ID: "app/mail.py", Kind: graph.KindFile, Name: "mail.py", Language: "python", FilePath: "app/mail.py"},
					{ID: "app/mail.py::parse", Kind: graph.KindFunction, Name: "parse", Language: "python", FilePath: "app/mail.py"},
					{ID: "lg/_io.py", Kind: graph.KindFile, Name: "_io.py", Language: "python", FilePath: "lg/_io.py"},
					{ID: "lg/_io.py::LoggingFile", Kind: graph.KindType, Name: "LoggingFile", Language: "python", FilePath: "lg/_io.py"},
					{ID: "lg/_io.py::LoggingFile.write", Kind: graph.KindMethod, Name: "write", Language: "python", FilePath: "lg/_io.py", Meta: map[string]any{"receiver": "LoggingFile"}},
					{ID: "sink/pipe.py", Kind: graph.KindFile, Name: "pipe.py", Language: "python", FilePath: "sink/pipe.py"},
				} {
					g.AddNode(n)
				}
				pipeWrite := &graph.Node{ID: "sink/pipe.py::Pipe.write", Kind: graph.KindMethod, Name: "write", Language: "python", FilePath: "sink/pipe.py", Meta: map[string]any{"receiver": "Pipe"}}
				if mode != "competitor-deleted" {
					g.AddNode(pipeWrite)
				}
				g.AddEdge(&graph.Edge{From: "app/mail.py", To: "lg/_io.py::LoggingFile", Kind: graph.EdgeImports, FilePath: "app/mail.py", Line: 3})
				call := &graph.Edge{From: "app/mail.py::parse", To: "unresolved::*.write", Kind: graph.EdgeCalls, FilePath: "app/mail.py", Line: 11,
					Meta: map[string]any{"py_object_receiver": true, "receiver_type": "StringIO"}}
				g.AddEdge(call)
				r := New(g)
				prior := map[string]DeclarationSurface{
					"app/mail.py": DeclarationSurfaceOf(g.GetFileNodes("app/mail.py")),
					"lg/_io.py":   DeclarationSurfaceOf(g.GetFileNodes("lg/_io.py")),
				}
				if mode == "competitor-deleted" {
					prior["sink/pipe.py"] = DeclarationSurfaceOf([]*graph.Node{pipeWrite})
				}
				if carryOver {
					r.SetPriorDeclarations(prior)
				}
				skipped := *call
				r.SetIncrementalSkip([]*graph.Edge{&skipped})
				if carryOver {
					r.SetCarryOverFiles([]string{"app/mail.py"})
				}
				r.ResolveFilesAndIncoming([]string{"app/mail.py", "lg/_io.py"})
				var to string
				for _, e := range g.GetOutEdges("app/mail.py::parse") {
					if e.Kind == graph.EdgeCalls {
						to = e.To
					}
				}
				if mode == "carry-over" {
					require.Equal(t, "unresolved::*.write", to)
				} else {
					require.Equal(t, "lg/_io.py::LoggingFile.write", to)
				}
			})
		}
	}
}
