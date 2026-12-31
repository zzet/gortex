package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// kotlinTypeNode builds a type node with the metadata the JVM extractors
// actually stamp: scope_pkg, visibility and type_flavor, plus file_scope_type
// for a unique top-level Java declaration. Nested classes carry no receiver.
func kotlinTypeNode(id, file, name, lang, pkg string, topLevelJava bool) *graph.Node {
	meta := map[string]any{"scope_pkg": pkg, "visibility": "public", "type_flavor": "class"}
	if topLevelJava {
		meta["file_scope_type"] = true
	}
	return &graph.Node{ID: id, Kind: graph.KindType, Name: name, FilePath: file, Language: lang, Meta: meta}
}

func kotlinFileNode(path string, imports ...string) *graph.Node {
	n := &graph.Node{ID: path, Kind: graph.KindFile, Name: path, FilePath: path, Language: "kotlin"}
	if len(imports) > 0 {
		n.Meta = map[string]any{"kotlin_imports": imports}
	}
	return n
}

// The single import of a name decides which same-named type a Kotlin type use
// means; an explicit import with no real match keeps the link open.
func TestKotlinNarrowByImport(t *testing.T) {
	own := kotlinTypeNode("app/Use.kt::Test", "app/Use.kt", "Test", "kotlin", "app", false)
	other := kotlinTypeNode("app/other/Test.java::Test", "app/other/Test.java", "Test", "java", "app.other", true)
	same := kotlinTypeNode("app/Test.java::Test", "app/Test.java", "Test", "java", "app", true)
	nested := kotlinTypeNode("app/Outer.java::Test", "app/Outer.java", "Test", "java", "app", false)
	modelNested := kotlinTypeNode("app/model/Outer.java::Test", "app/model/Outer.java", "Test", "java", "app.model", false)
	ktNested := kotlinTypeNode("app/model/Outer.kt::Test", "app/model/Outer.kt", "Test", "kotlin", "app.model", false)
	ktTopInOwnerFile := kotlinTypeNode("app/Outer.kt::Test", "app/Outer.kt", "Test", "kotlin", "app", false)
	fnUtil := &graph.Node{ID: "app/util/Util.kt::Test", Kind: graph.KindFunction, Name: "Test", FilePath: "app/util/Util.kt", Language: "kotlin",
		Meta: map[string]any{"scope_pkg": "app.util", "visibility": "public"}}
	// The shared annotation node EmitAnnotationEdge produces: KindType, the
	// emitting file as FilePath, synthetic — no real definition behind it.
	anno := &graph.Node{ID: "annotation::kotlin::Test", Kind: graph.KindType, Name: "Test", FilePath: "app/Use.kt", Language: "kotlin",
		Meta: map[string]any{"kind": "annotation", "synthetic": true}}
	fn := &graph.Node{ID: "app/Test.java::Test", Kind: graph.KindFunction, Name: "Test", FilePath: "app/Test.java", Language: "java",
		Meta: map[string]any{"scope_pkg": "app", "visibility": "public"}}

	for _, tc := range []struct {
		name     string
		file     *graph.Node
		edgeFile string
		typeName string
		cands    []*graph.Node
		want     []*graph.Node
		imported bool
	}{
		{"import beats same-package rival", kotlinFileNode("app/Use.kt", "app.other.Test"), "app/Use.kt", "Test", []*graph.Node{same, other}, []*graph.Node{other}, true},
		{"own real type wins over the import", kotlinFileNode("app/Use.kt", "app.other.Test"), "app/Use.kt", "Test", []*graph.Node{other, own, same}, []*graph.Node{own}, true},
		{"annotation node does not hijack the own file", kotlinFileNode("app/Use.kt", "app.other.Test"), "app/Use.kt", "Test", []*graph.Node{anno, other, same}, []*graph.Node{other}, true},
		{"annotation node is not a match when the type is gone", kotlinFileNode("app/Use.kt", "app.other.Test"), "app/Use.kt", "Test", []*graph.Node{anno, same}, nil, true},
		{"a name the file does not import keeps ranking", kotlinFileNode("app/Use.kt", "app.other.Test"), "app/Use.kt", "Else", []*graph.Node{same}, nil, false},
		{"file without import metadata keeps ranking", kotlinFileNode("app/Use.kt"), "app/Use.kt", "Test", []*graph.Node{same, other}, nil, false},
		{"import outside the repository stays open", kotlinFileNode("app/Lib.kt", "org.junit.Test"), "app/Lib.kt", "Test", []*graph.Node{same, other}, nil, true},
		{"nested Java type through its owner, no receiver", kotlinFileNode("app/Nested.kt", "app.Outer.Test"), "app/Nested.kt", "Test", []*graph.Node{same, nested}, []*graph.Node{nested}, true},
		{"nested Java type in another directory beats the rival", kotlinFileNode("app/Model.kt", "app.model.Outer.Test"), "app/Model.kt", "Test", []*graph.Node{same, modelNested}, []*graph.Node{modelNested}, true},
		{"nested Kotlin type through its owner", kotlinFileNode("app/Model.kt", "app.model.Outer.Test"), "app/Model.kt", "Test", []*graph.Node{same, ktNested}, []*graph.Node{ktNested}, true},
		{"function candidate never matches a type import", kotlinFileNode("app/Use.kt", "app.other.Test"), "app/Use.kt", "Test", []*graph.Node{fn}, nil, true},
		// Known limitation: a capitalized function import is indistinguishable
		// from a type import, so a same-named type use stays open rather than
		// binding a rival the import does not name.
		{"capitalized function import keeps a rival type use open", kotlinFileNode("app/Use.kt", "app.util.Test"), "app/Use.kt", "Test", []*graph.Node{fnUtil, same}, nil, true},
		// Known limitations of the owner-file-name heuristic: it matches one
		// owner level only, and Kotlin stamps no file_scope_type, so a
		// top-level Kotlin class in a file named after the owner also matches.
		{"deep nesting through two owners is not matched", kotlinFileNode("app/Nested.kt", "app.Outer.Inner.Test"), "app/Nested.kt", "Test", []*graph.Node{same, nested}, nil, true},
		{"top-level Kotlin class in the owner-named file matches", kotlinFileNode("app/Use.kt", "app.Outer.Test"), "app/Use.kt", "Test", []*graph.Node{same, ktTopInOwnerFile}, []*graph.Node{ktTopInOwnerFile}, true},
		{"kts script is narrowed too", kotlinFileNode("app/Script.kts", "app.other.Test"), "app/Script.kts", "Test", []*graph.Node{same, other}, []*graph.Node{other}, true},
		{"files of other languages are untouched", kotlinFileNode("app/Use.kt", "app.other.Test"), "app/Use.java", "Test", []*graph.Node{same, other}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			g.AddNode(tc.file)
			r := New(g)
			got, imported := r.kotlinNarrowByImport(&graph.Edge{FilePath: tc.edgeFile}, tc.typeName, tc.cands)
			require.Equal(t, tc.imported, imported)
			require.Equal(t, tc.want, got)
		})
	}

	// A unique top-level Java class sitting in a file named after the imported
	// owner is not the nested type the import names.
	t.Run("top-level Java class in the owner's file is not nested", func(t *testing.T) {
		g := graph.New()
		g.AddNode(kotlinFileNode("app/Use.kt", "app.Outer.Test"))
		topLevel := kotlinTypeNode("app/Outer.java::Test", "app/Outer.java", "Test", "java", "app", true)
		got, imported := New(g).kotlinNarrowByImport(&graph.Edge{FilePath: "app/Use.kt"}, "Test", []*graph.Node{topLevel})
		require.True(t, imported)
		require.Nil(t, got)
	})
}

