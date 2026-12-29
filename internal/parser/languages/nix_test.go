package languages

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestNixExtractor_FlakeLike(t *testing.T) {
	src := []byte(`{ pkgs ? import <nixpkgs> {} }:

let
  name = "gortex";
  buildInputs = [ pkgs.go pkgs.git ];

  mkPackage = { src, version }:
    pkgs.stdenv.mkDerivation {
      pname = name;
      inherit version src;
      buildPhase = "go build ./...";
    };
in
  mkPackage {
    src = ./.;
    version = "0.9.1";
  }
`)
	e := NewNixExtractor()
	require.Equal(t, "nix", e.Language())

	res, err := e.Extract("default.nix", src)
	require.NoError(t, err)

	vars, funcs, imports := 0, 0, 0
	for _, n := range res.Nodes {
		switch n.Kind {
		case graph.KindVariable:
			vars++
		case graph.KindFunction:
			funcs++
		}
	}
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports {
			imports++
		}
	}

	assert.GreaterOrEqual(t, vars, 2, "name and buildInputs should be variables")
	assert.GreaterOrEqual(t, funcs, 1, "mkPackage is a lambda-bound function")
	assert.GreaterOrEqual(t, imports, 1, "import <nixpkgs> should record an import edge")
}

func TestNixExtractor_WithAndInherit(t *testing.T) {
	src := []byte(`{ pkgs, ... }:
with pkgs;
let
  inherit (pkgs.lib) mkDefault mkForce;
  tools = [ git go cmake ];
in
  tools
`)
	res, err := NewNixExtractor().Extract("w.nix", src)
	require.NoError(t, err)

	var gotWith, gotInherit bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::pkgs" {
			gotWith = true
		}
		if ed.Kind == graph.EdgeReferences && ed.To == "unresolved::pkgs.lib" {
			gotInherit = true
		}
	}
	assert.True(t, gotWith, "with pkgs; should create an import-style edge")
	assert.True(t, gotInherit, "inherit (pkgs.lib) should create a references edge")
}

func TestNixExtractor_EmptyInput(t *testing.T) {
	res, err := NewNixExtractor().Extract("empty.nix", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

// nixFacts returns what an extraction defines and links, as "kind name@line".
func nixFacts(t *testing.T, src string) []string {
	t.Helper()
	res, err := NewNixExtractor().Extract("f.nix", []byte(src))
	require.NoError(t, err)
	var facts []string
	for _, n := range res.Nodes {
		if n.Kind != graph.KindFile {
			facts = append(facts, fmt.Sprintf("%s %s@%d", n.Kind, n.Name, n.StartLine))
		}
	}
	for _, ed := range res.Edges {
		if ed.Kind != graph.EdgeDefines {
			facts = append(facts, fmt.Sprintf("%s %s@%d", ed.Kind, ed.To, ed.Line))
		}
	}
	return facts
}

func TestNixExtractor_StringsAndCommentsDefineNothing(t *testing.T) {
	got := nixFacts(t, `{ pkgs }:
pkgs.stdenv.mkDerivation {
  # old = 1;
  /* also_old = 2;
  fetchurl "https://example.com/old" */
  buildPhase = ''
    export HOME=$TMPDIR
    CGO_ENABLED=0
    echo ''${NOT_CODE} ''' # still = text
    PATH=${pkgs.go}/bin
    with nothing;
  '';
  message = "
    fake=1 \" also_fake=2
  ";
  version = "1";
}
`)
	assert.Equal(t, []string{
		"variable buildPhase@6",
		"variable message@13",
		"variable version@16",
	}, got)
}

func TestNixExtractor_CodeInStringsStaysCode(t *testing.T) {
	got := nixFacts(t, `{
  script = "run ${
    let
      inner = { x = "}"; };
    in import ./run.nix inner
  } $${
    fake = 1;
  }";
  x'' = 1;
  after = import "${src}/lib.nix";
}
`)
	assert.Equal(t, []string{
		"variable script@2",
		"variable inner@4",
		"variable after@10",
		"imports unresolved::import::./run.nix@5",
		"imports unresolved::import::${src}/lib.nix@10",
	}, got)
}

func TestNixExtractor_BindingLineAndComparison(t *testing.T) {
	got := nixFacts(t, `let

  a = 1;

  f = x: x;
in
  assert
    a == 1;
  f a
`)
	assert.Equal(t, []string{"function f@5", "variable a@3"}, got)
}

func TestNixExtractor_UnfinishedText(t *testing.T) {
	for _, src := range []string{`a = "`, `a = ''`, `a = ''x''\`, `a = "\`, `a = "${`, `a = 1; /*`, `a = 1; #`, `a = 1; }}`} {
		assert.Equal(t, []string{"variable a@1"}, nixFacts(t, src), src)
	}
}
