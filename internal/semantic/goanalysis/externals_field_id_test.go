package goanalysis

import (
	"context"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// externalDepFixture writes the host module at root and the module
// example.com/dep beside it, outside root, so the dependency stays external.
func externalDepFixture(t *testing.T, depSrc, useSrc string) string {
	t.Helper()
	parent := resolvedTempDir(t)
	root := filepath.Join(parent, "host")
	writeFile(t, root, "go.mod", "module example.com/host\n\ngo 1.21\n\n"+
		"require example.com/dep v0.0.0\n\nreplace example.com/dep => ../dep\n")
	writeFile(t, root, "use/use.go", useSrc)
	writeGoMod(t, filepath.Join(parent, "dep"), "example.com/dep")
	writeFile(t, parent, "dep/dep.go", depSrc)
	return root
}

// useGraph holds use/use.go and its function Use over lines 5 to end.
func useGraph(end int) *graph.Graph {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "use/use.go", Kind: graph.KindFile, Name: "use.go", FilePath: "use/use.go", StartLine: 1, EndLine: end, Language: "go"})
	g.AddNode(&graph.Node{ID: "use/use.go::Use", Kind: graph.KindFunction, Name: "Use", FilePath: "use/use.go", StartLine: 5, EndLine: end, Language: "go"})
	return g
}

// outEdges returns from's out-edge targets of kind, sorted.
func outEdges(g graph.Store, from string, kind graph.EdgeKind) []string {
	var edges []string
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == kind {
			edges = append(edges, e.To)
		}
	}
	slices.Sort(edges)
	return edges
}

// externalNodeKinds maps each external node Use reaches through kind to
// its node kind.
func externalNodeKinds(t *testing.T, g graph.Store, kind graph.EdgeKind) map[string]graph.NodeKind {
	t.Helper()
	out := map[string]graph.NodeKind{}
	for _, to := range outEdges(g, "use/use.go::Use", kind) {
		node := g.GetNode(to)
		require.NotNil(t, node, to)
		out[to] = node.Kind
	}
	return out
}

// Given a dependency with a struct field and a package function of the same
// name, when the pass resolves the field first and when it resolves the
// function first, then each gets its own node and its own use identity: the
// field references S.AdditionalProperties, the function calls
// AdditionalProperties.
func TestExternalFieldAndSameNamedFuncGetDistinctNodesInEitherOrder(t *testing.T) {
	const importPath = "example.com/dep"
	pkg := &packages.Package{PkgPath: importPath, Module: &packages.Module{Path: importPath, Version: "v1.0.0"}}
	typesPkg := types.NewPackage(importPath, "dep")
	field := types.NewField(token.NoPos, typesPkg, "AdditionalProperties", types.Typ[types.Int], false)
	owner := types.NewTypeName(token.NoPos, typesPkg, "S", nil)
	types.NewNamed(owner, types.NewStruct([]*types.Var{field}, nil), nil)
	typesPkg.Scope().Insert(owner)
	fn := types.NewFunc(token.NoPos, typesPkg, "AdditionalProperties", types.NewSignatureType(nil, nil, nil, nil, nil, false))
	typesPkg.Scope().Insert(fn)

	for _, order := range [][]types.Object{{field, fn}, {fn, field}} {
		externals := newExternalsAttribution(graph.New(), nil, "go-types", "", "", map[string]*packages.Package{importPath: pkg}, nil)
		ids := map[types.Object]string{}
		uses := map[types.Object]*externalUseIdentity{}
		for _, obj := range order {
			ids[obj] = externals.resolveSymbol(obj)
			uses[obj] = externals.projectedUse(obj, ids[obj])
		}
		require.Equal(t, "ext::go:example.com/dep::S.AdditionalProperties", ids[field])
		require.Equal(t, "ext::go:example.com/dep::AdditionalProperties", ids[fn])
		require.Equal(t, graph.EdgeReferences, uses[field].kind)
		require.Equal(t, graph.EdgeCalls, uses[fn].kind)
		nodes := map[string]*graph.Node{}
		for _, n := range externals.pendingNodes {
			nodes[n.ID] = n
		}
		require.Equal(t, graph.KindField, nodes[ids[field]].Kind)
		require.Equal(t, "example.com/dep.S.AdditionalProperties", nodes[ids[field]].QualName)
		require.Equal(t, "S", nodes[ids[field]].Meta["receiver"])
		require.Equal(t, graph.KindFunction, nodes[ids[fn]].Kind)
		externals.releaseCompilerReferences()
		require.Nil(t, externals.fieldOwners, "no types.Object outlives the projection")
	}
}

