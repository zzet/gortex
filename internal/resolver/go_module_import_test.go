package resolver

import (
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// A Go import of a package in another tracked repository follows the module
// path of that repository's go.mod. The name a repository is tracked under and
// the names of its folders say nothing about the module.
func TestGoImportFollowsModuleOfOtherRepository(t *testing.T) {
	const lib = "example.org/lib"
	for _, tc := range []struct {
		name, spec string
		modules    map[string]string // folder of a go.mod -> its module path
		files      []string
		replaced   bool   // app's go.mod replaces example.org/lib by a folder
		private    string // repository in another workspace
		want       string // empty when the import stays outside
	}{
		{name: "root folder", spec: lib, modules: map[string]string{"lib": lib}, files: []string{"lib/lib.go"}, want: "lib/lib.go"},
		{name: "root folder under another name", spec: lib, modules: map[string]string{"tools": lib}, files: []string{"tools/lib.go"}, want: "tools/lib.go"},
		{name: "subfolder", spec: lib + "/names", modules: map[string]string{"lib": lib}, files: []string{"lib/names/a.go"}, want: "lib/names/a.go"},
		{name: "subfolder under another name", spec: lib + "/names", modules: map[string]string{"tools": lib}, files: []string{"tools/names/a.go"}, want: "tools/names/a.go"},
		{name: "major version", spec: lib + "/v2/names", modules: map[string]string{"lib": lib + "/v2"}, files: []string{"lib/names/a.go"}, want: "lib/names/a.go"},
		{name: "not the repository with the same name", spec: lib + "/names", modules: map[string]string{"lib": "github.com/someone/lib", "tools": lib}, files: []string{"lib/names/a.go", "tools/names/a.go"}, want: "tools/names/a.go"},
		{name: "different module, root folder", spec: "github.com/someone/lib", modules: map[string]string{"lib": lib}, files: []string{"lib/lib.go"}},
		{name: "different module, subfolder", spec: "github.com/someone/lib/names", modules: map[string]string{"lib": lib}, files: []string{"lib/names/a.go"}},
		{name: "module path with the same start", spec: "example.org/library", modules: map[string]string{"tools": lib}, files: []string{"tools/lib.go", "tools/rary/a.go"}},
		{name: "longest module path", spec: lib + "/sub/names", modules: map[string]string{"one": lib, "two": lib + "/sub"}, files: []string{"one/sub/names/a.go", "two/names/a.go"}, want: "two/names/a.go"},
		{name: "shorter module path with the folder", spec: lib + "/sub/names", modules: map[string]string{"one": lib, "two": lib + "/sub"}, files: []string{"one/sub/names/a.go", "two/a.go"}, want: "one/sub/names/a.go"},
		{name: "folder without a package", spec: lib + "/names", modules: map[string]string{"lib": lib}, files: []string{"lib/names/README.md", "lib/names/a_test.go"}},
		{name: "package next to other files", spec: lib, modules: map[string]string{"tools": lib}, files: []string{"tools/README.md", "tools/a_test.go", "tools/lib.go"}, want: "tools/lib.go"},
		{name: "primary checkout before its worktree", spec: lib, modules: map[string]string{"tools@task": lib, "tools": lib}, files: []string{"tools@task/lib.go", "tools/lib.go"}, want: "tools/lib.go"},
		{name: "two forks", spec: lib, modules: map[string]string{"one": lib, "two": lib}, files: []string{"one/lib.go", "two/lib.go"}},
		{name: "two forks, one with the name of the module", spec: lib + "/names", modules: map[string]string{"lib": lib, "two": lib}, files: []string{"lib/names/a.go", "two/names/a.go"}, want: "lib/names/a.go"},
		{name: "nested module next to a major version", spec: lib + "/api/names", modules: map[string]string{"lib": lib + "/v2"}, files: []string{"lib/api/names/a.go"}, want: "lib/api/names/a.go"},
		{name: "nested module with a path of its own", spec: "example.net/api/names", modules: map[string]string{"lib": lib, "lib/staging/api": "example.net/api"}, files: []string{"lib/staging/api/names/a.go"}, want: "lib/staging/api/names/a.go"},
		{name: "root folder of a nested module", spec: "example.net/api", modules: map[string]string{"lib": lib, "lib/staging/api": "example.net/api"}, files: []string{"lib/staging/api/a.go"}, want: "lib/staging/api/a.go"},
		{name: "nested module without a go.mod in the root", spec: "example.net/api/names", modules: map[string]string{"lib/staging/api": "example.net/api"}, files: []string{"lib/staging/api/names/a.go"}, want: "lib/staging/api/names/a.go"},
		{name: "different module with the folder of a nested one", spec: "github.com/someone/api/names", modules: map[string]string{"lib": lib, "lib/staging/api": "example.net/api"}, files: []string{"lib/staging/api/names/a.go"}},
		{name: "folder of a nested module by the root's path", spec: lib + "/staging/api/names", modules: map[string]string{"lib": lib, "lib/staging/api": "example.net/api"}, files: []string{"lib/staging/api/names/a.go"}},
		{name: "nested module in two repositories", spec: "example.net/api/names", modules: map[string]string{"one/api": "example.net/api", "two/api": "example.net/api"}, files: []string{"one/api/names/a.go", "two/api/names/a.go"}},
		{name: "nested module in a checkout and its worktree", spec: "example.net/api/names", modules: map[string]string{"one@task/api": "example.net/api", "one/api": "example.net/api"}, files: []string{"one@task/api/names/a.go", "one/api/names/a.go"}, want: "one/api/names/a.go"},
		{name: "own nested module that only a fork has the package of", spec: "example.net/api/names", modules: map[string]string{"app/api": "example.net/api", "fork/api": "example.net/api"}, files: []string{"fork/api/names/a.go"}},
		{name: "replaced module", spec: lib + "/names", modules: map[string]string{"lib": lib}, files: []string{"lib/names/a.go"}, replaced: true},
		{name: "another workspace", spec: lib, modules: map[string]string{"tools": lib}, files: []string{"tools/lib.go"}, private: "tools"},
		{name: "own package first", spec: "example.org/app/names", modules: map[string]string{"fork": "example.org/app"}, files: []string{"app/names/a.go", "fork/names/a.go"}, want: "app/names/a.go"},
		{name: "own package that only a fork has", spec: "example.org/app/names", modules: map[string]string{"fork": "example.org/app"}, files: []string{"fork/names/a.go"}},
		{name: "link parked while its repository was away", spec: "tools/names", modules: map[string]string{"tools": lib}, files: []string{"tools/names/a.go"}, want: "tools/names/a.go"},
		{name: "no go.mod", spec: lib + "/names", files: []string{"lib/names/a.go"}, want: "lib/names/a.go"},
	} {
		for _, route := range []string{"master", "cross-repo"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				g := graph.New()
				file := func(path string) *graph.Node {
					repo, _, _ := strings.Cut(path, "/")
					node := &graph.Node{ID: path, Name: path, Kind: graph.KindFile, RepoPrefix: repo, WorkspaceID: "shared", FilePath: path, Language: "go"}
					if repo == tc.private {
						node.WorkspaceID = "private"
					}
					return node
				}
				nodes := []*graph.Node{file("app/main.go")}
				for _, path := range tc.files {
					nodes = append(nodes, file(path))
				}
				g.AddBatch(nodes, nil)
				g.AddEdge(&graph.Edge{From: "app/main.go", To: "unresolved::import::" + tc.spec, Kind: graph.EdgeImports, FilePath: "app/main.go", Line: 3})
				modules := map[string]string{"app": "example.org/app"}
				for repo, module := range tc.modules {
					modules[repo] = module
				}
				replacements := map[string][]GoModuleReplacement{}
				if tc.replaced {
					replacements["app"] = []GoModuleReplacement{{Module: lib}}
				}
				closed := func(string) []CrossWorkspaceDepRule { return nil }
				if route == "master" {
					r := New(g)
					r.SetGoModules(modules)
					r.SetGoModuleReplacementLookup(func() map[string][]GoModuleReplacement { return replacements })
					r.SetCrossWorkspaceDepLookup(closed)
					r.ResolveAll()
				} else {
					cr := NewCrossRepo(g)
					cr.SetGoModules(modules)
					cr.SetGoModuleReplacements(replacements)
					cr.SetCrossWorkspaceDepLookup(closed)
					cr.ResolveAll()
				}
				var got []string
				for _, e := range g.GetOutEdges("app/main.go") {
					if e.Kind == graph.EdgeImports {
						got = append(got, e.To)
					}
				}
				if len(got) != 1 {
					t.Fatalf("got %d imports, want one: %v", len(got), got)
				}
				if tc.want == "" {
					if g.GetNode(got[0]) != nil {
						t.Fatalf("import %q leads to %s, want it outside", tc.spec, got[0])
					}
				} else if got[0] != tc.want {
					t.Fatalf("import %q leads to %s, want %s", tc.spec, got[0], tc.want)
				}
			})
		}
	}
}

