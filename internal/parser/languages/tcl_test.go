package languages

import (
	"strings"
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

func TestTclExtractor_PackageRequireExact(t *testing.T) {
	src := []byte(`package require -exact Tk 8.6
  package require   -exact   msgcat::mc 1.6; puts hi
package require -exact http 2.9` + "\r\n" + `package require Tcl 8.6
package require -exact $name 1.0
package require -exact
`)
	res, err := NewTclExtractor().Extract("p.tcl", src)
	require.NoError(t, err)

	var got []string
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports {
			got = append(got, strings.TrimPrefix(ed.To, "unresolved::import::"))
		}
	}
	assert.Equal(t, []string{"Tk", "msgcat::mc", "http", "Tcl"}, got)
}

func TestTclExtractor_SourceTargets(t *testing.T) {
	src := []byte(`source utils.tcl
source plain.tcl; # trailing comment
source   spaced.tcl ;puts hi
  source -encoding utf-8 enc.tcl
source "quoted file.tcl"
source {braced.tcl}
source [file join $dir computed.tcl]
source $path
source $dir/lib.tcl
source -rsrc resource
source {nested{brace}.tcl}
source [lindex $argv 0] ; # load it
source \
source {
set s "source in.string"
# source in.comment
puts "x"; source after.semicolon
source -encoding
source crlf.tcl` + "\r\n" + `source `)
	res, err := NewTclExtractor().Extract("s.tcl", src)
	require.NoError(t, err)

	var got []string
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports {
			got = append(got, strings.TrimPrefix(ed.To, "unresolved::import::"))
		}
	}
	assert.Equal(t, []string{
		"utils.tcl", "plain.tcl", "spaced.tcl", "enc.tcl", "quoted file.tcl", "braced.tcl",
		"crlf.tcl",
	}, got)
}
