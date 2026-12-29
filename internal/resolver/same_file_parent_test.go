package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A bare parent name resolves to the type declared in the subclass's own file,
// across the languages whose hierarchy edges flow through resolveTypeRef. The
// canonical non-test definition in another file must not steal the parent or
// the method override derived from it (issue #3408).
func TestSameFileParent_SelectsLocalTypeAcrossLanguages(t *testing.T) {
	for _, tc := range []struct {
		lang, ext string
	}{
		{"python", "py"},
		{"typescript", "ts"},
		{"javascript", "js"},
		{"go", "go"},
		{"java", "java"},
		{"kotlin", "kt"},
		{"ruby", "rb"},
		{"php", "php"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			const repo = "repo"
			other, local := repo+"/app."+tc.ext, repo+"/test_top."+tc.ext
			g := graph.New()
			typeNode := func(file, name string, line int) *graph.Node {
				return &graph.Node{
					ID: file + "::" + name, Kind: graph.KindType, Name: name,
					FilePath: file, StartLine: line, EndLine: line + 3,
					Language: tc.lang, RepoPrefix: repo,
					Meta: map[string]any{"visibility": "public"},
				}
			}
			methodNode := func(file, owner, name string, line int) *graph.Node {
				return &graph.Node{
					ID: file + "::" + owner + "." + name, Kind: graph.KindMethod, Name: name,
					FilePath: file, StartLine: line, EndLine: line + 2,
					Language: tc.lang, RepoPrefix: repo,
				}
			}
			g.AddNode(typeNode(other, "Base", 1))
			g.AddNode(methodNode(other, "Base", "run", 2))
			g.AddNode(typeNode(local, "Base", 1))
			g.AddNode(methodNode(local, "Base", "run", 2))
			g.AddNode(typeNode(local, "Top", 6))
			g.AddNode(methodNode(local, "Top", "run", 7))
			g.AddEdge(&graph.Edge{From: other + "::Base.run", To: other + "::Base", Kind: graph.EdgeMemberOf, FilePath: other, Line: 2})
			g.AddEdge(&graph.Edge{From: local + "::Base.run", To: local + "::Base", Kind: graph.EdgeMemberOf, FilePath: local, Line: 2})
			g.AddEdge(&graph.Edge{From: local + "::Top.run", To: local + "::Top", Kind: graph.EdgeMemberOf, FilePath: local, Line: 7})
			ext := &graph.Edge{From: local + "::Top", To: "unresolved::Base", Kind: graph.EdgeExtends, FilePath: local, Line: 6}
			g.AddEdge(ext)

			r := New(g)
			r.ResolveAll()
			r.InferOverrides()

			require.Equal(t, local+"::Base", ext.To, "%s: unqualified parent must be the same-file Base", tc.lang)
			require.True(t, hasSameFileParentEdge(g, local+"::Top.run", local+"::Base.run", graph.EdgeOverrides),
				"%s: override must follow the same-file parent", tc.lang)
			require.False(t, hasSameFileParentEdge(g, local+"::Top.run", other+"::Base.run", graph.EdgeOverrides),
				"%s: no override to the other file's Base", tc.lang)
		})
	}
}

// Only an unqualified parent with no import, package, namespace or FQN evidence
// takes the same-file preference.
func TestSameFileParent_DeferToExplicitQualifiers(t *testing.T) {
	const repo = "repo"
	other, local := repo+"/app.py", repo+"/forms.py"
	for _, tc := range []struct {
		name string
		meta map[string]any
		to   string
		want string
	}{
		{name: "qualified base_path", meta: map[string]any{"base_path": "forms.ModelForm"}, to: "unresolved::ModelForm", want: other + "::ModelForm"},
		{name: "parent import binding", meta: map[string]any{"parent_import": "./app"}, to: "unresolved::ModelForm", want: other + "::ModelForm"},
		{name: "explicit FQN", meta: map[string]any{"target_fqn": "App\\ModelForm"}, to: "unresolved::ModelForm", want: other + "::ModelForm"},
		{name: "qualified name", to: "unresolved::forms.ModelForm", want: "unresolved::forms.ModelForm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: other + "::ModelForm", Kind: graph.KindType, Name: "ModelForm", FilePath: other, Language: "python", RepoPrefix: repo, Meta: map[string]any{"visibility": "public"}})
			g.AddNode(&graph.Node{ID: local + "::ModelForm", Kind: graph.KindType, Name: "ModelForm", FilePath: local, StartLine: 2, Language: "python", RepoPrefix: repo, Meta: map[string]any{"visibility": "public"}})
			g.AddNode(&graph.Node{ID: local + "::MyForm", Kind: graph.KindType, Name: "MyForm", FilePath: local, StartLine: 8, Language: "python", RepoPrefix: repo})
			ext := &graph.Edge{From: local + "::MyForm", To: tc.to, Kind: graph.EdgeExtends, FilePath: local, Line: 8, Meta: tc.meta}
			g.AddEdge(ext)

			New(g).ResolveAll()

			require.Equal(t, tc.want, ext.To, "qualifier must decide over the same file")
		})
	}
}