// Given resolver stubs at a function call and at a same-named field read,
// when the pass runs, then the call stub becomes the function's calls edge
// and the field stub the field's references edge, in every pass alike.
func TestExternalFieldAndSameNamedFuncClaimTheirOwnStubs(t *testing.T) {
	root := externalDepFixture(t, "package dep\n\ntype S struct{ AdditionalProperties any }\n\nfunc AdditionalProperties() {}\n",
		"package use\n\nimport \"example.com/dep\"\n\nfunc Use(s dep.S) any {\n\tdep.AdditionalProperties()\n\treturn s.AdditionalProperties\n}\n")
	var first []graph.Edge
	for range 16 {
		g := useGraph(8)
		g.AddEdge(&graph.Edge{From: "use/use.go::Use", To: "dep::example.com/dep::AdditionalProperties", Kind: graph.EdgeCalls, FilePath: "use/use.go", Line: 6, Confidence: 0.5})
		g.AddEdge(&graph.Edge{From: "use/use.go::Use", To: "unresolved::fnvalue::AdditionalProperties", Kind: graph.EdgeReferences, FilePath: "use/use.go", Line: 7, Confidence: 0.25})
		res, err := newTestProvider(t).EnrichRepoContext(context.Background(), g, "", root, nil)
		require.NoError(t, err)
		require.Equal(t, 2, res.EdgesConfirmed, "both stubs are claimed")
		require.Equal(t, []string{"ext::go:example.com/dep::AdditionalProperties"}, outEdges(g, "use/use.go::Use", graph.EdgeCalls))
		require.Equal(t, map[string]graph.NodeKind{
			"ext::go:example.com/dep::S":                      graph.KindType,
			"ext::go:example.com/dep::S.AdditionalProperties": graph.KindField,
		}, externalNodeKinds(t, g, graph.EdgeReferences))
		var edges []graph.Edge
		for _, e := range g.GetOutEdges("use/use.go::Use") {
			edges = append(edges, graph.Edge{To: e.To, Kind: e.Kind, Line: e.Line})
		}
		if first == nil {
			first = edges
		}
		require.ElementsMatch(t, first, edges)
	}
}

// Given a dependency whose fields share names with its package var, const,
// embedded type and one another, when the pass runs, then each field gets a
// node named after its owner: a named struct, an anonymous struct nested in
// one (also through a slice), a package var of struct type (also through a
// pointer), a generic struct through its origin, the struct that declares a
// promoted field, an alias that is a struct's only type name, and struct{}
// for a struct with no package-level owner. A struct an alias names keeps
// that owner when another struct's field reaches it first (AWrap.B is a
// Zbase, so Z is Zbase.Z). Other names of S's struct
// (Before, Alpha, A) do not take its fields, whether they sort, or are
// declared, before or after S; a var of an alias type takes neither the
// alias's fields. Early, declared before the one-line One, does not take
// One's fields: export data puts One and K on one position.
func TestExternalFieldNodesNameTheirOwner(t *testing.T) {
	root := externalDepFixture(t, `package dep

type Before S

type Early One

type One struct{ K int }

type S struct {
	N, C  int
	Inner struct{ X int }
	Items []struct{ Name string }
	E
}

type Alpha S

type E struct{ F int }

type A = S

type G[T any] struct{ V T }

type P = struct{ Q int }

type Config = struct{ Port int }

var Default Config

var N = 1

const C = 2

var Cfg struct{ Port int }

var Ptr *struct{ Host string }

func Pair() struct{ P int } { return struct{ P int }{1} }

type AWrap = struct{ B Zbase }

type Zbase = struct{ Z int }
`, `package use

import "example.com/dep"

func Use(s dep.S) int {
	g := dep.G[int]{V: 1}
	return s.N + s.C + dep.N + dep.C + s.Inner.X + s.F + s.E.F + g.V + dep.Cfg.Port + dep.Pair().P +
		dep.P{}.Q + dep.Default.Port + len(s.Items[0].Name) + len(dep.Ptr.Host) + dep.AWrap{}.B.Z + dep.One{}.K
}
`)
	g := useGraph(9)
	_, err := newTestProvider(t).EnrichRepoContext(context.Background(), g, "", root, nil)
	require.NoError(t, err)
	const dep = "ext::go:example.com/dep::"
	require.Equal(t, map[string]graph.NodeKind{
		dep + "S": graph.KindType, dep + "G": graph.KindType, dep + "P": graph.KindType,
		dep + "N": graph.KindVariable, dep + "C": graph.KindConstant, dep + "Cfg": graph.KindVariable,
		dep + "Default": graph.KindVariable, dep + "Ptr": graph.KindVariable,
		dep + "S.N": graph.KindField, dep + "S.C": graph.KindField, dep + "S.Inner": graph.KindField,
		dep + "S.Inner.X": graph.KindField, dep + "S.Items": graph.KindField, dep + "S.Items.Name": graph.KindField,
		dep + "S.E": graph.KindField, dep + "E.F": graph.KindField, dep + "G.V": graph.KindField,
		dep + "Cfg.Port": graph.KindField, dep + "struct{}.P": graph.KindField, dep + "P.Q": graph.KindField,
		dep + "Config.Port": graph.KindField, dep + "Ptr.Host": graph.KindField,
		dep + "AWrap": graph.KindType, dep + "AWrap.B": graph.KindField, dep + "Zbase.Z": graph.KindField,
		dep + "One": graph.KindType, dep + "One.K": graph.KindField,
	}, externalNodeKinds(t, g, graph.EdgeReferences))
	require.Equal(t, []string{dep + "Pair"}, outEdges(g, "use/use.go::Use", graph.EdgeCalls))
	field := g.GetNode(dep + "S.Inner.X")
	require.Equal(t, "example.com/dep.S.Inner.X", field.QualName)
	require.Equal(t, "S.Inner", field.Meta["receiver"])
}

