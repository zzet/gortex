package resolver

import (
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

type parentDecl struct {
	file, name string
	kind       graph.NodeKind
	start, end int
	meta       map[string]any
}

// resolvedParent resolves the parent Base of the class Top in file and returns its ID.
func resolvedParent(language, file string, kind graph.EdgeKind, line int, meta map[string]any, decls ...parentDecl) string {
	g := graph.New()
	for _, d := range decls {
		g.AddNode(&graph.Node{
			ID: "repo/" + d.file + "::" + d.name, Kind: d.kind, Name: d.name, FilePath: "repo/" + d.file,
			StartLine: d.start, EndLine: d.end, Language: language, RepoPrefix: "repo", Meta: d.meta,
		})
	}
	e := &graph.Edge{From: "repo/" + file + "::Top", To: graph.UnresolvedMarker + "Base", Kind: kind, FilePath: "repo/" + file, Line: line, Meta: meta}
	New(g).resolveTypeRef(e, "Base", &ResolveStats{})
	return e.To
}

// A class whose parent stands in its own file does not extend the class of that name in another
// one, whatever the names of the files are. An import or a qualifier before the name decides first.
func TestParentInTheSameFile(t *testing.T) {
	type meta = map[string]any
	for _, tc := range []struct {
		name, language, file string
		own                  bool
		kind                 graph.EdgeKind
		meta                 meta
	}{
		{"python", "python", "test_top.py", true, graph.EdgeExtends, meta{graph.ParentImportMeta: graph.ParentInOwnFile}},
		{"typescript", "typescript", "top.test.ts", true, graph.EdgeExtends, meta{"ref_context": graph.RefContextInherit}},
		{"typescript, implements", "typescript", "top.test.ts", true, graph.EdgeImplements, nil},
		{"java", "java", "tests/Top.java", true, graph.EdgeExtends, nil},
		{"csharp", "csharp", "tests/Top.cs", true, graph.EdgeImplements, nil},
		{"kotlin", "kotlin", "tests/Top.kt", true, graph.EdgeExtends, nil},
		{"ruby", "ruby", "test_top.rb", true, graph.EdgeExtends, meta{"via": "include"}},
		{"julia, with type parameters", "julia", "test_top.jl", true, graph.EdgeExtends, meta{"base_path": "Base{T}"}},
		{"python, not a class of the file", "python", "test_top.py", false, graph.EdgeExtends, nil},
		{"python, a module before the name", "python", "test_top.py", false, graph.EdgeExtends, meta{"base_path": "forms.Base"}},
		{"python, an import of the name", "python", "test_top.py", false, graph.EdgeExtends, meta{graph.ParentImportMeta: "app"}},
		{"python, a relative import", "python", "test_top.py", false, graph.EdgeExtends, meta{graph.ParentImportMeta: "./lib/app"}},
		{"python, an import from outside", "python", "test_top.py", false, graph.EdgeExtends, meta{graph.ParentImportMeta: "django.forms"}},
		{"typescript, a namespace before the name", "typescript", "top.test.ts", false, graph.EdgeExtends, meta{"base_path": "forms.Base"}},
		{"csharp, a namespace before the name", "csharp", "tests/Top.cs", false, graph.EdgeExtends, meta{"target_fqn": "Lib.Base"}},
		{"dart, which drops a prefix", "dart", "top_test.dart", false, graph.EdgeImplements, nil},
		{"visual basic, which drops a namespace", "vbnet", "tests/Top.vb", false, graph.EdgeImplements, nil},
		{"go", "go", "top_test.go", false, graph.EdgeExtends, nil},
		{"rust", "rust", "tests/top.rs", false, graph.EdgeExtends, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := "lib/app" + path.Ext(tc.file)
			want := "repo/" + other + "::Base"
			if tc.own {
				want = "repo/" + tc.file + "::Base"
			}
			require.Equal(t, want, resolvedParent(tc.language, tc.file, tc.kind, 5, tc.meta,
				parentDecl{other, "Base", graph.KindType, 1, 3, nil},
				parentDecl{tc.file, "Base", graph.KindType, 1, 3, nil},
				parentDecl{tc.file, "Top", graph.KindType, 5, 7, nil}))
		})
	}
}

