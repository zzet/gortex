package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func csharpAttributeTargets(t *testing.T, files map[string]string) []string {
	t.Helper()
	g := buildCSharpResolverGraph(t, files)
	New(g).ResolveAll()
	var targets []string
	for _, e := range g.AllEdges() {
		if e != nil && e.Kind == graph.EdgeReferences && e.Meta["ref_context"] == "attribute" {
			targets = append(targets, e.To)
		}
	}
	require.Len(t, targets, 1)
	return targets
}

func TestResolveCSharpAttributeSuffix(t *testing.T) {
	tests := []struct {
		name    string
		classes string
		usage   string
		want    string
	}{
		{"suffixed", "public class CheckedAttribute : System.Attribute {}", "Checked", "CheckedAttribute"},
		{"full", "public class CheckedAttribute : System.Attribute {}", "CheckedAttribute", "CheckedAttribute"},
		{"unsuffixed", "public class Checked : Attribute {}", "Checked", "Checked"},
		{"indirect", "public class Base : System.Attribute {}\npublic class Checked : Base {}", "Checked", "Checked"},
		{"ordinary beside attribute", "public class Checked {}\npublic class CheckedAttribute : Attribute {}", "Checked", "CheckedAttribute"},
		{"ordinary only", "public class Checked {}", "Checked", ""},
		{"qualified", "public class CheckedAttribute : System.Attribute {}", "App.Checked", "CheckedAttribute"},
		{"arguments", "public class CheckedAttribute : System.Attribute {}", "CheckedAttribute()", "CheckedAttribute"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gfiles := map[string]string{
				"app/CheckedAttribute.cs": "using System;\nnamespace App {\n" + tt.classes + "\n}",
				"app/Use.cs":              "namespace App {\nclass Use {\n [" + tt.usage + "]\n public void Run() {\n  Checked ordinary = null;\n }\n}\n}",
			}
			got := csharpAttributeTargets(t, gfiles)[0]
			if tt.want == "" {
				assert.True(t, graph.IsUnresolvedTarget(got), "got %s", got)
				return
			}
			assert.Equal(t, "app/CheckedAttribute.cs::"+tt.want, got)

			g := buildCSharpResolverGraph(t, gfiles)
			New(g).ResolveAll()
			for _, e := range g.AllEdges() {
				if e.Kind == graph.EdgeTypedAs && strings.HasPrefix(e.From, "app/Use.cs::") && tt.name == "ordinary beside attribute" {
					assert.Equal(t, "app/CheckedAttribute.cs::Checked", e.To)
				}
			}
		})
	}
}

func TestResolveCSharpAttributeSuffixIncremental(t *testing.T) {
	g := buildCSharpResolverGraph(t, map[string]string{
		"app/Use.cs": "class Use {\n [Checked]\n public void Run() {}\n}",
	})
	r := New(g)
	r.ResolveAll()

	added, err := languages.NewCSharpExtractor().Extract("app/CheckedAttribute.cs",
		[]byte("public class CheckedAttribute : System.Attribute {}"))
	require.NoError(t, err)
	for _, n := range added.Nodes {
		g.AddNode(n)
	}
	for _, e := range added.Edges {
		g.AddEdge(e)
	}
	r.ResolveIncomingForFile("app/CheckedAttribute.cs")

	found := false
	for _, e := range g.AllEdges() {
		if e.Kind == graph.EdgeReferences && e.Meta["ref_context"] == "attribute" {
			found = true
			assert.Equal(t, "app/CheckedAttribute.cs::CheckedAttribute", e.To)
		}
	}
	assert.True(t, found)
}
