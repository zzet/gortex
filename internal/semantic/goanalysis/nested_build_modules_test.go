package goanalysis

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// nestedBuildFixture writes a module whose build includes two nested
// modules, a local replace target (repl) and, with workspace set, a go.work
// member (wmem), plus a nested module outside the build (stray). The main
// module's Caller uses one function of each module of the build, and each
// nested module calls within itself.
func nestedBuildFixture(t *testing.T, workspace bool) (string, *graph.Graph) {
	t.Helper()
	root := resolvedTempDir(t)
	writeFile(t, root, "go.mod", "module example.com/m\n\ngo 1.21\n\nrequire example.com/repl v0.0.0\n\nreplace example.com/repl => ./repl\n")
	caller := "package alpha\n\nimport \"example.com/repl\"\n\nfunc Caller() int {\n\treturn repl.Hello()\n}\n"
	if workspace {
		writeFile(t, root, "go.work", "go 1.21\n\nuse (\n\t.\n\t./wmem\n)\n")
		caller = "package alpha\n\nimport (\n\t\"example.com/repl\"\n\t\"example.com/wmem\"\n)\n\nfunc Caller() int {\n\treturn repl.Hello() + wmem.W()\n}\n"
	}
	writeFile(t, root, "alpha/a.go", caller)
	writeFile(t, root, "repl/go.mod", "module example.com/repl\n\ngo 1.21\n")
	writeFile(t, root, "repl/r.go", "package repl\n\ntype T struct{}\n\nfunc Hello() int { return 1 }\n\nfunc Inner() int {\n\tx := T{}\n\t_ = x\n\treturn Hello()\n}\n")
	writeFile(t, root, "wmem/go.mod", "module example.com/wmem\n\ngo 1.21\n")
	writeFile(t, root, "wmem/w.go", "package wmem\n\nfunc helper() int { return 1 }\n\nfunc W() int { return helper() }\n")
	writeFile(t, root, "stray/go.mod", "module example.com/stray\n\ngo 1.21\n")
	writeFile(t, root, "stray/s.go", "package stray\n\nfunc s1() int { return 1 }\n\nfunc S() int { return s1() }\n")

	g := graph.New()
	add := func(id string, kind graph.NodeKind, name, file string, start, end int) {
		g.AddNode(&graph.Node{ID: id, Kind: kind, Name: name, FilePath: file, StartLine: start, EndLine: end, Language: "go"})
	}
	if workspace {
		add("alpha/a.go::Caller", graph.KindFunction, "Caller", "alpha/a.go", 8, 10)
	} else {
		add("alpha/a.go::Caller", graph.KindFunction, "Caller", "alpha/a.go", 5, 7)
	}
	add("repl/r.go::T", graph.KindType, "T", "repl/r.go", 3, 3)
	add("repl/r.go::Hello", graph.KindFunction, "Hello", "repl/r.go", 5, 5)
	add("repl/r.go::Inner", graph.KindFunction, "Inner", "repl/r.go", 7, 11)
	add("wmem/w.go::helper", graph.KindFunction, "helper", "wmem/w.go", 3, 3)
	add("wmem/w.go::W", graph.KindFunction, "W", "wmem/w.go", 5, 5)
	add("stray/s.go::s1", graph.KindFunction, "s1", "stray/s.go", 3, 3)
	add("stray/s.go::S", graph.KindFunction, "S", "stray/s.go", 5, 5)
	return root, g
}

func goTypesCalls(g *graph.Graph) []string {
	var out []string
	for _, edge := range g.AllEdges() {
		if edge.Kind == graph.EdgeCalls && edge.Confidence == 1.0 {
			out = append(out, edge.From+" -> "+edge.To)
		}
	}
	return out
}