// A relative import says which of two modules has the parent, a file or a folder.
func TestParentFromARelativeImport(t *testing.T) {
	files := []string{"app/one.py", "app/two.py", "app/three/__init__.py"}
	for i, module := range []string{"./app/one", "./app/two", "./app/three"} {
		decls := []parentDecl{{"top.py", "Top", graph.KindType, 5, 7, nil}}
		for _, file := range append([]string{"top.py"}, files...) {
			decls = append(decls, parentDecl{file, "Base", graph.KindType, 1, 3, nil})
		}
		require.Equal(t, "repo/"+files[i]+"::Base", resolvedParent("python", "top.py", graph.EdgeExtends, 5, map[string]any{graph.ParentImportMeta: module}, decls...))
	}
}

// A type inside another one is meant only there, and one inside a function only in that function.
func TestParentInsideAnotherDeclaration(t *testing.T) {
	const own, other = true, false
	for _, tc := range []struct {
		name, language, file string
		want                 bool
		line                 int // of Top
		meta                 map[string]any
		decls                []parentDecl // of the file, besides Top
	}{
		{"kotlin, beside its owner", "kotlin", "b.kt", other, 9, nil, []parentDecl{{"b.kt", "Outer", graph.KindType, 1, 7, nil}, {"b.kt", "Base", graph.KindType, 2, 4, nil}}},
		{"kotlin, in its owner", "kotlin", "b.kt", own, 5, nil, []parentDecl{{"b.kt", "Outer", graph.KindType, 1, 9, nil}, {"b.kt", "Base", graph.KindType, 2, 4, nil}}},
		{"kotlin, deeper in its owner", "kotlin", "b.kt", own, 6, nil, []parentDecl{{"b.kt", "Outer", graph.KindType, 1, 12, nil}, {"b.kt", "Base", graph.KindType, 2, 4, nil}, {"b.kt", "Mid", graph.KindType, 5, 11, nil}}},
		{"kotlin, the owner itself", "kotlin", "b.kt", other, 1, nil, []parentDecl{{"b.kt", "Base", graph.KindType, 2, 3, nil}}},
		{"ruby, mixed into its owner", "ruby", "b.rb", own, 3, map[string]any{"via": "include"}, []parentDecl{{"b.rb", "Base", graph.KindType, 4, 5, nil}}},
		{"csharp, beside its owner", "csharp", "b.cs", other, 9, nil, []parentDecl{{"b.cs", "Outer", graph.KindType, 1, 7, nil}, {"b.cs", "Base", graph.KindType, 2, 4, map[string]any{graph.MetaEnclosingType: "Outer"}}}},
		{"csharp, in its owner", "csharp", "b.cs", own, 5, nil, []parentDecl{{"b.cs", "Outer", graph.KindType, 1, 9, nil}, {"b.cs", "Base", graph.KindType, 2, 4, map[string]any{graph.MetaEnclosingType: "Outer"}}}},
		{"typescript, in the function", "typescript", "b.ts", own, 5, nil, []parentDecl{{"b.ts", "make", graph.KindFunction, 1, 9, nil}, {"b.ts", "Base", graph.KindType, 2, 4, nil}}},
		{"typescript, outside the function", "typescript", "b.ts", other, 12, nil, []parentDecl{{"b.ts", "make", graph.KindFunction, 1, 9, nil}, {"b.ts", "Base", graph.KindType, 2, 4, nil}}},
		// The second function has a Base too, which has no node of its own.
		{"typescript, in another function", "typescript", "b.ts", own, 14, nil, []parentDecl{{"b.ts", "make", graph.KindFunction, 1, 9, nil}, {"b.ts", "Base", graph.KindType, 2, 4, nil}, {"b.ts", "again", graph.KindFunction, 11, 19, nil}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			top := parentDecl{tc.file, "Top", graph.KindType, tc.line, tc.line + 2, nil}
			if tc.name == "kotlin, the owner itself" || tc.name == "ruby, mixed into its owner" {
				top.start, top.end = 1, 9
			}
			elsewhere := "a" + path.Ext(tc.file)
			want := "repo/" + elsewhere + "::Base"
			if tc.want {
				want = "repo/" + tc.file + "::Base"
			}
			decls := append([]parentDecl{{elsewhere, "Base", graph.KindType, 1, 3, nil}, top}, tc.decls...)
			require.Equal(t, want, resolvedParent(tc.language, tc.file, graph.EdgeExtends, tc.line, tc.meta, decls...))
		})
	}
}