// The two resolver call sites bind an imported type, and leave the link open
// (never a rival, function or parent) when the import matches nothing.
func TestKotlinImportResolutionCallSites(t *testing.T) {
	build := func(withImported bool) (*graph.Graph, *graph.Node) {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "repo/app/Use.kt", Kind: graph.KindFile, Name: "Use.kt", FilePath: "repo/app/Use.kt", Language: "kotlin", RepoPrefix: "repo",
			Meta: map[string]any{"kotlin_imports": []string{"app.other.Test"}}})
		g.AddNode(&graph.Node{ID: "repo/app/Use.kt::use", Kind: graph.KindFunction, Name: "use", FilePath: "repo/app/Use.kt", Language: "kotlin", RepoPrefix: "repo"})
		rival := kotlinTypeNode("repo/app/Test.java::Test", "repo/app/Test.java", "Test", "java", "app", true)
		rival.RepoPrefix = "repo"
		g.AddNode(rival)
		if withImported {
			imported := kotlinTypeNode("repo/app/other/Test.java::Test", "repo/app/other/Test.java", "Test", "java", "app.other", true)
			imported.RepoPrefix = "repo"
			g.AddNode(imported)
		}
		return g, rival
	}
	for _, kind := range []graph.EdgeKind{graph.EdgeTypedAs, graph.EdgeInstantiates} {
		t.Run(string(kind)+" binds the imported type", func(t *testing.T) {
			g, _ := build(true)
			e := &graph.Edge{From: "repo/app/Use.kt::use", To: graph.UnresolvedMarker + "Test", Kind: kind, FilePath: "repo/app/Use.kt", Line: 5}
			stats := &ResolveStats{}
			if kind == graph.EdgeTypedAs {
				New(g).resolveTypeRef(e, "Test", stats)
			} else {
				New(g).resolveTypeOrFunc(e, "Test", stats)
			}
			require.Equal(t, "repo/app/other/Test.java::Test", e.To)
			require.Equal(t, 1, stats.Resolved)
		})
		t.Run(string(kind)+" stays open when the imported type is absent", func(t *testing.T) {
			g, _ := build(false)
			e := &graph.Edge{From: "repo/app/Use.kt::use", To: graph.UnresolvedMarker + "Test", Kind: kind, FilePath: "repo/app/Use.kt", Line: 5}
			stats := &ResolveStats{}
			if kind == graph.EdgeTypedAs {
				New(g).resolveTypeRef(e, "Test", stats)
			} else {
				New(g).resolveTypeOrFunc(e, "Test", stats)
			}
			require.Equal(t, graph.UnresolvedMarker+"Test", e.To)
			require.Equal(t, 1, stats.Unresolved)
		})
	}

	// A capitalized function of the name must not steal an unresolved type
	// import through resolveTypeOrFunc's function fallback.
	t.Run("function fallback does not bind an unmatched import", func(t *testing.T) {
		g, _ := build(false)
		g.AddNode(&graph.Node{ID: "repo/app/Util.java::Test", Kind: graph.KindFunction, Name: "Test", FilePath: "repo/app/Util.java", Language: "java", RepoPrefix: "repo",
			Meta: map[string]any{"scope_pkg": "app", "visibility": "public"}})
		e := &graph.Edge{From: "repo/app/Use.kt::use", To: graph.UnresolvedMarker + "Test", Kind: graph.EdgeInstantiates, FilePath: "repo/app/Use.kt", Line: 5}
		stats := &ResolveStats{}
		New(g).resolveTypeOrFunc(e, "Test", stats)
		require.Equal(t, graph.UnresolvedMarker+"Test", e.To)
		require.Equal(t, 1, stats.Unresolved)
	})
}

