package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestGoExtractor_DeclarationTypeReferences(t *testing.T) {
	src := []byte(`package main

import (
	"example.com/project/ty"
	alias "example.com/project/other"
)

type Holder struct {
	A bareType
	B *pointerType
	C []sliceType
	D [3]**nestedType
	E ty.Qualified
	F *ty.QualifiedPointer
	G []alias.QualifiedSlice
	H *ty.Generic[elementType]
	I []string
	J map[string]mapValue
}

var (
	x *pointerVar
	y []sliceVar
	z ty.QualifiedVar
	w plainVar
)

type FieldAlias = ty.OnlyAliased
type LocalAlias = bareType
`)
	result, err := NewGoExtractor().Extract("main.go", src)
	require.NoError(t, err)

	counts := map[string]int{}
	for _, e := range result.Edges {
		if e.Kind == graph.EdgeReferences {
			counts[e.To]++
		}
	}
	for _, target := range []string{
		"unresolved::bareType",
		"unresolved::pointerType",
		"unresolved::sliceType",
		"unresolved::nestedType",
		"unresolved::extern::example.com/project/ty::Qualified",
		"unresolved::extern::example.com/project/ty::QualifiedPointer",
		"unresolved::extern::example.com/project/other::QualifiedSlice",
		"unresolved::extern::example.com/project/ty::Generic",
		"unresolved::elementType",
		"unresolved::mapValue",
		"unresolved::pointerVar",
		"unresolved::sliceVar",
		"unresolved::extern::example.com/project/ty::QualifiedVar",
		"unresolved::plainVar",
	} {
		assert.Equal(t, 1, counts[target], target)
	}

	var aliases []string
	for _, e := range result.Edges {
		if e.Kind == graph.EdgeAliases {
			aliases = append(aliases, e.To)
		}
	}
	assert.ElementsMatch(t, []string{
		"unresolved::extern::example.com/project/ty::OnlyAliased",
		"unresolved::bareType",
	}, aliases)
}
