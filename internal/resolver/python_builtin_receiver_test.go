package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A call on a value of a built-in type never ends at a method of the project,
// even when that is the only one of its name (#2972).
func TestPythonBuiltinReceiverSkipsProjectMethods(t *testing.T) {
	const scaffold = "class Scaffold:\n    def get(self, rule):\n        pass\n\n    def ping(self):\n        pass\n"
	sources := map[string]string{
		"app/scaffold.py": scaffold,
		"app/blueprints.py": `from .scaffold import Scaffold


class Blueprint(Scaffold):
    def register(self, app, options: dict[str, object]):
        options.get("name_prefix", "")


def local():
    values = {}
    values.get("a")


def unknown_builtin_method(options: dict):
    options.ping()


def untyped(bp):
    bp.get("/")
`,
	}
	g := graph.New()
	for path, src := range sources {
		r, err := languages.NewPythonExtractor().Extract(path, []byte(src))
		require.NoError(t, err)
		for _, n := range r.Nodes {
			g.AddNode(n)
		}
		for _, e := range r.Edges {
			g.AddEdge(e)
		}
	}
	New(g).ResolveAll()

	target := func(from string) string {
		for _, e := range g.GetOutEdges("app/blueprints.py::" + from) {
			if e.Kind == graph.EdgeCalls {
				return e.To
			}
		}
		return ""
	}
	assert.Equal(t, "builtin::py::dict::get", target("Blueprint.register"))
	assert.Equal(t, "builtin::py::dict::get", target("local"))
	assert.Equal(t, "unresolved::*.ping", target("unknown_builtin_method"))
	assert.Equal(t, "app/scaffold.py::Scaffold.get", target("untyped"), "a parameter without a type stays as it was")
}

func TestCrossRepoPythonBuiltinReceiverSkipsMethods(t *testing.T) {
	for name, tc := range map[string]struct {
		meta map[string]any
		want string
	}{
		"built-in": {map[string]any{"py_object_receiver": true, "receiver_builtin": "dict"}, "unresolved::*.get"},
		"unknown":  {map[string]any{"py_object_receiver": true}, "repoB/pkg/a.py::Scaffold.get"},
	} {
		t.Run(name, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: "repoA/pkg/b.py::use", Kind: graph.KindFunction, Name: "use", FilePath: "repoA/pkg/b.py", Language: "python", RepoPrefix: "repoA"})
			g.AddNode(&graph.Node{ID: "repoB/pkg/a.py::Scaffold.get", Kind: graph.KindMethod, Name: "get", FilePath: "repoB/pkg/a.py", Language: "python", RepoPrefix: "repoB"})
			wireImport(g, "repoA/pkg/b.py", "repoB", "repoB/pkg/a.py")
			edge := &graph.Edge{From: "repoA/pkg/b.py::use", To: "unresolved::*.get", Kind: graph.EdgeCalls, FilePath: "repoA/pkg/b.py", Line: 2, Meta: tc.meta}
			g.AddEdge(edge)

			NewCrossRepo(g).ResolveAll()
			assert.Equal(t, tc.want, edge.To)
		})
	}
}