// Of several types with the name the last one above the class is its parent.
func TestNearerAbove(t *testing.T) {
	one, two, three := &graph.Node{ID: "1", StartLine: 1}, &graph.Node{ID: "2", StartLine: 10}, &graph.Node{ID: "3", StartLine: 30}
	require.True(t, nearerAbove(two, one, 20))
	require.True(t, nearerAbove(one, two, 5))
	require.True(t, nearerAbove(one, three, 20))
	require.True(t, nearerAbove(two, three, 5))
	require.False(t, nearerAbove(three, two, 20))
}

// A class whose parent has its own name extends another class, and what stands behind an imported
// Python module isn't a class of the file. A package says where the name comes from; without that
// the parent stays open instead of going to any class of the name.
func TestParentIsNotTheClassItself(t *testing.T) {
	type meta = map[string]any
	imported := func(module string) meta { return meta{"base_path": "m.Base", graph.ParentImportMeta: module} }
	for _, tc := range []struct {
		name, file, from, want string
		kind                   graph.EdgeKind
		meta                   meta
	}{
		{"java", "Top.java", "Base", "", graph.EdgeExtends, nil},
		{"typescript, implements", "top.ts", "Base", "", graph.EdgeImplements, meta{"base_path": "m.Base"}},
		{"ruby", "top.rb", "Base", "", graph.EdgeExtends, nil},
		{"c++", "top.cpp", "Base", "", graph.EdgeExtends, nil},
		{"go", "top.go", "Base", "", graph.EdgeComposes, nil},
		{"python", "top.py", "Base", "", graph.EdgeExtends, meta{"base_path": "m.Base"}},
		{"python, module of the parent", "top.py", "Base", "lib/impl.py", graph.EdgeExtends, imported("lib.impl")},
		{"python, package that hands it on", "top.py", "Base", "lib/impl.py", graph.EdgeExtends, imported("lib")},
		{"python, relative package", "top.py", "Base", "lib/impl.py", graph.EdgeExtends, imported("./lib")},
		{"python, module that isn't there", "top.py", "Base", "", graph.EdgeExtends, imported("unittest")},
		{"python, another class of the file", "top.py", "Top", "", graph.EdgeExtends, imported("unittest")},
		{"python, package for another class of the file", "top.py", "Top", "lib/impl.py", graph.EdgeExtends, imported("lib")},
		{"python, class for a failed import", "top.py", "Top", "top.py", graph.EdgeExtends, meta{graph.ParentImportMeta: "unittest"}},
		{"python, a value before the name", "top.py", "Top", "top.py", graph.EdgeExtends, meta{"base_path": "self.Base"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: "repo/lib/__init__.py", Kind: graph.KindFile, Name: "__init__.py", FilePath: "repo/lib/__init__.py", RepoPrefix: "repo", Language: "python",
				Meta: meta{graph.PyReexportsMeta: meta{"Base": "./lib/impl#Base"}}})
			language := strings.SplitN(tc.name, ",", 2)[0]
			for _, file := range []string{tc.file, "lib/impl.py", "lib/other.py"} {
				g.AddNode(&graph.Node{ID: "repo/" + file + "::Base", Kind: graph.KindType, Name: "Base", FilePath: "repo/" + file, StartLine: 1, EndLine: 3, Language: language, RepoPrefix: "repo"})
			}
			g.AddNode(&graph.Node{ID: "repo/" + tc.file + "::Top", Kind: graph.KindType, Name: "Top", FilePath: "repo/" + tc.file, StartLine: 5, EndLine: 7, Language: language, RepoPrefix: "repo"})
			e := &graph.Edge{From: "repo/" + tc.file + "::" + tc.from, To: graph.UnresolvedMarker + "Base", Kind: tc.kind, FilePath: "repo/" + tc.file, Line: 5, Meta: tc.meta}
			g.AddEdge(e)
			New(g).ResolveAll()
			want := graph.UnresolvedMarker + "Base"
			if tc.want != "" {
				want = "repo/" + tc.want + "::Base"
			}
			require.Equal(t, want, g.GetOutEdges(e.From)[0].To)
		})
	}
}