// Given one package that reads net/http's Request.Header and
// Response.Header, when the pass runs, then the two fields are two nodes and
// no shared Header node exists.
func TestExternalSameNamedFieldsOfTwoStructsStayApart(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/host")
	writeFile(t, root, "use/use.go", "package use\n\nimport \"net/http\"\n\nfunc Use(req *http.Request, resp *http.Response) int {\n\treturn len(req.Header) + len(resp.Header)\n}\n")
	g := useGraph(7)
	_, err := newTestProvider(t).EnrichRepoContext(context.Background(), g, "", root, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]graph.NodeKind{
		"ext::go:net/http::Request":         graph.KindType,
		"ext::go:net/http::Response":        graph.KindType,
		"ext::go:net/http::Request.Header":  graph.KindField,
		"ext::go:net/http::Response.Header": graph.KindField,
	}, externalNodeKinds(t, g, graph.EdgeReferences))
	require.Nil(t, g.GetNode("ext::go:net/http::Header"))
}

// Given a store upgraded from the scheme where a field shared its name's
// node and was stored as a variable (ext::go:example.com/dep::Header, which
// is now the ID of the type Header), when the pass references the type, then
// the node is rewritten as a type rather than reused with the stale kind.
func TestExternalNodeStoredWithAnOlderKindIsRewritten(t *testing.T) {
	root := externalDepFixture(t, "package dep\n\ntype Header map[string]string\n\ntype Request struct{ Header Header }\n",
		"package use\n\nimport \"example.com/dep\"\n\nfunc Use(r dep.Request) dep.Header {\n\treturn r.Header\n}\n")
	const header = "ext::go:example.com/dep::Header"
	for name, open := range map[string]func(t *testing.T) graph.Store{
		"memory": func(*testing.T) graph.Store { return graph.New() },
		"sqlite": func(t *testing.T) graph.Store {
			store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			return store
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := open(t)
			seed := useGraph(7)
			g.AddBatch(seed.AllNodes(), nil)
			g.AddNode(&graph.Node{ID: header, Kind: graph.KindVariable, Name: "Header", FilePath: "external::go:example.com/dep", Language: "go"})
			_, err := newTestProvider(t).EnrichRepoContext(context.Background(), g, "", root, nil)
			require.NoError(t, err)
			node := g.GetNode(header)
			require.NotNil(t, node)
			require.Equal(t, graph.KindType, node.Kind)
			require.Equal(t, graph.KindField, g.GetNode("ext::go:example.com/dep::Request.Header").Kind)
		})
	}
}
