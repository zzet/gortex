package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// What a repository's own pass refuses stays refused: the cross-repository pass
// binds a Go method call only to another repository's method, by the receiver's
// type and package or because no other method can be meant.
func TestCrossRepoGoMethodCalls(t *testing.T) {
	method := func(repo, dir, typ, name string) *graph.Node {
		file := repo + "/" + dir + "/" + dir + ".go"
		return &graph.Node{ID: file + "::" + typ + "." + name, Kind: graph.KindMethod, Name: name, FilePath: file,
			Language: "go", RepoPrefix: repo, Meta: map[string]any{"receiver": typ}}
	}
	cases := map[string]struct {
		receiver, pkg string
		methods       []*graph.Node
		want          string
	}{
		"own repository's method of another type": {
			receiver: "Node", pkg: "example.org/api",
			methods: []*graph.Node{method("app", "queue", "Queue", "Run")},
		},
		"own repository's lone method": {methods: []*graph.Node{method("app", "queue", "Queue", "Run")}},
		"receiver's package": {
			receiver: "Node", pkg: "example.com/lib/api",
			methods: []*graph.Node{method("lib", "old", "Node", "Run"), method("lib", "api", "Node", "Run")},
			want:    "lib/api/api.go::Node.Run",
		},
		"promoted there": {
			receiver: "Node", pkg: "example.com/lib/api",
			methods: []*graph.Node{method("lib", "api", "base", "Run")},
			want:    "lib/api/api.go::base.Run",
		},
		"no tracked package": {
			receiver: "Node", pkg: "example.org/api",
			methods: []*graph.Node{method("lib", "api", "Node", "Run")},
		},
		"unknown receiver": {
			methods: []*graph.Node{method("lib", "api", "Node", "Run")},
			want:    "lib/api/api.go::Node.Run",
		},
		"unknown receiver, two methods": {
			methods: []*graph.Node{method("lib", "api", "Node", "Run"), method("lib", "old", "Node", "Run")},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			g := graph.New()
			caller := &graph.Node{ID: "app/use/use.go::Use", Kind: graph.KindFunction, Name: "Use", FilePath: "app/use/use.go", Language: "go", RepoPrefix: "app"}
			g.AddBatch([]*graph.Node{
				caller,
				{ID: "app/use/use.go", Kind: graph.KindFile, FilePath: "app/use/use.go", Language: "go", RepoPrefix: "app"},
				{ID: "lib/api/api.go", Kind: graph.KindFile, FilePath: "lib/api/api.go", Language: "go", RepoPrefix: "lib"},
			}, nil)
			g.AddBatch(c.methods, nil)
			call := &graph.Edge{From: caller.ID, To: "unresolved::*.Run", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 3, Meta: map[string]any{}}
			if c.receiver != "" {
				call.Meta["receiver_type"] = c.receiver
			}
			if c.pkg != "" {
				call.Meta[graph.MetaReceiverImport] = c.pkg
			}
			g.AddBatch(nil, []*graph.Edge{call,
				{From: "app/use/use.go", To: "lib/api/api.go", Kind: graph.EdgeImports, FilePath: "app/use/use.go", Line: 1}})
			cr := NewCrossRepo(g)
			cr.SetGoModules(map[string]string{"app": "example.com/app", "lib": "example.com/lib"})
			cr.ResolveAll()
			want := c.want
			if want == "" {
				want = "unresolved::*.Run"
			}
			require.Equal(t, want, storedOutEdge(t, g, caller.ID, graph.EdgeCalls).To)
		})
	}
}