// A tracked repository has nodes for the standard library functions it calls.
// Importing one of its packages brings those into reach of a method call whose
// receiver type is unknown, and none of them is the method.
func TestMethodCallLeavesOtherRepositoryStdlib(t *testing.T) {
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "app/main.go", Name: "main.go", Kind: graph.KindFile, RepoPrefix: "app", FilePath: "app/main.go", Language: "go"},
		{ID: "app/main.go::Use", Name: "Use", Kind: graph.KindFunction, RepoPrefix: "app", FilePath: "app/main.go", Language: "go"},
		{ID: "lib/lib.go", Name: "lib.go", Kind: graph.KindFile, RepoPrefix: "lib", FilePath: "lib/lib.go", Language: "go"},
		{ID: "lib::stdlib::io::WriteString", Name: "WriteString", Kind: graph.KindFunction, RepoPrefix: "lib", Language: "go"},
	}, nil)
	g.AddEdge(&graph.Edge{From: "app/main.go", To: "lib/lib.go", Kind: graph.EdgeImports, FilePath: "app/main.go", Line: 3})
	g.AddEdge(&graph.Edge{From: "app/main.go::Use", To: "unresolved::*.WriteString", Kind: graph.EdgeCalls, FilePath: "app/main.go", Line: 7})
	NewCrossRepo(g).ResolveAll()
	if row := goModuleBindingCall(t, g, "app/main.go::Use"); row.To != "unresolved::*.WriteString" {
		t.Fatalf("the method call leads to %s, want it open", row.To)
	}
}

