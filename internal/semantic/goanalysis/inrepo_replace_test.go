package goanalysis

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// inRepoReplaceFixture is a module whose go.mod replaces example.com/dep
// with ./third/dep, a nested module the repository holds. use/use.go uses a
// function, a field, a package var's anonymous-struct field and an interface
// method of it. It returns the root and third/dep/dep.go's nodes as the
// parser makes them.
func inRepoReplaceFixture(t *testing.T) (string, []*graph.Node) {
	t.Helper()
	root := resolvedTempDir(t)
	writeFile(t, root, "go.mod", "module example.com/host\n\ngo 1.21\n\n"+
		"require example.com/dep v0.0.0\n\nreplace example.com/dep => ./third/dep\n")
	writeGoMod(t, filepath.Join(root, "third/dep"), "example.com/dep")
	writeFile(t, root, "third/dep/dep.go", `package dep

type Box struct{ N int }

var Cfg struct{ Port int }

type Closer interface{ Close() int }

func Make() Box {
	b := Box{N: 1}
	return b
}
`)
	writeFile(t, root, "use/use.go", `package use

import "example.com/dep"

func Use(c dep.Closer) int {
	b := dep.Make()
	return b.N + dep.Cfg.Port + c.Close()
}
`)
	return root, []*graph.Node{
		{ID: "third/dep/dep.go", Kind: graph.KindFile, Name: "dep.go", FilePath: "third/dep/dep.go", StartLine: 1, EndLine: 12, Language: "go"},
		{ID: "third/dep/dep.go::Box", Kind: graph.KindType, Name: "Box", FilePath: "third/dep/dep.go", StartLine: 3, EndLine: 3, Language: "go"},
		{ID: "third/dep/dep.go::Box.N", Kind: graph.KindField, Name: "N", FilePath: "third/dep/dep.go", StartLine: 3, EndLine: 3, Language: "go"},
		{ID: "third/dep/dep.go::Cfg", Kind: graph.KindVariable, Name: "Cfg", FilePath: "third/dep/dep.go", StartLine: 5, EndLine: 5, Language: "go"},
		{ID: "third/dep/dep.go::Closer", Kind: graph.KindInterface, Name: "Closer", FilePath: "third/dep/dep.go", StartLine: 7, EndLine: 7, Language: "go"},
		{ID: "third/dep/dep.go::Make", Kind: graph.KindFunction, Name: "Make", FilePath: "third/dep/dep.go", StartLine: 9, EndLine: 12, Language: "go"},
	}
}

// externalIDs lists g's ext:: and module:: nodes and the edges into ext::
// nodes.
func externalIDs(g graph.Store) []string {
	var out []string
	for _, n := range g.AllNodes() {
		if strings.HasPrefix(n.ID, "ext::") || strings.HasPrefix(n.ID, "module::") {
			out = append(out, "node "+n.ID)
		}
	}
	for _, e := range g.AllEdges() {
		if strings.HasPrefix(e.To, "ext::") {
			out = append(out, "edge "+e.From+" -> "+e.To)
		}
	}
	return out
}

// Given a replace target inside the repository, when the full pass and a
// handle-rooted checkout pass load it as a dependency, then none of its
// objects gets an external node or a module node: the repository indexes
// that code itself, as it does the main module's. The same holds when the
// pass is given the repository through a symlink.
func TestInRepoReplaceTargetObjectsGetNoExternalNodes(t *testing.T) {
	root, depNodes := inRepoReplaceFixture(t)
	graphWithDep := func() *graph.Graph {
		g := useGraph(8)
		for _, n := range depNodes {
			g.AddNode(n)
		}
		return g
	}
	full := func(t *testing.T, dir string) {
		g := graphWithDep()
		_, err := newTestProvider(t).EnrichRepoContext(context.Background(), g, "", dir, nil)
		require.NoError(t, err)
		require.Empty(t, externalIDs(g))
	}
	t.Run("full", func(t *testing.T) { full(t, root) })
	t.Run("symlink", func(t *testing.T) {
		link := filepath.Join(resolvedTempDir(t), "link")
		if err := os.Symlink(root, link); err != nil {
			t.Skipf("symlink fixture unavailable: %v", err)
		}
		full(t, link)
	})
	t.Run("checkout", func(t *testing.T) {
		handle := useGraph(8)
		scope := semantic.CheckoutCompilerScope{HandleRoots: true}
		scope.Declarations = &recordingDeclarationReader{nodes: map[string][]*graph.Node{"third/dep/dep.go": depNodes}}
		result, err := runCheckoutScope(t, newTestProvider(t), handle, root, scope)
		require.NoError(t, err)
		require.Equal(t, semantic.CompilerScopeHandleRoots, result.Compiler.Scope)
		require.Empty(t, externalIDs(handle))
	})
}

// Given a replace target in a sibling directory whose name starts with the
// repository's (root host, module host2), when the full pass runs, then its
// objects stay external: the repository holds the directory only below a
// path boundary.
func TestReplaceTargetBesideTheRepositoryStaysExternal(t *testing.T) {
	parent := resolvedTempDir(t)
	root := filepath.Join(parent, "host")
	writeFile(t, root, "go.mod", "module example.com/host\n\ngo 1.21\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ../host2\n")
	writeFile(t, root, "use/use.go", "package use\n\nimport \"example.com/dep\"\n\nfunc Use(s dep.S) int {\n\treturn s.N + dep.F()\n}\n")
	writeGoMod(t, filepath.Join(parent, "host2"), "example.com/dep")
	writeFile(t, parent, "host2/dep.go", "package dep\n\ntype S struct{ N int }\n\nfunc F() int { return 1 }\n")
	g := useGraph(7)
	_, err := newTestProvider(t).EnrichRepoContext(context.Background(), g, "", root, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"ext::go:example.com/dep::F"}, outEdges(g, "use/use.go::Use", graph.EdgeCalls))
	require.Equal(t, []string{"ext::go:example.com/dep::S", "ext::go:example.com/dep::S.N"}, outEdges(g, "use/use.go::Use", graph.EdgeReferences))
}

// Given a repository root, when modules whose directories lie under it are
// checked, then only a directory replacement counts as in-repo: a module that
// is not replaced (its Dir is the module cache, here under the root, as with
// GOPATH inside the repository) and a versioned replace (its Dir is also the
// module cache) stay external, and keep their module node IDs.
func TestInRepoModuleNeedsADirectoryReplacement(t *testing.T) {
	root := resolvedTempDir(t)
	cached := filepath.Join(root, "go", "pkg", "mod", "example.com", "dep@v1.0.0")
	local := filepath.Join(root, "third", "dep")
	e := newExternalsAttribution(graph.New(), nil, "go-types", "", root, nil, nil)
	for _, tc := range []struct {
		name string
		mod  *packages.Module
		want string
	}{
		{name: "not_replaced", mod: &packages.Module{Path: "example.com/dep", Version: "v1.0.0", Dir: cached}, want: "module::go:example.com/dep@v1.0.0"},
		{name: "versioned_replace", mod: &packages.Module{Path: "example.com/dep", Version: "v1.0.0", Dir: cached,
			Replace: &packages.Module{Path: "example.com/fork", Version: "v1.2.3", Dir: cached}}, want: "module::go:example.com/fork@v1.2.3"},
		{name: "directory_replace", mod: &packages.Module{Path: "example.com/dep", Version: "v1.0.0", Dir: local,
			Replace: &packages.Module{Path: "./third/dep", Dir: local}}, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, e.externalModuleNodeID(&packages.Package{PkgPath: "example.com/dep", Module: tc.mod}))
		})
	}
}
