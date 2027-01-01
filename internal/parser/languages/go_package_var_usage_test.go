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
