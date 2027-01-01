package languages

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestErlangExtractor_Functions(t *testing.T) {
	src := []byte(`-module(math).
-export([add/2, multiply/2]).

add(A, B) ->
    A + B.

multiply(A, B) ->
    A * B.
`)
	e := NewErlangExtractor()
	result, err := e.Extract("math.erl", src)
	require.NoError(t, err)

	funcs := nodesOfKind(result.Nodes, graph.KindFunction)
	names := make([]string, len(funcs))
	for i, f := range funcs {
		names[i] = f.Name
	}
	assert.Contains(t, names, "add")
	assert.Contains(t, names, "multiply")
}

func TestErlangExtractor_TypesAndModule(t *testing.T) {
	src := []byte(`-module(server).
-behaviour(gen_server).
-type state() :: #{name => string()}.
-record(config, {host, port}).
`)
	e := NewErlangExtractor()
	result, err := e.Extract("server.erl", src)
	require.NoError(t, err)

	pkgs := nodesOfKind(result.Nodes, graph.KindPackage)
	require.Len(t, pkgs, 1)
	assert.Equal(t, "server", pkgs[0].Name)

	types := nodesOfKind(result.Nodes, graph.KindType)
	typeNames := make([]string, len(types))
	for i, n := range types {
		typeNames[i] = n.Name
	}
	assert.Contains(t, typeNames, "state")
	assert.Contains(t, typeNames, "config")

	implEdges := edgesOfKind(result.Edges, graph.EdgeImplements)
	assert.Len(t, implEdges, 1)
}

func TestErlangExtractor_Imports(t *testing.T) {
	src := []byte(`-module(app).
-import(lists, [map/2, filter/2]).
-import(io, [format/2]).
`)
	e := NewErlangExtractor()
	result, err := e.Extract("app.erl", src)
	require.NoError(t, err)

	imports := edgesOfKind(result.Edges, graph.EdgeImports)
	assert.Len(t, imports, 2)
}

// A native record declaration (`-record #name{...}`, OTP 29) must not take
// the functions that follow it with it.
func TestErlangExtractor_NativeRecordKeepsFunctions(t *testing.T) {
	src := []byte(`-module(r).

-record #r{
    f :: missing_mod:referenced_type()
}.

-export_record([r]).
-export([make/0]).

make() -> #r{f = any_value}.
`)
	res, err := NewErlangExtractor().Extract("r.erl", src)
	require.NoError(t, err)

	var names []string
	for _, n := range res.Nodes {
		if n.Kind == graph.KindFunction {
			names = append(names, n.Name)
		}
	}
	assert.Equal(t, []string{"make"}, names)
}

// A type is named by its bare name, not its head: `state()` and `t(A)` are
// the types state and t, an opaque type is a type, and a record stands apart
// from a type of the same name.
func TestErlangExtractor_TypeAndRecordNames(t *testing.T) {
	src := []byte(`-module(m).
-type state() :: #{name => string()}.
-type t(A) :: list(A).
-type t(A, B) :: {A, B}.
-  type   spaced ( ) :: integer().
-type multi(
    A
) :: A.
-opaque handle() :: integer().
-nominal meters() :: integer().
-type m() :: handle().
-record(state, {count = 0 :: integer(), name}).
-record( spaced_rec , {a}).
%% -type in_comment() :: integer().
-define(DOC, "
-type in_string() :: integer().
").
handle() -> 1.
`)
	res, err := NewErlangExtractor().Extract("m.erl", src)
	require.NoError(t, err)

	got := map[string]string{}
	for _, n := range nodesOfKind(res.Nodes, graph.KindType) {
		assert.NotContains(t, n.Name, "(")
		_, dup := got[n.ID]
		assert.False(t, dup, "node %s emitted twice", n.ID)
		got[n.ID], _ = n.Meta["type_kind"].(string)
	}
	assert.Equal(t, map[string]string{
		"m.erl::state()":     "",
		"m.erl::t()":         "",
		"m.erl::spaced()":    "",
		"m.erl::multi()":     "",
		"m.erl::handle()":    "",
		"m.erl::meters()":    "",
		"m.erl::m()":         "",
		"m.erl::#state":      "record",
		"m.erl::#spaced_rec": "record",
	}, got)

	// The function handle and the module m stay beside the types of that name.
	assert.Len(t, nodesOfKind(res.Nodes, graph.KindFunction), 1)
	assert.Len(t, nodesOfKind(res.Nodes, graph.KindPackage), 1)

	// Every edge into a type points at a node that exists.
	ids := map[string]bool{}
	for _, n := range res.Nodes {
		ids[n.ID] = true
	}
	for _, e := range edgesOfKind(res.Edges, graph.EdgeDefines) {
		assert.True(t, ids[e.To], "defines edge to missing node %s", e.To)
	}
}

