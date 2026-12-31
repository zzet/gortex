package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestResolveGoDeclarationTypesAndAliases(t *testing.T) {
	g := graph.New()
	files := map[string]string{
		"ty/ty.go": `package ty

type OnlyAliased int
type Pointer int
type Slice int
`,
		"app/app.go": `package app

import "ty"

type FieldAlias = ty.OnlyAliased
type Local = LocalType
type LocalType int

type Holder struct {
	P *ty.Pointer
	S []LocalType
}

var X []ty.Slice
`,
	}
	for path, src := range files {
		result, err := languages.NewGoExtractor().Extract(path, []byte(src))
		require.NoError(t, err)
		for _, n := range result.Nodes {
			g.AddNode(n)
		}
		for _, e := range result.Edges {
			g.AddEdge(e)
		}
	}
	New(g).ResolveAll()

	has := func(from, to string, kind graph.EdgeKind) bool {
		for _, e := range g.GetOutEdges(from) {
			if e.To == to && e.Kind == kind {
				return true
			}
		}
		return false
	}
	assert.True(t, has("app/app.go::FieldAlias", "ty/ty.go::OnlyAliased", graph.EdgeAliases))
	assert.True(t, has("app/app.go::Local", "app/app.go::LocalType", graph.EdgeAliases))
	assert.True(t, has("app/app.go", "ty/ty.go::Pointer", graph.EdgeReferences))
	assert.True(t, has("app/app.go", "app/app.go::LocalType", graph.EdgeReferences))
	assert.True(t, has("app/app.go", "ty/ty.go::Slice", graph.EdgeReferences))
}
