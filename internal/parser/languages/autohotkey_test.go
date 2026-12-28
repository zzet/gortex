package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestAutoHotkeyExtractor_V2Script(t *testing.T) {
	src := []byte(`#Include MyLib.ahk

class Logger {
    Log(msg) {
        FileAppend(msg "` + "`n" + `", "log.txt")
    }
}

^!c::
    MsgBox("Hotkey pressed")
return

::btw::by the way

MyFunc(x, y) {
    result := Add(x, y)
    return result
}

Add(a, b) {
    return a + b
}
`)
	e := NewAutoHotkeyExtractor()
	require.Equal(t, "autohotkey", e.Language())

	res, err := e.Extract("script.ahk", src)
	require.NoError(t, err)

	types, funcs, imports := 0, 0, 0
	hotkey, hotstring := false, false
	for _, n := range res.Nodes {
		switch n.Kind {
		case graph.KindType:
			types++
		case graph.KindFunction:
			funcs++
			if n.Meta != nil {
				if n.Meta["ahk_kind"] == "hotkey" {
					hotkey = true
				}
				if n.Meta["ahk_kind"] == "hotstring" {
					hotstring = true
				}
			}
		}
	}
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports {
			imports++
		}
	}

	assert.GreaterOrEqual(t, types, 1, "Logger class")
	assert.GreaterOrEqual(t, funcs, 3, "Log + MyFunc + Add at minimum")
	assert.Equal(t, 1, imports)
	assert.True(t, hotkey, "hotkey ^!c:: should be detected")
	assert.True(t, hotstring, "hotstring ::btw:: should be detected")
}

func TestAutoHotkeyExtractor_CallEdges(t *testing.T) {
	src := []byte(`Greet(name) {
    MsgBox("hi " name)
}

Main() {
    Greet("Claude")
}
`)
	res, err := NewAutoHotkeyExtractor().Extract("s.ahk", src)
	require.NoError(t, err)

	calls := 0
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeCalls {
			calls++
		}
	}
	assert.GreaterOrEqual(t, calls, 2)
}

func TestAutoHotkeyExtractor_EmptyInput(t *testing.T) {
	res, err := NewAutoHotkeyExtractor().Extract("empty.ahk", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

// ahkSymbols returns the lines of each symbol, and each call with its caller.
func ahkSymbols(t *testing.T, src string) (symbols map[string][2]int, calls, imports []string) {
	t.Helper()
	res, err := NewAutoHotkeyExtractor().Extract("s.ahk", []byte(src))
	require.NoError(t, err)
	symbols = map[string][2]int{}
	for _, n := range res.Nodes[1:] {
		symbols[n.Name] = [2]int{n.StartLine, n.EndLine}
	}
	for _, e := range res.Edges {
		switch e.Kind {
		case graph.EdgeCalls:
			calls = append(calls, strings.TrimPrefix(e.From, "s.ahk::")+" -> "+strings.TrimPrefix(e.To, "unresolved::"))
		case graph.EdgeImports:
			imports = append(imports, strings.TrimPrefix(e.To, "unresolved::import::"))
		}
	}
	return symbols, calls, imports
}

func TestAutoHotkeyExtractor_FunctionForms(t *testing.T) {
	symbols, calls, _ := ahkSymbols(t, `Greet(name := "x (y) {", n := Max(1, 2), o := {}) {
    MsgBox(name)
}

Split(a
    , b)
{
    return Greet(a)
}
Square(x) => Multiply(x, x)
class Point
{
    static Make() {
        return Square(2)
    }
    Length() => Sqrt(this.x)
}
if (Ready()) {
    Run("a")
}
while (Ready())
{
}
Greet("top level")
SetTimer () => Greet("later"), -1
`)
	assert.Equal(t, map[string][2]int{
		"Greet": {1, 3}, "Split": {5, 9}, "Square": {10, 10}, "Point": {11, 17}, "Make": {13, 15}, "Length": {16, 16},
	}, symbols)
	assert.Equal(t, []string{
		"Greet -> Max", "Greet -> MsgBox", "Split -> Greet", "Square -> Multiply", "Make -> Square", "Length -> Sqrt",
	}, calls)
}

func TestAutoHotkeyExtractor_CommentsAndStrings(t *testing.T) {
	symbols, calls, _ := ahkSymbols(t, `; Old(x) {
/*
Older(x) {
}
*/
/* Oldest(x) { */
Main() {
    text := "Fake(1) }" . 'Fake(2) }' ; Fake(3) }
    text := "a `+"`"+`" Fake(4)"
    MsgBox, Don't stop, it's Real(5)
    Send("{;}") Real(6)
}
`)
	assert.Equal(t, map[string][2]int{"Main": {7, 12}}, symbols)
	assert.Equal(t, []string{"Main -> Real", "Main -> Send", "Main -> Real"}, calls)
}

func TestAutoHotkeyExtractor_ContinuationSections(t *testing.T) {
	symbols, calls, _ := ahkSymbols(t, `Main() {
    text := Trim("
        (LTrim
        Fake(1) }
        it's "quoted" ; Fake(2)
        ) Fake(3)" . Real(4))
    list := [First(1)
        , "a"
        (Second(2))]
    Last(5)
}
After() {
}
`)
	assert.Equal(t, map[string][2]int{"Main": {1, 11}, "After": {12, 13}}, symbols)
	assert.Equal(t, []string{"Main -> Trim", "Main -> Real", "Main -> First", "Main -> Second", "Main -> Last"}, calls)
}

func TestAutoHotkeyExtractor_HotkeysAndLabelsKeepTheirCalls(t *testing.T) {
	symbols, calls, _ := ahkSymbols(t, `^!c::Copy("a")
F1 & F2::
{
    if (x) {
        return Paste()
    }
    Undo()
}
F3::
    if (x) {
        return
    }
    Redo()
return
F4::
F5::
    Save()
    return
:*:omw::on my way
::btw::by the way
:X:now::Insert(1)
Refresh:
    Reload()
return
Helper() {
}
`)
	assert.Equal(t, map[string][2]int{
		"hotkey:^!c": {1, 1}, "hotkey:F1 & F2": {2, 8}, "hotkey:F3": {9, 14}, "hotkey:F4": {15, 15}, "hotkey:F5": {16, 18},
		"hotstring:omw": {19, 19}, "hotstring:btw": {20, 20}, "hotstring:now": {21, 21}, "Refresh": {22, 24}, "Helper": {25, 26},
	}, symbols)
	assert.Equal(t, []string{
		"hotkey:^!c -> Copy", "hotkey:F1 & F2 -> Paste", "hotkey:F1 & F2 -> Undo", "hotkey:F3 -> Redo", "hotkey:F5 -> Save",
		"hotstring:now -> Insert", "Refresh -> Reload",
	}, calls)
}

func TestAutoHotkeyExtractor_Includes(t *testing.T) {
	_, _, imports := ahkSymbols(t, `#Include <Lib>
#Include "Other File.ahk" ; why
#Include *i Optional.ahk
#Include, %A_ScriptDir%\Old.ahk
#IncludeAgain Again.ahk
; #Include Gone.ahk
`)
	assert.Equal(t, []string{"Lib", "Other File.ahk", "Optional.ahk", `%A_ScriptDir%\Old.ahk`, "Again.ahk"}, imports)
}