// Every call in a function body is a call edge from that function: a local
// call, a module call, one in a fun, and one on a line of its own among
// several. Types, strings, comments and calls of a variable are none.
func TestErlangExtractor_Calls(t *testing.T) {
	src := []byte(`-module(m).
-spec f(integer()) -> ok.
f(X) when is_integer(X) ->
    g(),
    lists:map(fun(Y) -> h(Y) end, [X]),
    io:format("not_a_call(1)~p", [X]), % ignored(2)
    ok;
f(X) ->
    other(
        %% commented(3)
        X
    ).
g() -> ok. h(_) -> g(), ?MODULE:g().
k(M, F) -> M:run(1), erlang:F(1), Fn = fun() -> z() end, Fn().
`)
	res, err := NewErlangExtractor().Extract("m.erl", src)
	require.NoError(t, err)

	var got []string
	for _, e := range edgesOfKind(res.Edges, graph.EdgeCalls) {
		got = append(got, strings.TrimPrefix(e.From, "m.erl::")+" -> "+strings.TrimPrefix(e.To, "unresolved::")+" L"+strconv.Itoa(e.Line))
	}
	assert.ElementsMatch(t, []string{
		"f -> is_integer L3",
		"f -> g L4",
		"f -> erlang::lists::map L5",
		"f -> h L5",
		"f -> erlang::io::format L6",
		"f -> other L9",
		"h -> g L13",
		"h -> erlang::m::g L13",
		"k -> *.run L14",
		"k -> z L14",
	}, got)

	// f covers both of its clauses.
	assert.Equal(t, []int{3, 12}, []int{res.Nodes[1].StartLine, res.Nodes[1].EndLine})
	assert.Equal(t, "f", res.Nodes[1].Name)
}

// The module in front of a call stays on its edge, so the resolver can tell
// emqx:is_running() from is_running() of another module.
func TestErlangExtractor_CallModule(t *testing.T) {
	src := []byte("-module(m).\nf(M) ->\n    a:one(),\n    'b.c':two(),\n    ?MODULE:three(),\n    ?OTHER:four(),\n    M:five(),\n    six().\n")
	modules := func(file string) map[string]any {
		res, err := NewErlangExtractor().Extract(file, src)
		require.NoError(t, err)
		got := map[string]any{}
		for _, e := range edgesOfKind(res.Edges, graph.EdgeCalls) {
			got[strings.TrimPrefix(e.To, "unresolved::")] = e.Meta["erlang_module"]
		}
		return got
	}
	want := map[string]any{"erlang::a::one": "a", "erlang::b.c::two": "b.c", "erlang::m::three": "m", "*.four": "?OTHER", "*.five": "M", "six": nil}
	assert.Equal(t, want, modules("src/m.erl"))

	// ?MODULE in a header is the module that includes it.
	delete(want, "erlang::m::three")
	want["*.three"] = "?MODULE"
	assert.Equal(t, want, modules("include/m.hrl"))
}
