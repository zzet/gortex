package graph

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestArgPositions(t *testing.T) {
	assert.Empty(t, ArgPositions(nil))
	assert.Empty(t, ArgPositions(&Edge{}))
	for _, stored := range []any{2, int64(2), float64(2)} {
		assert.Equal(t, []int{2}, ArgPositions(&Edge{Meta: map[string]any{MetaArgPosition: stored}}))
	}

	e := &Edge{Meta: map[string]any{MetaArgPosition: 2}}
	AddArgPosition(e, 2)
	assert.Equal(t, map[string]any{MetaArgPosition: 2}, e.Meta, "the same position again changes nothing")
	AddArgPosition(e, 0)
	AddArgPosition(e, 10)
	assert.Equal(t, []int{0, 2, 10}, ArgPositions(e))
	assert.Equal(t, 0, e.Meta[MetaArgPosition], "the first position stands for the list")
}
