package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestAdaExtractor_Package(t *testing.T) {
	src := []byte(`with Ada.Text_IO;
with Ada.Integer_Text_IO;

package Shapes is
   type Circle is record
      Radius : Float;
   end record;

   function Area (C : Circle) return Float;
   procedure Print (C : Circle);
end Shapes;

package body Shapes is
   function Area (C : Circle) return Float is
   begin
      return 3.14 * C.Radius * C.Radius;
   end Area;

   procedure Print (C : Circle) is
   begin
      Ada.Text_IO.Put_Line ("circle");
   end Print;
end Shapes;
`)
	e := NewAdaExtractor()
	require.Equal(t, "ada", e.Language())

	res, err := e.Extract("shapes.adb", src)
	require.NoError(t, err)

	var gotPkg, gotType, gotArea, gotPrint bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "Shapes":
			gotPkg = true
		case "Circle":
			gotType = true
		case "Area":
			gotArea = true
		case "Print":
			gotPrint = true
		}
	}
	var gotWith bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::Ada.Text_IO" {
			gotWith = true
		}
	}
	assert.True(t, gotPkg)
	assert.True(t, gotType)
	assert.True(t, gotArea)
	assert.True(t, gotPrint)
	assert.True(t, gotWith)
}

func TestAdaExtractor_EmptyInput(t *testing.T) {
	res, err := NewAdaExtractor().Extract("e.adb", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func adaImports(t *testing.T, path, src string) map[string]int {
	t.Helper()
	res, err := NewAdaExtractor().Extract(path, []byte(src))
	require.NoError(t, err)
	imports := map[string]int{}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeImports {
			imports[strings.TrimPrefix(e.To, "unresolved::import::")] = e.Line
		}
	}
	return imports
}

func TestAdaExtractor_ContextClauses(t *testing.T) {
	assert.Equal(t, map[string]int{
		"Ada.Text_IO": 2, "Ada.Strings": 3, "Ada.Calendar": 3, "Shapes": 4, "Shapes.Impl": 5, "Shapes.Data": 6,
		"Interfaces": 8, "Interfaces.C": 8,
	}, adaImports(t, "a.ads", `-- with Fake;
with Ada.Text_IO; use Ada.Text_IO;
with Ada.Strings; with Ada.Calendar;
limited with Shapes;
private with Shapes.Impl;
limited private with Shapes.Data;  -- why "this" is here

WITH Interfaces, -- a comment inside
     Interfaces.C;
package A is
end A;
`))
}

func TestAdaExtractor_AspectsAreNoImports(t *testing.T) {
	assert.Empty(t, adaImports(t, "a.ads", `package A with Pure is
   function Area return Float
     with Inline;
   procedure Reset -- set to zero;
     with Import, Global;
   Quote : constant Character := '"';
   type T is private with Preelaborable_Initialization;
end A;
`))
}

func TestAdaExtractor_ProjectFileImports(t *testing.T) {
	assert.Equal(t, map[string]int{"common.gpr": 1, "../lib/lib.gpr": 2, "aws": 2}, adaImports(t, "a.gpr", `with "common.gpr";
with "../lib/lib.gpr", "aws";
project A is
end A;
`))
}

func TestAdaExtractor_ImportsBetweenPreprocessorLines(t *testing.T) {
	assert.Equal(t, map[string]int{"GNAT.IO": 2, "Ada.Text_IO": 4, "Interfaces": 6}, adaImports(t, "a.adb", `#if Debug then
with GNAT.IO;
  #else
with Ada.Text_IO;
#end if;
with Interfaces;
procedure A is
   Mask : Integer := 16#FF#;
   #if Debug then
   procedure Log with Inline;
   #end if;
begin
   null;
end A;
`))
}

func TestAdaExtractor_ClauseInStringIsNoImport(t *testing.T) {
	assert.Equal(t, map[string]int{"Ada.Text_IO": 1}, adaImports(t, "a.adb", `with Ada.Text_IO;
procedure A is
   Q : String := "a; with Foo;";
begin
   null;
end A;
`))
}

func TestAdaExtractor_PrivatePackageAndStartLine(t *testing.T) {
	for name, src := range map[string]string{
		"private child":      "with Ada.Text_IO;\n\nprivate package Shapes.Impl is\nend Shapes.Impl;\n",
		"private section":    "package Shapes is\nprivate\n   package Shapes.Impl is\n   end Shapes.Impl;\nend Shapes;\n",
		"after a blank line": "with Ada.Text_IO;\n\npackage Shapes.Impl is\nend Shapes.Impl;\n",
	} {
		res, err := NewAdaExtractor().Extract("a.ads", []byte(src))
		require.NoError(t, err)
		line := 0
		for _, n := range res.Nodes {
			if n.Name == "Shapes.Impl" {
				line = n.StartLine
			}
		}
		assert.Equal(t, 3, line, name)
	}
}

func TestAdaExtractor_RenamedPackageIsNoPackage(t *testing.T) {
	src := []byte(`with Ada.Text_IO;
package Shapes is
   package IO renames Ada.Text_IO;
   package
     Fmt --float output
     renames Ada.Float_Text_IO;
   PACKAGE Upper RENAMES Ada.Characters.Handling;
   package Ints is new Ada.Containers.Vectors (Positive, Integer);
   package Renames is
      type Id is range 1 .. 9;
   end Renames;
   X : constant String := "package Fake renames Y;";
end Shapes;
`)
	res, err := NewAdaExtractor().Extract("shapes.ads", src)
	require.NoError(t, err)
	var names []string
	for _, n := range res.Nodes {
		if n.Kind == graph.KindType {
			names = append(names, n.Name)
		}
	}
	assert.ElementsMatch(t, []string{"Shapes", "Ints", "Renames", "Id"}, names)
}
