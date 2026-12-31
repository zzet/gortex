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
// competitor leaves one candidate, as in a fresh index). A resolver that takes
// the pass's evidence over (InheritIncrementalEvidence, as the daemon's master
// resolver does) keeps the carry-over open too.
func TestIncomingLegKeepsTheCarryOversOfThePass(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, mode := range []string{"carry-over", "carry-over-inherited", "changed-file", "competitor-deleted"} {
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
					// Another reader read again with its own bytes, declaring a
					// write the caller does not reach.
					{ID: "net/tcp.py", Kind: graph.KindFile, Name: "tcp.py", Language: "python", FilePath: "net/tcp.py"},
					{ID: "net/tcp.py::Conn.write", Kind: graph.KindMethod, Name: "write", Language: "python", FilePath: "net/tcp.py", Meta: map[string]any{"receiver": "Conn"}},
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
				// The reader was read again with its own bytes: its digests
				// differ only by pass metadata, as in a whole index.
				readerBefore := g.GetFileNodes("app/mail.py")
				for i, n := range readerBefore {
					if n.ID == "app/mail.py::parse" {
						c := *n
						c.Meta = map[string]any{"pass": "earlier"}
						readerBefore[i] = &c
					}
				}
				tcpBefore := g.GetFileNodes("net/tcp.py")
				for i, n := range tcpBefore {
					if n.ID == "net/tcp.py::Conn.write" {
						c := *n
						c.Meta = map[string]any{"receiver": "Conn", "pass": "earlier"}
						tcpBefore[i] = &c
					}
				}
				prior := map[string]DeclarationSurface{
					"net/tcp.py":  DeclarationSurfaceOf(tcpBefore),
					"app/mail.py": DeclarationSurfaceOf(readerBefore),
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
					r.SetCarryOverFiles([]string{"app/mail.py", "net/tcp.py"})
				}
				if mode == "carry-over-inherited" {
					master := New(g)
					master.InheritIncrementalEvidence(r)
					r = master
				}
				r.ResolveFilesAndIncoming([]string{"app/mail.py", "lg/_io.py", "net/tcp.py"})
				var to string
				for _, e := range g.GetOutEdges("app/mail.py::parse") {
					if e.Kind == graph.EdgeCalls {
						to = e.To
					}
				}
				if mode == "carry-over" || mode == "carry-over-inherited" {
					require.Equal(t, "unresolved::*.write", to)
				} else {
					require.Equal(t, "lg/_io.py::LoggingFile.write", to)
				}
			})
		}
	}
}

// A file named by SetCarryOverFiles was read with the bytes it was indexed
// with: the names it declares count as unchanged in the incoming leg, though
// the pass metadata in its declaration digests differs, so an open call of
// such a name in a file outside the pass stays as it was. A file whose bytes
// changed with the same digests admits the name again.
func TestIncomingLegCarriesTheNamesOfACarryOver(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, mode := range []string{"carry-over", "changed-file"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				var g graph.Store = graph.New()
				if backend == "sqlite" {
					s, err := store_sqlite.Open(t.TempDir() + "/graph.sqlite")
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, s.Close()) })
					g = s
				}
				write := &graph.Node{ID: "lg/_io.py::LoggingFile.write", Kind: graph.KindMethod, Name: "write", Language: "python", FilePath: "lg/_io.py", Meta: map[string]any{"receiver": "LoggingFile"}}
				for _, n := range []*graph.Node{
					{ID: "lg/_io.py", Kind: graph.KindFile, Name: "_io.py", Language: "python", FilePath: "lg/_io.py"},
					{ID: "lg/_io.py::LoggingFile", Kind: graph.KindType, Name: "LoggingFile", Language: "python", FilePath: "lg/_io.py"},
					write,
					{ID: "app/mail.py", Kind: graph.KindFile, Name: "mail.py", Language: "python", FilePath: "app/mail.py"},
					{ID: "app/mail.py::parse", Kind: graph.KindFunction, Name: "parse", Language: "python", FilePath: "app/mail.py"},
				} {
					g.AddNode(n)
				}
				g.AddEdge(&graph.Edge{From: "app/mail.py", To: "lg/_io.py::LoggingFile", Kind: graph.EdgeImports, FilePath: "app/mail.py", Line: 3})
				g.AddEdge(&graph.Edge{From: "app/mail.py::parse", To: "unresolved::*.write", Kind: graph.EdgeCalls, FilePath: "app/mail.py", Line: 11,
					Meta: map[string]any{"py_object_receiver": true, "receiver_type": "StringIO"}})
				before := *write
				before.Meta = map[string]any{"receiver": "LoggingFile", "pass": "earlier"}
				nodes := g.GetFileNodes("lg/_io.py")
				for i, n := range nodes {
					if n.ID == write.ID {
						nodes[i] = &before
					}
				}
				r := New(g)
				r.SetPriorDeclarations(map[string]DeclarationSurface{"lg/_io.py": DeclarationSurfaceOf(nodes)})
				r.SetIncrementalSkip(nil)
				if mode == "carry-over" {
					r.SetCarryOverFiles([]string{"lg/_io.py"})
				}
				r.ResolveFilesAndIncoming([]string{"lg/_io.py"})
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
