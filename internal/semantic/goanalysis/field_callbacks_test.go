package goanalysis

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

func TestGoFieldCallbackOffsetUpdates(t *testing.T) {
	for _, tc := range []struct {
		name      string
		valueLine int
		stored    any
		field     bool
		updates   int
	}{
		{"ordinary", 5, nil, false, 0},
		{"int", 6, 1, false, 0},
		{"int64", 6, int64(1), false, 0},
		{"float64", 6, float64(1), false, 0},
		{"string", 6, "1", false, 0},
		{"clear_zero", 5, int64(0), false, 1},
		{"clear_offset", 5, 1, false, 1},
		{"clear_field", 5, nil, true, 1},
		{"replace_field", 6, 1, true, 1},
		{"move", 6, int64(2), false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			field := goFieldSelector{file: "p.go", name: "Weight", line: 5, valueLine: tc.valueLine}
			meta := map[string]any{"via": "callback_candidate", "fn_value_name": field.name}
			if tc.stored != nil {
				meta["fn_value_offset"] = tc.stored
			}
			if tc.field {
				meta["fn_value_field"] = true
			}
			var changes callbackChanges
			changes.reconcile(field, []*graph.Edge{{FilePath: field.file, Line: field.line, Meta: meta}})
			require.Len(t, changes.updates, tc.updates)
			require.NotContains(t, meta, "fn_value_field")
			if field.valueLine == field.line {
				require.NotContains(t, meta, "fn_value_offset")
			} else if tc.updates == 0 {
				require.Equal(t, tc.stored, meta["fn_value_offset"])
			} else {
				require.Equal(t, 1, meta["fn_value_offset"])
			}
		})
	}
}

func TestGoFieldCallbackDuplicatePackageSites(t *testing.T) {
	const file = "p.go"
	funcs := buildFileFuncIndexes(map[string][]*graph.Node{
		file: {{ID: file + "::show", Kind: graph.KindFunction, StartLine: 4, EndLine: 8}},
	})
	// The ordinary package and its test variant can share a syntax file.
	// Keep the first method value even if one variant saw only the field.
	fields := goFieldSelectors{
		{file: file, name: "Weight", line: 5},
		{file: file, name: "label", line: 5},
		{file: file, name: "Weight", line: 5, valueLine: 6},
		{file: file, name: "Weight", line: 5, valueLine: 6},
		{file: file, name: "label", line: 5},
	}.inFunctions(funcs)
	candidate := &graph.Edge{FilePath: file, Line: 5, To: graph.FnValuePlaceholderMarker + "Weight",
		Meta: map[string]any{"via": "callback_candidate", "fn_value_name": "Weight"}}
	registration := &graph.Edge{FilePath: file, Line: 5, To: file + "::Box.Weight", Origin: graph.OriginASTInferred,
		Meta: map[string]any{"via": "callback_registration", "fn_value_name": "Weight"}}
	var changes callbackChanges
	for _, field := range fields {
		changes.reconcile(field, []*graph.Edge{candidate, registration})
	}
	require.Len(t, changes.moves, 1)
	require.Equal(t, 6, changes.moves[0].Edge.Line)
	require.Len(t, fields, 2)
}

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

func externalWeightRefs(t *testing.T, dep, use string) []string {
	t.Helper()
	root := externalDepFixture(t, "package dep\n"+dep+"\n", `package use
import "example.com/dep"
type Box struct{}
func (Box) Weight() int { return 1 }
`+use+`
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
	return outEdges(g, from, graph.EdgeReferences)
}

// An external field must not claim the placeholder of a method value
// on the same line.
func TestGoFieldCallbackExternalAndMethodValue(t *testing.T) {
	refs := externalWeightRefs(t, "type Item struct{ Weight int }", "func Use(i dep.Item, b Box) { apply(i.Weight, b.Weight) }")
	require.Contains(t, refs, "ext::go:example.com/dep::Item.Weight")
	require.Contains(t, refs, "use/use.go::Box.Weight")
}

// A qualified constant has no field marker. Its compiler reference can
// still claim the placeholder before the callback gate guesses by name.
func TestGoFieldCallbackExternalConstant(t *testing.T) {
	refs := externalWeightRefs(t, "const Weight = 1", "func Use() { print(dep.Weight) }")
	require.Contains(t, refs, "ext::go:example.com/dep::Weight")
	require.NotContains(t, refs, "use/use.go::Box.Weight")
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