// A field passed as an argument has no node that names its repository. The file
// does, also when the repository has no go.mod in its root.
func TestGoArgumentStaysInItsCheckoutWithoutARootModule(t *testing.T) {
	const spec = "example.net/api"
	modules := map[string]string{"app/api": spec, "app@task/api": spec}
	for _, route := range []string{"master", "cross-repo"} {
		t.Run(route, func(t *testing.T) {
			g := graph.New()
			var nodes []*graph.Node
			for _, repo := range []string{"app", "app@task"} {
				for _, name := range []string{"main.go", "api/api.go"} {
					id := repo + "/" + name
					nodes = append(nodes, &graph.Node{ID: id, Name: name, Kind: graph.KindFile, RepoPrefix: repo, FilePath: id, Language: "go"})
				}
				id := repo + "/api/api.go"
				nodes = append(nodes, &graph.Node{ID: id + "::Take", Name: "Take", Kind: graph.KindFunction, RepoPrefix: repo, FilePath: id, Language: "go"})
			}
			g.AddBatch(nodes, nil)
			for _, repo := range []string{"app", "app@task"} {
				g.AddEdge(&graph.Edge{From: repo + "/unresolved::*.Size", To: "unresolved::extern::" + spec + "::Take", Kind: graph.EdgeArgOf, FilePath: repo + "/main.go", Line: 5})
			}
			if route == "master" {
				r := New(g)
				r.SetGoModules(modules)
				r.ResolveAll()
			} else {
				cr := NewCrossRepo(g)
				cr.SetGoModules(modules)
				cr.ResolveAll()
			}
			for e := range g.EdgesByKind(graph.EdgeArgOf) {
				repo, _, _ := strings.Cut(e.FilePath, "/")
				if n := g.GetNode(e.To); n != nil && n.RepoPrefix != repo {
					t.Errorf("an argument in %s leads to %s", repo, e.To)
				}
			}
		})
	}
}

// The flag is the same whichever pass links the argument.
func TestGoArgumentIntoOtherRepositoryIsCrossRepo(t *testing.T) {
	const spec = "example.net/api"
	modules := map[string]string{"app": "example.org/app", "lib/api": spec}
	for _, route := range []string{"master", "cross-repo"} {
		t.Run(route, func(t *testing.T) {
			g := graph.New()
			g.AddBatch([]*graph.Node{
				{ID: "app/main.go", Name: "main.go", Kind: graph.KindFile, RepoPrefix: "app", FilePath: "app/main.go", Language: "go"},
				{ID: "lib/api/api.go", Name: "api.go", Kind: graph.KindFile, RepoPrefix: "lib", FilePath: "lib/api/api.go", Language: "go"},
				{ID: "lib/api/api.go::Take", Name: "Take", Kind: graph.KindFunction, RepoPrefix: "lib", FilePath: "lib/api/api.go", Language: "go"},
			}, nil)
			g.AddEdge(&graph.Edge{From: "app/unresolved::*.Size", To: "unresolved::extern::" + spec + "::Take", Kind: graph.EdgeArgOf, FilePath: "app/main.go", Line: 5})
			if route == "master" {
				r := New(g)
				r.SetGoModules(modules)
				r.ResolveAll()
			} else {
				cr := NewCrossRepo(g)
				cr.SetGoModules(modules)
				cr.ResolveAll()
			}
			for e := range g.EdgesByKind(graph.EdgeArgOf) {
				if e.To != "lib/api/api.go::Take" || !e.CrossRepo {
					t.Errorf("the argument leads to %s, cross-repo %v", e.To, e.CrossRepo)
				}
			}
		})
	}
}
