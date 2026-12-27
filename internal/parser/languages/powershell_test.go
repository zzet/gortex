package languages

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestPowerShellExtractor_FunctionsAndClass(t *testing.T) {
	src := []byte(`Import-Module PSReadLine
. .\helpers.ps1

function Get-Greeting {
    param([string]$Name)
    Write-Host "hello $Name"
}

filter Get-Even {
    if ($_ % 2 -eq 0) { $_ }
}

class Counter {
    [int]$Value = 0
    [void]Increment() { $this.Value++ }
}
`)
	e := NewPowerShellExtractor()
	require.Equal(t, "powershell", e.Language())

	res, err := e.Extract("m.ps1", src)
	require.NoError(t, err)

	var gotGreet, gotEven, gotClass bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "Get-Greeting":
			gotGreet = true
		case "Get-Even":
			gotEven = true
		case "Counter":
			gotClass = true
		}
	}
	var gotImport, gotSource bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::PSReadLine" {
			gotImport = true
		}
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::.\\helpers.ps1" {
			gotSource = true
		}
	}
	assert.True(t, gotGreet)
	assert.True(t, gotEven)
	assert.True(t, gotClass)
	assert.True(t, gotImport)
	assert.True(t, gotSource)
}

func TestPowerShellExtractor_EmptyInput(t *testing.T) {
	res, err := NewPowerShellExtractor().Extract("e.ps1", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

// psExtract returns the definitions of a file as `kind name first-last`, and its
// calls, imports and bases as `from -> to`, without the name of the file.
func psExtract(t *testing.T, src string) (defs, calls, imports, bases []string) {
	t.Helper()
	res, err := NewPowerShellExtractor().Extract("a.ps1", []byte(src))
	require.NoError(t, err)
	for _, n := range res.Nodes[1:] {
		defs = append(defs, fmt.Sprintf("%s %s %d-%d", n.Kind, strings.TrimPrefix(n.ID, "a.ps1::"), n.StartLine, n.EndLine))
	}
	for _, e := range res.Edges {
		to := strings.TrimPrefix(e.To, "unresolved::")
		text := strings.TrimPrefix(e.From, "a.ps1::") + " -> " + to
		switch e.Kind {
		case graph.EdgeCalls:
			calls = append(calls, text)
		case graph.EdgeImports:
			imports = append(imports, strings.TrimPrefix(to, "import::"))
		case graph.EdgeExtends:
			bases = append(bases, text)
		}
	}
	return defs, calls, imports, bases
}

func TestPowerShellExtractor_Definitions(t *testing.T) {
	tests := []struct {
		name, src string
		want      []string
	}{
		{"body", "function Get-A {\n  if ($x) { '}' }\n}\nfunction Get-B { }", []string{"function Get-A 1-3", "function Get-B 4-4"}},
		{"brace on the next line", "function Get-A\n(\n  $x = {1}\n)\n{\n}", []string{"function Get-A 1-6"}},
		{"any case", "FUNCTION Get-A {}\nFilter Get-B {}", []string{"function Get-A 1-1", "function Get-B 2-2"}},
		{"after other statements", "$x = 1; function Get-A {}\nif ($y) { function Get-B {} }", []string{"function Get-A 1-1", "function Get-B 2-2"}},
		{"nested", "function Get-A {\n  function Get-B {\n  }\n}", []string{"function Get-A 1-4", "function Get-B 2-3"}},
		{"scope", "function global:prompt {}\nfunction script:Get-B {}", []string{"function prompt 1-1", "function Get-B 2-2"}},
		{"other names", "function ConvertTo-Json5 {}\nfunction Get.Dots {}\nfunction gs_1 {}\nfunction ?? {}", []string{"function ConvertTo-Json5 1-1", "function Get.Dots 2-2", "function gs_1 3-3", "function ?? 4-4"}},
		{"in a comment", "# function Get-A {}\n<#\nfunction Get-B {}\n#>\nfunction Get-C {}", []string{"function Get-C 5-5"}},
		{"in a string", "$a = 'function Get-A {}'\n$b = \"\nfunction Get-B {}\"\n$c = @'\nfunction Get-C {}\n'@\n$d = @\"\nfunction Get-D { \"x\" }\n\"@", nil},
		{"as an argument", "Get-Command function Get-A\nGet-Help class A { }", nil},
		{"same name twice", "if ($x) { function Get-A { 1 } }\nelse { function Get-A { 2 } }", []string{"function Get-A 1-1", "function Get-A_L2 2-2"}},
		{"byte order mark", "\ufefffunction Get-A {}", []string{"function Get-A 1-1"}},
		{"windows line ends", "function Get-A `\r\n{\r\n}\r\n", []string{"function Get-A 1-3"}},
		{
			"class", "class A {\n  [int] $x = 1\n  [string] Name([int] $y) {\n    return $y\n  }\n  static [A] New() { return [A]::new() }\n  A() {}\n  hidden Reset() {}\n}",
			[]string{"type A 1-9", "method A.Name 3-5", "method A.New 6-6", "method A.<init> 7-7", "method A.Reset 8-8"},
		},
		{"overloads", "class A {\n  [void] F() {}\n  [void] F([int] $x) {}\n}", []string{"type A 1-4", "method A.F 2-2", "method A.F_L3 3-3"}},
		{"enum", "enum Color {\n  Red = 1\n  Green\n}", []string{"type Color 1-4"}},
		{"unfinished", "function Get-A {\n  Get-B", []string{"function Get-A 1-1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defs, _, _, _ := psExtract(t, tt.src)
			assert.Equal(t, tt.want, defs)
		})
	}
}

func TestPowerShellExtractor_Calls(t *testing.T) {
	tests := []struct {
		name, body string
		want       []string
	}{
		{"statements", "Get-A; Get-B\nGet-C -Name Get-X Get-Y", []string{"Get-A", "Get-B", "Get-C"}},
		{"pipeline", "Get-A | Get-B |\n Get-C && Get-D", []string{"Get-A", "Get-B", "Get-C", "Get-D"}},
		{"assignment", "$x = Get-A\n$x.y += Get-B\n[int] $z = Get-C\n$a, $b = Get-D", []string{"Get-A", "Get-B", "Get-C", "Get-D"}},
		{"the text of a command", "Get-A x = Get-X ; Get-B a,b (Get-C) [Get-X] {Get-D}", []string{"Get-A", "Get-B", "Get-C", "Get-D"}},
		{"conditions", "if (Get-A) { Get-B } elseif (-not (Get-C)) { Get-D } else { Get-E }", []string{"Get-A", "Get-B", "Get-C", "Get-D", "Get-E"}},
		{"loops", "foreach ($i in Get-A) { Get-B }\nwhile (Get-C) { Get-D }\ndo { Get-E } until (Get-F)", []string{"Get-A", "Get-B", "Get-C", "Get-D", "Get-E", "Get-F"}},
		{"switch", "switch (Get-A) { one { Get-B } 'two' { Get-C } default { Get-D } }", []string{"Get-A", "Get-B", "Get-C", "Get-D"}},
		{"try", "try { Get-A } catch [System.Exception] { Get-B } finally { Get-C }", []string{"Get-A", "Get-B", "Get-C"}},
		{"return", "return Get-A", []string{"Get-A"}},
		{"in a string", "\"a $(Get-A \"b $(Get-B)\") Get-X\"; 'Get-X $(Get-X)'; \"`$(Get-X)\"", []string{"Get-A", "Get-B"}},
		{"in a here-string", "@\"\nGet-X \"$(Get-A)\"\n\"@ | Get-B", []string{"Get-A", "Get-B"}},
		{"hash table", "$x = @{ Get-X = Get-A; b = { Get-B }\n Get-Y = 1 }", []string{"Get-A", "Get-B"}},
		{"parameters", "param([ValidateScript({ Get-A })] $x = (Get-B), [string] $y)\nGet-C", []string{"Get-A", "Get-B", "Get-C"}},
		{"line continuation", "Get-A `\n  Get-X\nGet-B", []string{"Get-A", "Get-B"}},
		{"comment", "Get-A # Get-X\n<# Get-X #> Get-B; Get-C a#b", []string{"Get-A", "Get-B", "Get-C"}},
		{"module name", "Microsoft.PowerShell.Utility\\Get-A\nscript:Get-B", []string{"Get-A", "Get-B"}},
		{"stop parsing", "Get-A --% ; Get-X | Get-X\nGet-B", []string{"Get-A", "Get-B"}},
		{"call operator", "& Get-A\n& { Get-B }\n& $x Get-X\n. Get-C", []string{"Get-A", "Get-B", "Get-C"}},
		{"redirect", "Get-A 2>&1 | Get-B > Get-X", []string{"Get-A", "Get-B"}},
		{"methods and types", "$x.Get(Get-X)\n[Get.X]::Y((Get-A))\n[Get.X] $y", []string{"Get-A"}},
		{"numbers and operators", "1kb\n-not $x\n$a -eq Get-X", nil},
		{"keywords", "begin { Get-A } process { Get-B } end { Get-C }", []string{"Get-A", "Get-B", "Get-C"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, calls, _, _ := psExtract(t, "function Main {\n"+tt.body+"\n}")
			var want []string
			for _, name := range tt.want {
				want = append(want, "Main -> "+name)
			}
			assert.Equal(t, want, calls)
		})
	}
}

func TestPowerShellExtractor_CallsOfDefinitions(t *testing.T) {
	_, calls, imports, bases := psExtract(t, `
using module .\base.psm1
Import-Module -Name Pester
. "$PSScriptRoot\x.ps1"
. .\lib\y.ps1
Get-Outside
function Get-Total { get-price; Outer }
function Get-Price { function Inner { Deep }; Inner }
class Cart : Base, IDisposable {
    [int] Sum() { return $this.Add((Get-Total)) }
    [int] Add($x) { $this.items.Add($x); return $x }
}
@'
Import-Module NotThis
'@ | Out-File x.ps1
`)
	// PowerShell does not tell `get-price` from `Get-Price`. Commands outside of a
	// function are not recorded, as for Bash.
	assert.Equal(t, []string{
		"Get-Total -> Get-Price", "Get-Total -> Outer", "Inner -> Deep", "Get-Price -> Inner",
		"Cart.Sum -> *.Add", "Cart.Sum -> Get-Total",
	}, calls)
	assert.Equal(t, []string{`.\base.psm1`, "Pester", `.\lib\y.ps1`}, imports)
	assert.Equal(t, []string{"Cart -> Base", "Cart -> IDisposable"}, bases)
}

func TestPowerShellExtractor_ReadsHostileTextInLinearTime(t *testing.T) {
	const size = 1 << 19
	for _, text := range []string{
		"({[", "class\n", "enum x\n", "a (", "{ a ", "\"$(", "@\"\n", "${", ". ", "Import-Module ", "function A {",
		"class A {", "@{a=", "switch (a) {", "$this.a(", "a|",
	} {
		open := strings.Repeat(text, size/len(text))
		for _, closing := range []string{"", ")", "}", "]"} {
			src := "class A { [void] F() {" + open + strings.Repeat(closing, size)
			start := time.Now()
			_, err := NewPowerShellExtractor().Extract("a.ps1", []byte(src))
			require.NoError(t, err)
			assert.Less(t, time.Since(start), 5*time.Second, "%q and %q", text, closing)
		}
	}
}