// Given a module whose build includes a local replace target and a go.work
// member, both nested below it, when go-types enriches the repository, then
// both nested modules are type-checked with the main module: a use into the
// replace target binds to the repository's own node rather than being
// dropped, and calls within each nested module get go-types edges. A nested
// module outside the build is left out, as the go command leaves it out.
func TestEnrichLoadsNestedModulesOfTheBuild(t *testing.T) {
	for _, tc := range []struct {
		name      string
		workspace bool
		want      []string
	}{
		{name: "replace target", want: []string{
			"alpha/a.go::Caller -> repl/r.go::Hello",
			"repl/r.go::Inner -> repl/r.go::Hello",
		}},
		{name: "replace target and go.work member", workspace: true, want: []string{
			"alpha/a.go::Caller -> repl/r.go::Hello",
			"alpha/a.go::Caller -> wmem/w.go::W",
			"repl/r.go::Inner -> repl/r.go::Hello",
			"wmem/w.go::W -> wmem/w.go::helper",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, g := nestedBuildFixture(t, tc.workspace)
			p := newTestProvider(t)
			res, err := p.Enrich(g, root)
			require.NoError(t, err)
			assert.False(t, res.Degraded, res.DegradedReason)
			assert.ElementsMatch(t, tc.want, goTypesCalls(g))
			for _, node := range g.AllNodes() {
				assert.False(t, strings.HasPrefix(node.ID, "ext::go:example.com/repl"), "no external node for the replace target: %s", node.ID)
			}
		})
	}
}

// Given the same module, when a partial pass enriches a file of the replace
// target and a file of the stray module, then the replace target's file is
// loaded under the main build and keeps its bindings, and the stray module's
// file is not loaded.
func TestEnrichFilesLoadsNestedModulesOfTheBuild(t *testing.T) {
	root, g := nestedBuildFixture(t, false)
	p := newTestProvider(t)
	_, err := p.EnrichFiles(g, "", root, []string{"repl/r.go", "stray/s.go"})
	require.NoError(t, err)
	typ, ok := p.LookupTypeAtLine("repl/r.go", 8)
	assert.True(t, ok, "the replace target's file keeps its bindings")
	assert.Contains(t, typ, "T")
}

// Given a handle that carries a file of the replace target, when a checkout
// pass plans handle roots, then it loads the whole module, which loads the
// replace target with it; a handle file of the stray module stays excluded.
func TestPlanHandleRootsLoadsTheWholeModuleForANestedBuildModule(t *testing.T) {
	root, _ := nestedBuildFixture(t, false)
	plan := planHandleRoots(root, root, "", map[string]struct{}{"repl/r.go": {}, "alpha/a.go": {}}, semantic.CheckoutCompilerScope{HandleRoots: true})
	assert.True(t, plan.full, "a replace target's file needs the whole-module load")

	plan = planHandleRoots(root, root, "", map[string]struct{}{"stray/s.go": {}, "alpha/a.go": {}}, semantic.CheckoutCompilerScope{HandleRoots: true})
	assert.False(t, plan.full)
	assert.Equal(t, []string{"./alpha"}, plan.patterns)
}

// Given a handle that carries only the main module's caller, when a
// handle-rooted checkout pass runs, then the replace target is a dependency
// of the load, and the caller's use still binds to the node the layer below
// serves for the replace target's declaration, as the whole-module load
// binds it.
func TestCheckoutHandleRootsMapsAReplaceTargetDeclaration(t *testing.T) {
	root, full := nestedBuildFixture(t, false)
	var served []*graph.Node
	for _, node := range full.AllNodes() {
		if node.FilePath == "repl/r.go" {
			served = append(served, node)
		}
	}
	g := graph.New()
	g.AddNode(&graph.Node{ID: "alpha/a.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "alpha/a.go", StartLine: 5, EndLine: 7, Language: "go"})
	reader := &recordingDeclarationReader{nodes: map[string][]*graph.Node{"repl/r.go": served}}
	p := newTestProvider(t)
	res, err := runCheckoutScope(t, p, g, root, semantic.CheckoutCompilerScope{HandleRoots: true, Declarations: reader})
	require.NoError(t, err)
	assert.Equal(t, semantic.CompilerScopeHandleRoots, res.Compiler.Scope)
	assert.Contains(t, goTypesCalls(g), "alpha/a.go::Caller -> repl/r.go::Hello")
}
