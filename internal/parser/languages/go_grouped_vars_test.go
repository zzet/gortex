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

// Given a function that declares a single local with var (with and without a
// value), when the Go extractor runs, then neither local is a package-level
// variable node: each is the function's own local node, and a package var of
// the same name elsewhere in the file keeps its node.
func TestGoFunctionLocalVarIsNoPackageVar(t *testing.T) {
	fix := runGoExtract(t, `package foo

var shared int

func F() int {
	var x int
	var y = 2
	var shared string
	_ = shared
	return x + y
}
`)
	for _, name := range []string{"x", "y"} {
		assert.Nil(t, fix.nodesByID["pkg/foo.go::"+name], "function-local var %s is no package var", name)
	}
	assert.NotNil(t, fix.nodesByID["pkg/foo.go::F#local:x@+2"])
	assert.NotNil(t, fix.nodesByID["pkg/foo.go::F#local:y@+3"])
	pkgShared := fix.nodesByID["pkg/foo.go::shared"]
	require.NotNil(t, pkgShared)
	assert.Equal(t, 3, pkgShared.StartLine, "the local shared must not overwrite the package var")
	var defines int
	for _, e := range fix.edgesByKind[graph.EdgeDefines] {
		if e.To == "pkg/foo.go::shared" {
			defines++
		}
	}
	assert.Equal(t, 1, defines, "one defines edge for the package var shared")
}
