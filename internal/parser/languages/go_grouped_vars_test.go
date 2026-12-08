package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

const groupedVarsSource = `package foo

var (
	a = 1
	b, c int
)

var d int

func F() {
	var (
		gx int
	)
	_ = gx
}
`

// Given a package-level var ( ... ) block with one single-name and one
// two-name spec, an ungrouped package var, and a function with its own
// var ( ... ) block, when the Go extractor runs, then each grouped package
// var is a KindVariable node <file>::<name> on its spec's line, defined by
// the file on that line; the ungrouped var keeps its node; and the
// function's grouped var gets no file-scope node, only its local.
func TestGoGroupedPackageVarsAreVariableNodes(t *testing.T) {
	fix := runGoExtract(t, groupedVarsSource)
	for name, line := range map[string]int{"a": 4, "b": 5, "c": 5, "d": 8} {
		id := "pkg/foo.go::" + name
		n := fix.nodesByID[id]
		require.NotNil(t, n, id)
		assert.Equal(t, graph.KindVariable, n.Kind, id)
		assert.Equal(t, line, n.StartLine, id)
		assert.Equal(t, line, n.EndLine, id)
		var defines []int
		for _, e := range fix.edgesByKind[graph.EdgeDefines] {
			if e.To == id {
				defines = append(defines, e.Line)
			}
		}
		assert.Equal(t, []int{line}, defines, "defines edges into %s", id)
	}
	assert.Nil(t, fix.nodesByID["pkg/foo.go::gx"], "a function's var block is no package var")
	assert.NotNil(t, fix.nodesByID["pkg/foo.go::F#local:gx@+3"])
}
