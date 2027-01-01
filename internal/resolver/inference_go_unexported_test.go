package resolver

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/graph"
)

const goUnexportedIface = "meta/option.go::Option"

// goUnexportedGraph holds Option, an interface of package meta with one method, and types
// with a method of that name; guesses are extra stored edges.
func goUnexportedGraph(method string, guesses ...*graph.Edge) *graph.Graph {
	node := func(id string, kind graph.NodeKind, name, file, pkg string) *graph.Node {
		n := &graph.Node{ID: id, Kind: kind, Name: name, RepoPrefix: "repo", Language: "go", FilePath: file, StartLine: 1, Meta: map[string]any{}}
		if pkg != "" {
			n.Meta[graph.MetaGoPackage] = pkg
		}
		return n
	}
	iface := node(goUnexportedIface, graph.KindInterface, "Option", "meta/option.go", "meta")
	iface.Meta["methods"] = []string{method}
	nodes := []*graph.Node{iface, node(goUnexportedIface+"."+method, graph.KindMethod, method, "meta/option.go", "meta")}
	edges := []*graph.Edge{{From: goUnexportedIface + "." + method, To: goUnexportedIface, Kind: graph.EdgeMemberOf}}
	for _, typ := range []struct{ file, name, pkg string }{
		{"meta/own.go", "own", "meta"},
		{"meta/own_test.go", "external", "meta_test"},
		{"other/meta/own.go", "foreign", "meta"},
		{"other/meta/own.go", "embeds", "meta"},
		{"other/meta/own.go", "extends", "meta"},
		{"other/meta/old.go", "unknown", ""},
		{"other/meta/own.go", "level", "meta"},
	} {
		id := typ.file + "::" + typ.name
		nodes = append(nodes, node(id, graph.KindType, typ.name, typ.file, typ.pkg),
			node(id+"."+method, graph.KindMethod, method, typ.file, typ.pkg))
		edges = append(edges, &graph.Edge{From: id + "." + method, To: id, Kind: graph.EdgeMemberOf})
	}
	edges = append(edges,
		&graph.Edge{From: "other/meta/own.go::embeds", To: "unresolved::Base", Kind: graph.EdgeComposes},
		&graph.Edge{From: "other/meta/own.go::extends", To: "unresolved::Base", Kind: graph.EdgeExtends},
		// `type level int`
		&graph.Edge{From: "other/meta/own.go::level", To: "unresolved::int", Kind: graph.EdgeExtends})
	g := graph.New()
	g.AddBatch(nodes, append(edges, guesses...))
	return g
}

func goUnexportedImplementers(g *graph.Graph) []string {
	var out []string
	for _, e := range g.GetInEdges(goUnexportedIface) {
		if e.Kind == graph.EdgeImplements {
			out = append(out, g.GetNode(e.From).Name)
		}
	}
	slices.Sort(out)
	return out
}

// TestUnexportedGoMethodIsImplementedInItsPackage: an unexported method of
// another package is a different method, also when it has the same name. Only
// a type that embeds or extends another one may still have the interface's
// method; a predeclared type such as int passes none on.
func TestUnexportedGoMethodIsImplementedInItsPackage(t *testing.T) {
	all := []string{"embeds", "extends", "external", "foreign", "level", "own", "unknown"}
	kept := []string{"embeds", "extends", "own", "unknown"}
	frontier := map[string]bool{goUnexportedIface: true}
	for _, tc := range []struct {
		method string
		want   []string
	}{{"apply", kept}, {"Apply", all}} {
		var stored []*graph.Edge
		for _, n := range goUnexportedGraph(tc.method).AllNodes() {
			if n.Kind == graph.KindType {
				stored = append(stored, &graph.Edge{From: n.ID, To: goUnexportedIface, Kind: graph.EdgeImplements,
					FilePath: n.FilePath, Line: 1, Meta: map[string]any{"via": MetaViaMethodSetInference}})
			}
		}
		for name, run := range map[string]func(*graph.Graph){
			"whole pass":    func(g *graph.Graph) { New(g).InferImplements() },
			"scoped pass":   func(g *graph.Graph) { New(g).InferImplementsScoped(frontier, frontier) },
			"per-save pass": func(g *graph.Graph) { New(g).InferImplementsForFrontier(frontier) },
		} {
			t.Run(tc.method+", "+name, func(t *testing.T) {
				g := goUnexportedGraph(tc.method)
				run(g)
				assert.Equal(t, tc.want, goUnexportedImplementers(g))
			})
			t.Run(tc.method+", "+name+", stored links", func(t *testing.T) {
				g := goUnexportedGraph(tc.method, stored...)
				New(g).InferOverrides()
				run(g)
				assert.Equal(t, tc.want, goUnexportedImplementers(g))
				assert.Equal(t, slices.Contains(tc.want, "foreign"), hasEdge(g, "other/meta/own.go::foreign."+tc.method,
					goUnexportedIface+"."+tc.method, graph.EdgeOverrides))
			})
		}
		t.Run(tc.method+", republished rows", func(t *testing.T) {
			g := goUnexportedGraph(tc.method, stored...)
			New(g).DropDeclaredLanguageGuesses(stored)
			assert.Equal(t, tc.want, goUnexportedImplementers(g))
		})
	}
}