// In Python the later binding counts: an import below a local definition
// rebinds the name, while a local definition below an import wins.
func TestSameFileParent_PythonImportOrder(t *testing.T) {
	const repo = "repo"
	other, local := repo+"/app.py", repo+"/test_top.py"
	for _, tc := range []struct {
		name       string
		importLine int
		localLine  int
		want       string
	}{
		{"definition after import", 1, 3, local + "::Base"},
		{"import after definition", 3, 1, other + "::Base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: other + "::Base", Kind: graph.KindType, Name: "Base", FilePath: other, Language: "python", RepoPrefix: repo, Meta: map[string]any{"visibility": "public"}})
			g.AddNode(&graph.Node{ID: local + "::Base", Kind: graph.KindType, Name: "Base", FilePath: local, StartLine: tc.localLine, Language: "python", RepoPrefix: repo, Meta: map[string]any{"visibility": "public"}})
			g.AddNode(&graph.Node{ID: local + "::Top", Kind: graph.KindType, Name: "Top", FilePath: local, StartLine: 8, Language: "python", RepoPrefix: repo})
			g.AddEdge(&graph.Edge{
				From: local, To: "unresolved::extern::app.Base::Base", Kind: graph.EdgeImports,
				FilePath: local, Line: tc.importLine,
			})
			ext := &graph.Edge{From: local + "::Top", To: "unresolved::Base", Kind: graph.EdgeExtends, FilePath: local, Line: 8}
			g.AddEdge(ext)

			New(g).ResolveAll()

			require.Equal(t, tc.want, ext.To)
		})
	}
}

// A same-file type declared after the parent edge cannot be its parent; a
// non-hierarchy type-use edge keeps the canonical-definition ranking.
func TestSameFileParent_KeepsCanonicalRankOutsideLocalParents(t *testing.T) {
	const repo = "repo"
	other, local := repo+"/app.ts", repo+"/test_top.ts"
	g := graph.New()
	g.AddNode(&graph.Node{ID: other + "::Base", Kind: graph.KindType, Name: "Base", FilePath: other, StartLine: 1, Language: "typescript", RepoPrefix: repo, Meta: map[string]any{"visibility": "public"}})
	g.AddNode(&graph.Node{ID: local + "::Base", Kind: graph.KindType, Name: "Base", FilePath: local, StartLine: 9, Language: "typescript", RepoPrefix: repo, Meta: map[string]any{"visibility": "public"}})
	g.AddNode(&graph.Node{ID: local + "::Top", Kind: graph.KindType, Name: "Top", FilePath: local, StartLine: 2, Language: "typescript", RepoPrefix: repo})
	ext := &graph.Edge{From: local + "::Top", To: "unresolved::Base", Kind: graph.EdgeExtends, FilePath: local, Line: 2}
	g.AddEdge(ext)
	ref := &graph.Edge{From: local + "::Top", To: "unresolved::Base", Kind: graph.EdgeReferences, FilePath: local, Line: 3}
	g.AddEdge(ref)

	New(g).ResolveAll()

	require.Equal(t, other+"::Base", ext.To, "a later same-file definition cannot be the parent")
	require.Equal(t, other+"::Base", ref.To, "non-hierarchy references keep canonical ranking")
}

func hasSameFileParentEdge(g graph.Store, from, to string, kind graph.EdgeKind) bool {
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == kind && e.To == to {
			return true
		}
	}
	return false
}
