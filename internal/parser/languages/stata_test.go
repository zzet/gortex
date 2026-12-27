package languages

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestStataExtractor_Basics(t *testing.T) {
	src := []byte(`use "data/sample.dta"
include "helpers.do"

local n 10
global PATH "/tmp"

program define mysum
    display "summing"
end
`)
	e := NewStataExtractor()
	require.Equal(t, "stata", e.Language())

	res, err := e.Extract("analysis.do", src)
	require.NoError(t, err)

	var gotProg, gotLocal, gotGlobal bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "mysum":
			gotProg = n.Kind == graph.KindFunction
		case "n":
			gotLocal = n.Kind == graph.KindVariable
		case "PATH":
			gotGlobal = n.Kind == graph.KindVariable
		}
	}
	var gotUse, gotInclude bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::data/sample.dta" {
			gotUse = true
		}
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::helpers.do" {
			gotInclude = true
		}
	}
	assert.True(t, gotProg)
	assert.True(t, gotLocal)
	assert.True(t, gotGlobal)
	assert.True(t, gotUse)
	assert.True(t, gotInclude)
}

func TestStataExtractor_EmptyInput(t *testing.T) {
	res, err := NewStataExtractor().Extract("e.do", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

// stataOutline returns "kind name start-end" for each definition and
// "caller calls callee @line" or "imports file @line" for each edge.
func stataOutline(t *testing.T, src string) (defs, edges []string) {
	t.Helper()
	res, err := NewStataExtractor().Extract("a.do", []byte(src))
	require.NoError(t, err)
	for _, n := range res.Nodes[1:] {
		defs = append(defs, fmt.Sprintf("%s %s %d-%d", n.Kind, n.Name, n.StartLine, n.EndLine))
	}
	for _, e := range res.Edges {
		switch e.Kind {
		case graph.EdgeCalls:
			edges = append(edges, fmt.Sprintf("%s calls %s @%d", strings.TrimPrefix(e.From, "a.do::"), strings.TrimPrefix(e.To, "unresolved::"), e.Line))
		case graph.EdgeImports:
			edges = append(edges, fmt.Sprintf("imports %s @%d", strings.TrimPrefix(e.To, "unresolved::import::"), e.Line))
		}
	}
	return defs, edges
}

func TestStataExtractor_ADroppedAndDefinedProgramIsAFunction(t *testing.T) {
	defs, _ := stataOutline(t, `capture program drop mysum
program define mysum
    display "summing"
end
cap prog drop load_data
prog def load_data, rclass
end

pr drop _all
qui pr main
end
program drop old
cap noi program drop gone
program list mysum
program dir
capture program version
end
`)
	assert.Equal(t, []string{
		"function mysum 2-4", "function load_data 6-7", "function main 10-11", "function version 16-17",
		"variable old 12-12", "variable gone 13-13",
	}, defs)
}

func TestStataExtractor_Files(t *testing.T) {
	_, edges := stataOutline(t, `use "raw data/sample 1.dta", clear
qui use panel, clear
use id year using "$data/directors", clear
use if year > 2000 using firms
use `+"`\"quoted.dta\"'"+`, clear
use "`+"`path'"+`/x.dta"
use `+"`tmp'"+`, clear
do "my scripts/run.do" 2020
run setup
cap do clean.do
* do old.do
/* use old.dta
use older.dta */
// include old.do
`)
	assert.Equal(t, []string{
		"imports raw data/sample 1.dta @1", "imports panel @2", "imports $data/directors @3", "imports firms @4",
		"imports quoted.dta @5", "imports my scripts/run.do @8", "imports setup @9", "imports clean.do @10",
	}, edges)
}

func TestStataExtractor_CallsOfProgramsInTheFile(t *testing.T) {
	defs, edges := stataOutline(t, `program define main
    load_data, year(2020) ///
        report
    if _rc == 0 {
        cap noi report, all
    }
    else report
    bysort id: report
    regress y x // report
    * report
    display "/* report"
    report /*
        */ load_data
    gen load_data = 1 /* a comment /* in a comment */
    report */
    main
end
program load_data
    report(1)
end
program report
end
main
`)
	assert.Equal(t, []string{"function main 1-17", "function load_data 18-20", "function report 21-22"}, defs)
	assert.Equal(t, []string{
		"main calls load_data @2", "main calls report @5", "main calls report @7", "main calls report @8",
		"main calls report @12",
	}, edges)
}

func TestStataExtractor_EndOfAProgram(t *testing.T) {
	defs, edges := stataOutline(t, `program define main
    syntax varlist, ///
        end(string)
    /* the block below would
    end the program */
    /*
    end
    */
    report
    end_of_file
end // main
report
program report
end;
program with_mata
    mata:
    x = 1
    end
report
program open
`)
	assert.Equal(t, []string{
		"function main 1-11", "function report 13-14",
		// Stata itself ends a program at the first line with "end".
		"function with_mata 15-18", "function open 20-20",
	}, defs)
	assert.Equal(t, []string{"main calls report @9"}, edges)
}

func TestStataExtractor_CallsAfterAConditionOrAPrefix(t *testing.T) {
	_, edges := stataOutline(t, `program define main
    if _rc == 0 report
    if ("`+"`x'"+`" != "") report, all
    if "`+"`a b'"+`" == "report the" report
    else if !missing(year, 2) report "x"
    if inlist(x, 1) cap noi display 1
    if x == report display 1
    if x > 1 {
    svy: report
    svy, subpop(x): report
    qui xi: report y
    simulate b=r(b), reps(100): report
    mi estimate, dots: report
    version 14: report
    gettoken report rest: 0
}
end
program report
end
mata:
do {
    x++
} while (x < 3)
end
`)
	want := []string{}
	for _, line := range []int{2, 3, 4, 5, 9, 10, 11, 12, 13, 14} {
		want = append(want, fmt.Sprintf("main calls report @%d", line))
	}
	assert.Equal(t, want, edges)
}
