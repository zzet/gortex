package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestDExtractor_Basics(t *testing.T) {
	src := []byte(`module app.main;

import std.stdio;
import std.conv : to;

struct Point {
    int x;
    int y;
}

class Greeter {
    string name;

    this(string n) {
        name = n;
    }
}

int add(int a, int b) {
    return a + b;
}

void main() {
    writeln(add(1, 2));
}
`)
	e := NewDExtractor()
	require.Equal(t, "d", e.Language())

	res, err := e.Extract("main.d", src)
	require.NoError(t, err)

	var gotPoint, gotGreeter, gotAdd bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "Point":
			gotPoint = true
		case "Greeter":
			gotGreeter = true
		case "add":
			gotAdd = true
		}
	}
	var gotImport bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::std.stdio" {
			gotImport = true
		}
	}
	assert.True(t, gotPoint)
	assert.True(t, gotGreeter)
	assert.True(t, gotAdd)
	assert.True(t, gotImport)
}

func TestDExtractor_EmptyInput(t *testing.T) {
	res, err := NewDExtractor().Extract("e.d", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

// The grammar's tags query also names aliases and mixin templates.
func TestDExtractor_AliasAndMixinTemplate(t *testing.T) {
	src := []byte("module m;\n\nalias Id = int;\n\nmixin template Logging(T) {\n    void log() {}\n}\n")

	res, err := NewDExtractor().Extract("m.d", src)
	require.NoError(t, err)

	var names []string
	for _, n := range res.Nodes {
		if n.Kind != graph.KindFile {
			names = append(names, n.Name)
		}
	}
	assert.Contains(t, names, "Id")
	assert.Contains(t, names, "Logging")
}

// An alias or a mixin template takes a name only when nothing else declares it.
func TestDExtractor_AliasYieldsToDefinition(t *testing.T) {
	src := []byte("module m;\n\nclass V : Base {\n    alias visit = Base.visit;\n    override void visit(Type t) {}\n}\n\n" +
		"mixin template Init(R) {}\n\nR Init(R)(R r) {\n    return r;\n}\n")

	res, err := NewDExtractor().Extract("m.d", src)
	require.NoError(t, err)

	kinds := map[string]graph.NodeKind{}
	for _, n := range res.Nodes {
		kinds[n.Name] = n.Kind
	}
	assert.Equal(t, graph.KindFunction, kinds["visit"])
	assert.Equal(t, graph.KindFunction, kinds["Init"])
}
