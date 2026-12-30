package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestTclExtractor_Procs(t *testing.T) {
	src := []byte(`package require Tcl 8.6
source utils.tcl

namespace eval ::math {
    proc add {a b} {
        return [expr {$a + $b}]
    }
    proc ::math::mul {a b} {
        return [expr {$a * $b}]
    }
}
`)
	e := NewTclExtractor()
	require.Equal(t, "tcl", e.Language())

	res, err := e.Extract("m.tcl", src)
	require.NoError(t, err)

	var gotNS, gotAdd, gotMul bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "::math":
			gotNS = true
		case "add":
			gotAdd = true
		case "::math::mul":
			gotMul = true
		}
	}
	var gotPkg, gotSource bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::Tcl" {
			gotPkg = true
		}
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::utils.tcl" {
			gotSource = true
		}
	}
	assert.True(t, gotNS)
	assert.True(t, gotAdd)
	assert.True(t, gotMul)
	assert.True(t, gotPkg)
	assert.True(t, gotSource)
}

func TestTclExtractor_EmptyInput(t *testing.T) {
	res, err := NewTclExtractor().Extract("e.tcl", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestTclExtractor_StartLineAfterBlankLines(t *testing.T) {
	src := []byte(`package require Tcl

source utils.tcl

proc first {} {
}


namespace eval app {

    proc second {} {
    }
}
`)
	res, err := NewTclExtractor().Extract("m.tcl", src)
	require.NoError(t, err)

	start := map[string]int{}
	for _, n := range res.Nodes {
		if n.Kind != graph.KindFile {
			start[n.Name] = n.StartLine
		}
	}
	assert.Equal(t, map[string]int{"first": 5, "app": 9, "second": 11}, start)
	for _, e := range res.Edges {
		if e.To == "unresolved::import::utils.tcl" {
			assert.Equal(t, 3, e.Line)
		}
	}
}