// Deleting the imported type opens the link instead of moving it to the rival,
// and restoring the type binds it again — a fresh resolver each step mirrors a
// save followed by a re-index.
func TestKotlinImportDeleteRestoreRebinds(t *testing.T) {
	fileNode := &graph.Node{ID: "repo/app/Use.kt", Kind: graph.KindFile, Name: "Use.kt", FilePath: "repo/app/Use.kt", Language: "kotlin", RepoPrefix: "repo",
		Meta: map[string]any{"kotlin_imports": []string{"app.other.Test"}}}
	rival := kotlinTypeNode("repo/app/Test.java::Test", "repo/app/Test.java", "Test", "java", "app", true)
	rival.RepoPrefix = "repo"
	imported := kotlinTypeNode("repo/app/other/Test.java::Test", "repo/app/other/Test.java", "Test", "java", "app.other", true)
	imported.RepoPrefix = "repo"
	useNode := &graph.Node{ID: "repo/app/Use.kt::use", Kind: graph.KindFunction, Name: "use", FilePath: "repo/app/Use.kt", Language: "kotlin", RepoPrefix: "repo"}

	resolve := func(g *graph.Graph) string {
		e := &graph.Edge{From: "repo/app/Use.kt::use", To: graph.UnresolvedMarker + "Test", Kind: graph.EdgeTypedAs, FilePath: "repo/app/Use.kt", Line: 5}
		New(g).resolveTypeRef(e, "Test", &ResolveStats{})
		return e.To
	}

	g := graph.New()
	g.AddNode(fileNode)
	g.AddNode(useNode)
	g.AddNode(rival)
	g.AddNode(imported)
	require.Equal(t, "repo/app/other/Test.java::Test", resolve(g))

	// The imported file is deleted: only the rival remains.
	gDeleted := graph.New()
	gDeleted.AddNode(fileNode)
	gDeleted.AddNode(useNode)
	gDeleted.AddNode(rival)
	require.Equal(t, graph.UnresolvedMarker+"Test", resolve(gDeleted))

	// The imported file is restored: the open link binds it again.
	gRestored := graph.New()
	gRestored.AddNode(fileNode)
	gRestored.AddNode(useNode)
	gRestored.AddNode(rival)
	gRestored.AddNode(imported)
	require.Equal(t, "repo/app/other/Test.java::Test", resolve(gRestored))
}

