package lsp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

func TestClangdCppTypeHierarchyRetainsInferredOverrideWithoutImplementation(t *testing.T) {
	root := t.TempDir()
	p := &Provider{command: "clangd", spec: SpecByName("clangd"), languages: []string{"cpp"}}
	p.caps.TypeHierarchyProvider = true
	require.False(t, p.cppOverridesEnabled())
	base := &graph.Node{ID: "Base", Kind: graph.KindType, Name: "Base", FilePath: "Base.h", StartLine: 1, EndLine: 5, Language: "cpp"}
	child := &graph.Node{ID: "Child", Kind: graph.KindType, Name: "Child", FilePath: "Child.h", StartLine: 1, EndLine: 5, Language: "cpp"}
	nodes := []*graph.Node{base, child}
	var edges []*graph.Edge
	addMethod := func(owner *graph.Node, name string, line int) *graph.Node {
		id := owner.ID + "." + name
		method := &graph.Node{ID: id, Kind: graph.KindMethod, Name: name, FilePath: owner.FilePath, StartLine: line, EndLine: line, Language: "cpp"}
		nodes = append(nodes, method)
		edges = append(edges, &graph.Edge{From: id, To: owner.ID, Kind: graph.EdgeMemberOf, FilePath: owner.FilePath, Line: line})
		return method
	}
	baseTick, childTick := addMethod(base, "Tick", 2), addMethod(child, "Tick", 2)
	baseRun, childRun := addMethod(base, "Run", 3), addMethod(child, "Run", 3)
	priorAST := &graph.Edge{
		From: childRun.ID, To: baseRun.ID, Kind: graph.EdgeOverrides,
		FilePath: childRun.FilePath, Line: childRun.StartLine, Origin: graph.OriginASTResolved,
	}
	edges = append(edges, priorAST)
	view := newLSPGraphView(nodes, edges)
	mutations := newLSPMutationBatch()
	item := TypeHierarchyItem{Name: base.Name, URI: pathToURI(filepath.Join(root, base.FilePath))}
	result := &semantic.EnrichResult{}
	require.Nil(t, p.linkTypeHierarchy(view, mutations, "", root, child, item, true, p.cppOverridesEnabled(), result))

	require.NotNil(t, view.findMatchingEdge(child.ID, base.ID, graph.EdgeExtends))
	inferred := view.findMatchingEdge(childTick.ID, baseTick.ID, graph.EdgeOverrides)
	require.NotNil(t, inferred)
	require.Equal(t, graph.OriginASTInferred, inferred.Origin)
	require.NotContains(t, inferred.Meta, "semantic_source")
	require.Same(t, priorAST, view.findMatchingEdge(childRun.ID, baseRun.ID, graph.EdgeOverrides))
	require.Equal(t, graph.OriginASTResolved, priorAST.Origin)
	require.Zero(t, p.reqStats.implementations.Load())
}
