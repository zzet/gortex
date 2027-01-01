package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/graph"
)

const packageVarUsageSource = `package fn

func valueSingle() int { return 1 }

var a = valueSingle

var (
	groupedVal = valueGrouped
)

func valueGrouped() int { return 1 }

func callPlain() int { return 1 }

var e = callPlain()

func callInMap() int { return 1 }

var f = map[string]int{"x": callInMap()}

func sliceValue() int { return 1 }

var s = []func() int{sliceValue}

func mapValue() int { return 1 }

var m = map[string]func() int{"x": mapValue}

type hooks struct{ start func() int }

func unkeyed() int { return 1 }

var u = hooks{unkeyed}

func keyed() int { return 1 }

var k = hooks{start: keyed}

func argument() int { return 1 }

func apply(fn func() int) int { return fn() }

var p = apply(argument)

func unused() int { return 1 }

func Run() int { return a() + groupedVal() + e + f["x"] }
`

func edgeTo(edges []*graph.Edge, name string) bool {
	target := "unresolved::" + name
	for _, e := range edges {
		if e.To == target {
			return true
		}
	}
	return false
}

func TestGoPackageVarInitializerUsage(t *testing.T) {
	fix := runGoExtract(t, packageVarUsageSource)

	calls := fix.edgesByKind[graph.EdgeCalls]
	reads := fix.edgesByKind[graph.EdgeReads]

	assert.True(t, edgeTo(calls, "callPlain"), "var e = callPlain()")
	assert.True(t, edgeTo(calls, "callInMap"), "map value callInMap()")
	assert.True(t, edgeTo(calls, "apply"), "var p = apply(argument)")
	assert.True(t, edgeTo(reads, "valueSingle"), "var a = valueSingle")
	assert.True(t, edgeTo(reads, "valueGrouped"), "grouped var initializer")
	assert.True(t, edgeTo(reads, "sliceValue"), "[]func() int{sliceValue}")
	assert.True(t, edgeTo(reads, "mapValue"), "map func value")
	assert.True(t, edgeTo(reads, "unkeyed"), "hooks{unkeyed}")
	assert.True(t, edgeTo(reads, "keyed"), "hooks{start: keyed}")
	assert.True(t, edgeTo(reads, "argument"), "apply(argument)")
	assert.False(t, edgeTo(calls, "unused") || edgeTo(reads, "unused"), "unused stays unused")

	for _, name := range []string{"callPlain", "callInMap", "apply", "valueSingle", "valueGrouped", "sliceValue", "mapValue", "unkeyed"} {
		var from string
		for _, edges := range [][]*graph.Edge{calls, reads} {
			for _, e := range edges {
				if e.To == "unresolved::"+name {
					from = e.From
				}
			}
		}
		assert.Equal(t, "pkg/foo.go", from, "%s is attributed to the file", name)
	}
}

// A function declared on the same line as a package-level initializer covers
// that line, so a line range attributes the initializer to the function. The
// initializer's own syntax span does not.
func TestGoPackageVarSameLineDeclarationOrder(t *testing.T) {
	const src = `package fn

func target() int { return 1 }

var x = target(); func anotherFunction() {}
var y = target()

func firstDeclaration() {}; var z = target()
`
	fix := runGoExtract(t, src)
	file := "pkg/foo.go"

	fromOf := func(kind graph.EdgeKind, name string, line int) []string {
		t.Helper()
		var from []string
		for _, e := range fix.edgesByKind[kind] {
			if e.To == "unresolved::"+name && e.Line == line {
				from = append(from, e.From)
			}
		}
		return from
	}

	assert.Equal(t, []string{file}, fromOf(graph.EdgeCalls, "target", 5),
		"var before the function on the same line belongs to the file")
	assert.Equal(t, []string{file}, fromOf(graph.EdgeCalls, "target", 6),
		"an initializer on its own line belongs to the file")
	assert.Equal(t, []string{file}, fromOf(graph.EdgeCalls, "target", 8),
		"var after the function on the same line belongs to the file")
	assert.NotContains(t, fromOf(graph.EdgeCalls, "target", 5), file+"::anotherFunction")
	assert.NotContains(t, fromOf(graph.EdgeCalls, "target", 8), file+"::firstDeclaration")

	const values = `package fn

func value() int { return 1 }

var held = value; func later() {}
func earlier() {}; var also = value
`
	held := runGoExtract(t, values)
	var owners []string
	for _, e := range held.edgesByKind[graph.EdgeReads] {
		if e.To == "unresolved::value" {
			owners = append(owners, e.From)
		}
	}
	assert.Equal(t, []string{file, file}, owners,
		"both declaration orders attribute the function value to the file")
	for _, n := range held.nodesByKind[graph.KindFunction] {
		assert.NotContains(t, n.Meta, "go_decl_start_byte")
		assert.NotContains(t, n.Meta, "go_decl_end_byte")
	}
}
