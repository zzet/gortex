package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A type that the file declares hides the import, so no type of another file is left.
func TestJavaKeepImportedTypeOfTheFile(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "app/Use.java", Kind: graph.KindFile, Name: "Use.java", FilePath: "app/Use.java", Language: "java",
		Meta: map[string]any{"java_imports": []string{"app.other.Test"}}})
	own := &graph.Node{ID: "app/Use.java::Test", Kind: graph.KindType, Name: "Test", FilePath: "app/Use.java", Language: "java", Meta: map[string]any{"scope_pkg": "app"}}
	other := &graph.Node{ID: "app/other/Test.java::Test", Kind: graph.KindType, Name: "Test", FilePath: "app/other/Test.java", Language: "java", Meta: map[string]any{"scope_pkg": "app.other"}}
	same := &graph.Node{ID: "app/Test.java::Test", Kind: graph.KindType, Name: "Test", FilePath: "app/Test.java", Language: "java", Meta: map[string]any{"scope_pkg": "app"}}
	r := New(g)
	e := &graph.Edge{From: "app/Use.java::Use.make", FilePath: "app/Use.java"}
	require.Equal(t, []*graph.Node{own}, r.javaKeepImportedType(e, "Test", []*graph.Node{other, own, same}))
	require.Equal(t, []*graph.Node{other}, r.javaKeepImportedType(e, "Test", []*graph.Node{other, same}))
	require.Equal(t, []*graph.Node{same}, r.javaKeepImportedType(e, "Else", []*graph.Node{same}))
}