// Through the real edge dispatcher: type uses bind the imported type while the
// annotation edge keeps its shared synthetic annotation node.
func TestKotlinImportAnnotationEdgePreserved(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "repo/app/Use.kt", Kind: graph.KindFile, Name: "Use.kt", FilePath: "repo/app/Use.kt", Language: "kotlin", RepoPrefix: "repo",
		Meta: map[string]any{"kotlin_imports": []string{"app.other.Test"}}})
	g.AddNode(&graph.Node{ID: "repo/app/Use.kt::use", Kind: graph.KindFunction, Name: "use", FilePath: "repo/app/Use.kt", Language: "kotlin", RepoPrefix: "repo"})
	imported := kotlinTypeNode("repo/app/other/Test.java::Test", "repo/app/other/Test.java", "Test", "java", "app.other", true)
	imported.RepoPrefix = "repo"
	g.AddNode(imported)
	rival := kotlinTypeNode("repo/app/Test.java::Test", "repo/app/Test.java", "Test", "java", "app", true)
	rival.RepoPrefix = "repo"
	g.AddNode(rival)
	g.AddNode(&graph.Node{ID: "annotation::kotlin::Test", Kind: graph.KindType, Name: "Test", FilePath: "repo/app/Use.kt", Language: "kotlin", RepoPrefix: "repo",
		Meta: map[string]any{"kind": "annotation", "synthetic": true}})

	typed := &graph.Edge{From: "repo/app/Use.kt::use", To: graph.UnresolvedMarker + "Test", Kind: graph.EdgeTypedAs, FilePath: "repo/app/Use.kt", Line: 5}
	inst := &graph.Edge{From: "repo/app/Use.kt::use", To: graph.UnresolvedMarker + "Test", Kind: graph.EdgeInstantiates, FilePath: "repo/app/Use.kt", Line: 6}
	annot := &graph.Edge{From: "repo/app/Use.kt::use", To: "annotation::kotlin::Test", Kind: graph.EdgeAnnotated, FilePath: "repo/app/Use.kt", Line: 4, Origin: graph.OriginASTResolved}
	g.AddEdge(typed)
	g.AddEdge(inst)
	g.AddEdge(annot)

	New(g).ResolveAll()

	byLine := map[int]*graph.Edge{}
	for _, e := range g.GetOutEdges("repo/app/Use.kt::use") {
		byLine[e.Line] = e
	}
	require.Equal(t, "repo/app/other/Test.java::Test", byLine[5].To, "typed_as binds the imported type")
	require.Equal(t, "repo/app/other/Test.java::Test", byLine[6].To, "instantiates binds the imported type")
	require.Equal(t, "annotation::kotlin::Test", byLine[4].To, "the annotation edge keeps its shared annotation node")
}
