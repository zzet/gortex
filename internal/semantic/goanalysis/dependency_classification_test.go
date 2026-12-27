package goanalysis

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// transitiveDependencySource is app.go of transitiveDependencyFixture. Run
// calls a method of a type from example.com/deep, a module the package never
// imports: it reaches the type through example.com/dep.
const transitiveDependencySource = `package app

import (
	"fmt"

	"example.com/dep"
)

func Run() {
	fmt.Println(dep.Make().Dive())
}
`

// transitiveDependencyFixture is a module whose dependencies live outside it:
// example.com/dep, imported by the source given, and example.com/deep,
// imported only by dep. It has a test-only import and a file its build
// constraint excludes as well.
func transitiveDependencyFixture(t *testing.T, source string) string {
	t.Helper()
	deps := resolvedTempDir(t)
	writeGoMod(t, filepath.Join(deps, "deep"), "example.com/deep")
	writeFile(t, deps, "deep/deep.go", "package deep\n\ntype Diver struct{}\n\nfunc (Diver) Dive() int { return 1 }\n")
	writeFile(t, deps, "dep/go.mod", "module example.com/dep\n\ngo 1.21\n\nrequire example.com/deep v0.0.0\n")
	writeFile(t, deps, "dep/dep.go", "package dep\n\nimport \"example.com/deep\"\n\nfunc Make() deep.Diver { return deep.Diver{} }\n")

	root := resolvedTempDir(t)
	replace := func(name string) string {
		return "replace example.com/" + name + " => \"" + filepath.ToSlash(filepath.Join(deps, name)) + "\"\n"
	}
	writeFile(t, root, "go.mod", "module example.com/app\n\ngo 1.21\n\n"+
		"require example.com/dep v0.0.0\n\nrequire example.com/deep v0.0.0 // indirect\n\n"+replace("dep")+replace("deep"))
	writeFile(t, root, "app.go", source)
	writeFile(t, root, "app_test.go", "package app\n\nimport (\n\t\"testing\"\n\t\"testing/quick\"\n)\n\nfunc TestRun(t *testing.T) { _ = quick.Check(func() bool { return true }, nil) }\n")
	writeFile(t, root, "excluded.go", "//go:build ignore\n\npackage app\n\nimport _ \"net/http\"\n")
	return root
}

// Given a whole-module pass, when a function uses the standard library and a
// module it reaches only through another one, then the one compiler load
// classifies both: no second listing of the dependency closure runs. The same
// holds for a committed tree whose content the overlay supplies.
func TestWholeModuleLoadClassifiesDependenciesWithoutASecondListing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		onDisk string
		scope  *semantic.CheckoutCompilerScope
	}{
		{name: "working copy", onDisk: transitiveDependencySource},
		{name: "committed tree", onDisk: "package app\n\nfunc Edited() {}\n", scope: &semantic.CheckoutCompilerScope{Committed: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := transitiveDependencyFixture(t, tc.onDisk)
			ctx := context.Background()
			if tc.scope != nil {
				tc.scope.Overlay = map[string][]byte{filepath.Join(root, "app.go"): []byte(transitiveDependencySource)}
				ctx = semantic.WithCheckoutCompilerScope(ctx, *tc.scope)
			}
			g := graph.New()
			g.AddNode(&graph.Node{ID: "app.go", Kind: graph.KindFile, Name: "app.go", FilePath: "app.go", StartLine: 1, EndLine: 11, Language: "go"})
			g.AddNode(&graph.Node{ID: "app.go::Run", Kind: graph.KindFunction, Name: "Run", FilePath: "app.go", StartLine: 9, EndLine: 11, Language: "go"})
			loader := &countingLoader{}
			p := newTestProvider(t)
			p.packagesLoad = loader.load

			_, err := p.EnrichRepoContext(ctx, g, "", root, nil)
			require.NoError(t, err)
			require.Equal(t, 1, loader.typed)
			require.Zero(t, loader.meta, "the compiler load already lists the dependency closure")

			// module returns the module node an external symbol depends on.
			module := func(id string) *graph.Node {
				require.NotNil(t, g.GetNode(id), "missing %s", id)
				for _, e := range g.GetOutEdges(id) {
					if e.Kind == graph.EdgeDependsOnModule {
						return g.GetNode(e.To)
					}
				}
				t.Fatalf("%s depends on no module", id)
				return nil
			}
			require.Equal(t, stdlibModuleID, module("ext::go:fmt::Println").ID)
			require.Equal(t, "example.com/dep", module("ext::go:example.com/dep::Make").Meta["replaced_path"])
			require.Equal(t, "example.com/deep", module("ext::go:example.com/deep::Diver.Dive").Meta["replaced_path"])
		})
	}
}

// The whole-module pass relies on go/packages linking every package of the
// import closure, with its module, under a mode that does not ask for
// NeedDeps. This holds that against a listing that does ask for it, so an
// upgrade that returns bare stubs fails here instead of dropping external
// calls.
func TestCompilerLoadCarriesTheModuleOfEveryDependency(t *testing.T) {
	root := transitiveDependencyFixture(t, transitiveDependencySource)
	p := NewProvider(ModeTypeCheck, true, zap.NewNop())
	program, err := p.loadCompilerProgram(context.Background(), root, nil, "./...")
	require.NoError(t, err)
	listed, err := packages.Load(&packages.Config{
		Mode:  packages.NeedName | packages.NeedImports | packages.NeedDeps | packages.NeedModule,
		Dir:   root,
		Tests: true,
	}, "./...")
	require.NoError(t, err)

	modules := func(roots []*packages.Package) map[string]string {
		out := map[string]string{}
		packages.Visit(roots, nil, func(pkg *packages.Package) {
			out[pkg.PkgPath] = ""
			if pkg.Module != nil {
				out[pkg.PkgPath] = pkg.Module.Path
			}
		})
		return out
	}
	got := modules(program.pkgs)
	require.NotContains(t, got, "", "an import was left as a stub without a path")
	require.Equal(t, "example.com/deep", got["example.com/deep"])
	require.Contains(t, got, "testing/quick")
	for path, module := range modules(listed) {
		require.Contains(t, got, path)
		require.Equal(t, module, got[path], path)
	}
}
