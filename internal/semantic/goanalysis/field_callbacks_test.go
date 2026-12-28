package goanalysis

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// A file-only type check can see a field for the first time after a body
// edit. There need not be a prior decision or even a node for that field.
func TestGoFieldCallbackPartialCheck(t *testing.T) {
	const file = "p.go"
	const from, target = file + "::show", file + "::label"
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/p")
	writeFile(t, root, file, `package p
func label() {}
func show(i struct{ label string }) { print(i.label) }
`)
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: from, Name: "show", Kind: graph.KindFunction, Language: "go", FilePath: file, StartLine: 3, EndLine: 3},
		{ID: target, Name: "label", Kind: graph.KindFunction, Language: "go", FilePath: file, StartLine: 2, EndLine: 2},
	}, []*graph.Edge{{
		From: from, To: graph.FnValuePlaceholderMarker + "label", Kind: graph.EdgeReferences, FilePath: file, Line: 3,
		Origin: graph.OriginSpeculative, Meta: map[string]any{"via": "callback_candidate", "fn_value_name": "label"},
	}})
	_, err := newTestProvider(t).EnrichFiles(g, "", root, []string{file})
	require.NoError(t, err)
	require.Zero(t, resolver.ResolveFnValueCallbacksForFiles(g, []string{file}, nil))
	require.Empty(t, g.GetInEdges(target))
}

// An external field must not claim the placeholder of a method value
// on the same line.
func TestGoFieldCallbackExternalAndMethodValue(t *testing.T) {
	root := externalDepFixture(t, "package dep\ntype Item struct{ Weight int }\n", `package use
import "example.com/dep"
type Box struct{}
func (Box) Weight() int { return 1 }
func Use(i dep.Item, b Box) { apply(i.Weight, b.Weight) }
func apply(...any) {}
`)
	const file, from, method = "use/use.go", "use/use.go::Use", "use/use.go::Box.Weight"
	g := useGraph(5)
	g.AddNode(&graph.Node{ID: method, Name: "Weight", Kind: graph.KindMethod, Language: "go", FilePath: file, StartLine: 4, EndLine: 4})
	g.AddEdge(&graph.Edge{
		From: from, To: graph.FnValuePlaceholderMarker + "Weight", Kind: graph.EdgeReferences, FilePath: file, Line: 5,
		Origin: graph.OriginSpeculative, Meta: map[string]any{"via": "callback_candidate", "fn_value_name": "Weight"},
	})
	_, err := newTestProvider(t).Enrich(g, root)
	require.NoError(t, err)
	resolver.ResolveFnValueCallbacks(g)
	refs := outEdges(g, from, graph.EdgeReferences)
	require.Contains(t, refs, "ext::go:example.com/dep::Item.Weight")
	require.Contains(t, refs, method)
}

// A checkout can already contain a registration when the type checker
// arrives. A later check may see the same name on a different receiver.
func TestGoFieldCallbackAfterGate(t *testing.T) {
	const file = "p.go"
	const from, target = file + "::show", file + "::Box.Weight"
	const header = `package p
type Box struct{}
func (Box) Weight() int { return 1 }
type Item struct{ Weight int }
func apply(...any) {}
`
	for name, open := range useSitesStores() {
		t.Run(name, func(t *testing.T) {
			root := resolvedTempDir(t)
			writeGoMod(t, root, "example.com/p")
			writeFile(t, root, file, header+"func show(i Item, b Box) { apply(i.Weight) }\n")
			g := open(t)
			caller := &graph.Node{ID: from, Name: "show", Kind: graph.KindFunction, Language: "go", FilePath: file, StartLine: 6, EndLine: 6}
			method := &graph.Node{ID: target, Name: "Weight", Kind: graph.KindMethod, Language: "go", FilePath: file, StartLine: 3, EndLine: 3}
			candidate := func() *graph.Edge {
				return &graph.Edge{
					From: from, To: graph.FnValuePlaceholderMarker + "Weight", Kind: graph.EdgeReferences, FilePath: file, Line: 6,
					Origin: graph.OriginSpeculative, Meta: map[string]any{"via": "callback_candidate", "fn_value_name": "Weight"},
				}
			}
			g.AddBatch([]*graph.Node{caller, method}, []*graph.Edge{candidate()})
			require.Equal(t, 1, resolver.ResolveFnValueCallbacks(g))
			_, err := newTestProvider(t).Enrich(g, root)
			require.NoError(t, err)
			require.Empty(t, g.GetInEdges(target))
			require.Zero(t, resolver.ResolveFnValuesAgain(g, map[string]map[string]struct{}{from: {"Weight": {}}}))

			prior := resolver.NewFnValuePrior()
			prior.AddFile(file, []*graph.Node{caller, method}, g.GetOutEdgesByNodeIDs([]string{from}))
			writeFile(t, root, file, header+"func show(i Item, b Box) { apply(b.Weight) }\n")
			fresh := graph.New()
			fresh.AddBatch([]*graph.Node{caller, method}, []*graph.Edge{candidate()})
			_, err = newTestProvider(t).EnrichFiles(fresh, "", root, []string{file})
			require.NoError(t, err)
			require.Equal(t, 1, resolver.ResolveFnValueCallbacksForFiles(fresh, []string{file}, prior))
			require.Contains(t, outEdges(fresh, from, graph.EdgeReferences), target)
		})
	}
}

// A qualified type name in the signature is not a value capture. Even in a
// partially broken file, discard only the selector the compiler identified.
func TestGoFieldCallbackIncompletePackage(t *testing.T) {
	root := externalDepFixture(t, "package dep\ntype Weight struct{ Weight int }\n", `package use
import "example.com/dep"
func Weight() {}
func Rank() {}
func Use(i dep.Weight) {
	print(i.Weight)
	print(missing.Rank)
}
`)
	const file, from = "use/use.go", "use/use.go::Use"
	g := useGraph(8)
	for i, name := range []string{"Weight", "Rank"} {
		g.AddNode(&graph.Node{ID: file + "::" + name, Name: name, Kind: graph.KindFunction, Language: "go", FilePath: file, StartLine: 3 + i, EndLine: 3 + i})
		g.AddEdge(&graph.Edge{
			From: from, To: graph.FnValuePlaceholderMarker + name, Kind: graph.EdgeReferences, FilePath: file, Line: 6 + i,
			Origin: graph.OriginSpeculative, Meta: map[string]any{"via": "callback_candidate", "fn_value_name": name},
		})
	}
	_, err := newTestProvider(t).EnrichFiles(g, "", root, []string{file})
	require.NoError(t, err)
	resolver.ResolveFnValueCallbacksForFiles(g, []string{file}, nil)
	refs := outEdges(g, from, graph.EdgeReferences)
	require.Contains(t, refs, file+"::Rank")
	require.NotContains(t, refs, file+"::Weight")
}
