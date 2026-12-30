package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// The single import of a name decides which same-named type a Kotlin type use means.
func TestKotlinNarrowByImport(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "app/Use.kt", Kind: graph.KindFile, Name: "Use.kt", FilePath: "app/Use.kt", Language: "kotlin",
		Meta: map[string]any{"kotlin_imports": []string{"app.other.Test"}}})
	g.AddNode(&graph.Node{ID: "app/Lib.kt", Kind: graph.KindFile, Name: "Lib.kt", FilePath: "app/Lib.kt", Language: "kotlin",
		Meta: map[string]any{"kotlin_imports": []string{"org.junit.Test"}}})
	g.AddNode(&graph.Node{ID: "app/Nested.kt", Kind: graph.KindFile, Name: "Nested.kt", FilePath: "app/Nested.kt", Language: "kotlin",
		Meta: map[string]any{"kotlin_imports": []string{"app.Outer.Test"}}})
	own := &graph.Node{ID: "app/Use.kt::Test", Kind: graph.KindType, Name: "Test", FilePath: "app/Use.kt", Language: "kotlin", Meta: map[string]any{"scope_pkg": "app"}}
	other := &graph.Node{ID: "app/other/Test.java::Test", Kind: graph.KindType, Name: "Test", FilePath: "app/other/Test.java", Language: "java", Meta: map[string]any{"scope_pkg": "app.other"}}
	same := &graph.Node{ID: "app/Test.java::Test", Kind: graph.KindType, Name: "Test", FilePath: "app/Test.java", Language: "java", Meta: map[string]any{"scope_pkg": "app"}}
	nested := &graph.Node{ID: "app/Outer.java::Test", Kind: graph.KindType, Name: "Test", FilePath: "app/Outer.java", Language: "java", Meta: map[string]any{"scope_pkg": "app", "receiver": "Outer"}}
	r := New(g)
	e := &graph.Edge{From: "app/Use.kt::use", FilePath: "app/Use.kt"}
	require.Equal(t, []*graph.Node{other}, r.kotlinNarrowByImport(e, "Test", []*graph.Node{same, other}))
	// A type of the file itself hides the import.
	require.Equal(t, []*graph.Node{own}, r.kotlinNarrowByImport(e, "Test", []*graph.Node{other, own, same}))
	// A name the file does not import keeps every candidate.
	require.Nil(t, r.kotlinNarrowByImport(e, "Else", []*graph.Node{same}))
	// An import of a type outside the repository narrows nothing.
	require.Nil(t, r.kotlinNarrowByImport(&graph.Edge{FilePath: "app/Lib.kt"}, "Test", []*graph.Node{same, other}))
	// A nested type imported through its owner matches.
	require.Equal(t, []*graph.Node{nested}, r.kotlinNarrowByImport(&graph.Edge{FilePath: "app/Nested.kt"}, "Test", []*graph.Node{same, nested}))
	// Files of other languages are untouched.
	require.Nil(t, r.kotlinNarrowByImport(&graph.Edge{FilePath: "app/Use.java"}, "Test", []*graph.Node{same, other}))
}
