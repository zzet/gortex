package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

const neluaDeclarations = `-- A position.
local Position = @record{ x: number, y: number }
global State = @enum(uint8){ Off = 0, On }
local Value = @union{ pos: Position, code: integer }
local Id = @uint64
local max <comptime>, step <const> = 100, 3
local left, right = 1, 2
global draw: function(p: Position) <cimport>
local function render(p: *Position): State
    local temp = 0
    return State.Off
end
function Position:move(dx: number)
    render(self)
end
function Position.make(): Position
    local p: Position
    p:move(3)
    return p
end
`

func BenchmarkNeluaExtractor(b *testing.B) {
	e := NewNeluaExtractor()
	src := []byte(neluaDeclarations)
	b.SetBytes(int64(len(src)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := e.Extract("geom.nelua", src); err != nil {
			b.Fatal(err)
		}
	}
}

func TestNeluaDeclarations(t *testing.T) {
	res, err := NewNeluaExtractor().Extract("geom.nelua", []byte(neluaDeclarations))
	require.NoError(t, err)
	nodes := nodesByID(res.Nodes)
	require.Len(t, nodes, len(res.Nodes))
	require.Contains(t, nodes, "geom.nelua")
	for name, kind := range map[string]graph.NodeKind{
		"Position": graph.KindType, "Position.x": graph.KindField, "Position.y": graph.KindField,
		"State": graph.KindType, "State.Off": graph.KindEnumMember, "State.On": graph.KindEnumMember,
		"Value": graph.KindType, "Value.pos": graph.KindField, "Id": graph.KindType,
		"max": graph.KindConstant, "step": graph.KindConstant, "left": graph.KindVariable, "right": graph.KindVariable,
		"render": graph.KindFunction, "draw": graph.KindFunction,
		"Position.move": graph.KindMethod, "Position.make": graph.KindMethod,
	} {
		id := "geom.nelua::" + name
		require.Contains(t, nodes, id)
		assert.Equal(t, kind, nodes[id].Kind, id)
		assert.Equal(t, "nelua", nodes[id].Language)
		assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeDefines, "geom.nelua", id), id)
	}
	assert.NotContains(t, nodes, "geom.nelua::temp")
	assert.Equal(t, "A position.", nodes["geom.nelua::Position"].Meta["doc"])
	assert.Equal(t, "Position", nodes["geom.nelua::Value.pos"].Meta["field_type"])
	assert.Equal(t, "local function render(p: *Position): State", nodes["geom.nelua::render"].Meta["signature"])
	assert.Equal(t, "Position", nodes["geom.nelua::Position.move"].Meta["receiver"])
	assert.Equal(t, 13, nodes["geom.nelua::Position.move"].StartLine)
	assert.Equal(t, 15, nodes["geom.nelua::Position.move"].EndLine)
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeMemberOf, "geom.nelua::State.Off", "geom.nelua::State"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeTypedAs, "geom.nelua::render", "unresolved::Position"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeReferences, "geom.nelua::render", "unresolved::State"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "geom.nelua::Position.make", "unresolved::*.move"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "geom.nelua::Position.move", "unresolved::render"))
}

func TestNeluaNestedCallsAndLiteralRequires(t *testing.T) {
	res, err := NewNeluaExtractor().Extract("mod.nelua", []byte(`-- require 'comment'
local msg = "function fake() end"
local core = require("core.state")
require './peer'
require [=[utils]=]
require(dynamic)
require('a' .. module)
local M = {}
M.start = function() local function inner() read() end inner() end
local f, g = function() first() end, function() second() end
function M.State:finish() self:close() end
`))
	require.NoError(t, err)
	nodes := nodesByID(res.Nodes)
	assert.NotContains(t, nodes, "mod.nelua::fake")
	assert.Len(t, edgesOfKind(res.Edges, graph.EdgeImports), 3)
	for _, spec := range []string{"core.state", "./peer", "utils"} {
		assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeImports, "mod.nelua", "unresolved::import::"+spec), spec)
	}
	for caller, target := range map[string]string{"inner": "read", "M.start": "inner", "f": "first", "g": "second", "M.State.finish": "*.close"} {
		assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "mod.nelua::"+caller, "unresolved::"+target), caller)
	}
	assert.False(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "mod.nelua::M.start", "unresolved::read"))
}

func TestNeluaRegistryAndRecovery(t *testing.T) {
	reg := parser.NewRegistry()
	RegisterAll(reg)
	for _, tc := range []struct{ path, lang, broken string }{
		{"app.nelua", "nelua", "local function keep() end\nlocal function broken(\n"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			lang, ok := reg.DetectLanguage(tc.path)
			require.True(t, ok)
			assert.Equal(t, tc.lang, lang)
			lang, ok = reg.DetectLanguageContent("tool", []byte("#!/usr/bin/env "+tc.lang+"\n"))
			require.True(t, ok)
			assert.Equal(t, tc.lang, lang)
			e, ok := reg.GetByLanguage(tc.lang)
			require.True(t, ok)
			empty, err := e.Extract(tc.path, nil)
			require.NoError(t, err)
			assert.True(t, empty.ParseChecked)
			assert.Zero(t, empty.ParseErrors)
			require.Len(t, empty.Nodes, 1)
			assert.Equal(t, graph.KindFile, empty.Nodes[0].Kind)
			res, err := e.Extract(tc.path, []byte(tc.broken))
			require.NoError(t, err)
			assert.True(t, res.ParseChecked)
			assert.Positive(t, res.ParseErrors)
			assert.Contains(t, nodesByID(res.Nodes), tc.path+"::keep")
		})
	}
}

func TestNeluaGeneratedMembers(t *testing.T) {
	src := []byte("#syntax 'syntax.compound'\nlocal function load()\n  api.#|name|# = (@#[Fns.value.fields[name].type]#)(symbol())\n  n += 1\nend\nlocal function ready() return check() end\n")
	e := NewNeluaExtractor()
	tree, err := parser.ParseFile(src, e.lang)
	require.NoError(t, err)
	defer tree.Close()
	assert.False(t, tree.RootNode().HasError())
	res, err := e.Extract("loader.nelua", src)
	require.NoError(t, err)
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "loader.nelua::load", "unresolved::symbol"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "loader.nelua::ready", "unresolved::check"))
	assert.NotContains(t, nodesByID(res.Nodes), "loader.nelua::api.name")
}

func TestNeluaAnnotationsAndPreprocessor(t *testing.T) {
	src := []byte(`local Handler = @function<ms_abi>(pointer, *uint16): usize
local function #|name|#(#[args()]#): void <cimport,cinclude[[module.h]]> end
function List:#|operation|#() end
global #|sym.name|#.Kind: integer <comptime> = #[value()]#
local result = 0x.8p-1
local message = "line\z
   two"
local function done() return ok() end
`)
	e := NewNeluaExtractor()
	tree, err := parser.ParseFile(src, e.lang)
	require.NoError(t, err)
	defer tree.Close()
	require.False(t, tree.RootNode().HasError())
	res, err := e.Extract("native.nelua", src)
	require.NoError(t, err)
	nodes := nodesByID(res.Nodes)
	require.Contains(t, nodes, "native.nelua::Handler")
	require.Contains(t, nodes, "native.nelua::done")
	for name := range nodes {
		assert.NotContains(t, name, "#|")
	}
	assert.NotContains(t, nodes, "native.nelua::List")
	calls := edgesOfKind(res.Edges, graph.EdgeCalls)
	require.Len(t, calls, 1)
	assert.Equal(t, "unresolved::ok", calls[0].To)
}

func TestNeluaContextualSyntax(t *testing.T) {
	src := []byte(`#syntax 'syntax.all'
local guard, loop, unless, times, choose, let, fn, using, collect, bend2 = 1,2,3,4,5,6,7,8,9,10
fn()
guard()
repeat step() until ready()
local twice = fn(x: integer): integer => step(x) * 2
let {x, y = next} = point
local function run()
  guard check() else return false end
  loop do break end
  times 2 as i do next += i end
  until x > 5 do x += 1 end
  unless x != 4 then x = x |> twice end
  using list = collect(integer; i = 1, 5 when i % 2 == 0 => i * i) do
    print($"size {#list}")
  end
  return choose x == 1 && true then 2 ** 3 else 0 end
end
bend2 gpu (work(uint32): uint32) [=[foreign()]=]
bend2 nelua (worker) do
  local function worker() return run() end
end
`)
	e := NewNeluaExtractor()
	tree, err := parser.ParseFile(src, e.lang)
	require.NoError(t, err)
	defer tree.Close()
	require.False(t, tree.RootNode().HasError())
	res, err := e.Extract("extensions.nelua", src)
	require.NoError(t, err)
	nodes := nodesByID(res.Nodes)
	require.Contains(t, nodes, "extensions.nelua::twice")
	assert.Equal(t, graph.KindFunction, nodes["extensions.nelua::twice"].Kind)
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "extensions.nelua::twice", "unresolved::step"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "extensions.nelua::run", "unresolved::check"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "extensions.nelua::worker", "unresolved::run"))
	assert.False(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "extensions.nelua", "unresolved::foreign"))
}

func TestNeluaArrayElementTypes(t *testing.T) {
	res, err := NewNeluaExtractor().Extract("arrays.nelua", []byte(`local Store = @record{
  points: array(Position, 4),
  entries: array(*Position, Capacity),
  fixed: [Capacity]Position,
  nested: array([Capacity]Position)
}
local function build(items: array(Position, Capacity)): array(Position, 3) end
`))
	require.NoError(t, err)
	for _, name := range []string{"Store.points", "Store.entries", "Store.fixed", "Store.nested", "build"} {
		id := "arrays.nelua::" + name
		assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeTypedAs, id, "unresolved::Position"), name)
		assert.False(t, hasEdgeBetween(res.Edges, graph.EdgeTypedAs, id, "unresolved::Capacity"), name)
	}
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeReferences, "arrays.nelua::build", "unresolved::Position"))
}

func TestNeluaNestedCallbackAssignments(t *testing.T) {
	src := `local M = {}
M.setup = function(self, obj)
    self.x = function() tick() end
    obj.cb = fn() => flush()
    local helper = function() work() end
    helper()
end
listen(function() item.cb = function() later() end end)
`
	res, err := NewNeluaExtractor().Extract("callbacks.nelua", []byte(src))
	require.NoError(t, err)
	require.Zero(t, res.ParseErrors)
	nodes := nodesByID(res.Nodes)
	for _, name := range []string{"self.x", "obj.cb", "item.cb"} {
		assert.NotContains(t, nodes, "callbacks.nelua::"+name)
	}
	const setup = "callbacks.nelua::M.setup"
	assert.Len(t, edgesOfKind(res.Edges, graph.EdgeMemberOf), 1)
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeMemberOf, setup, "callbacks.nelua::M"))
	for _, call := range []string{"tick", "flush", "helper"} {
		assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, setup, "unresolved::"+call), call)
	}
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "callbacks.nelua::helper", "unresolved::work"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "callbacks.nelua", "unresolved::later"))
}

func TestNeluaBindingExtents(t *testing.T) {
	src := `local first: Position,
    second <const> = load(), 2
local left, right = pair()
local x: Position, y: Position
local count = 5
local Box, Id = @record{value: integer}, @uint64
`
	res, err := NewNeluaExtractor().Extract("vars.nelua", []byte(src))
	require.NoError(t, err)
	require.Zero(t, res.ParseErrors)
	nodes := nodesByID(res.Nodes)
	for _, tc := range []struct {
		name             string
		line, start, end int
	}{
		{"first", 1, 6, 21},
		{"second", 2, 4, 18},
		{"left", 3, 6, 10},
		{"right", 3, 12, 17},
		{"x", 4, 6, 17},
		{"y", 4, 19, 30},
		{"count", 5, 0, 15},
		{"Box", 6, 16, 39},
		{"Id", 6, 41, 48},
	} {
		n := nodes["vars.nelua::"+tc.name]
		require.NotNil(t, n, tc.name)
		assert.Equal(t, []int{tc.line, tc.start, tc.line, tc.end},
			[]int{n.StartLine, n.StartColumn, n.EndLine, n.EndColumn}, tc.name)
	}
	assert.Equal(t, graph.KindConstant, nodes["vars.nelua::second"].Kind)
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeTypedAs, "vars.nelua::first", "unresolved::Position"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeMemberOf, "vars.nelua::Box.value", "vars.nelua::Box"))
	assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, "vars.nelua", "unresolved::pair"))
}

func TestNeluaBoundFunctionExtents(t *testing.T) {
	src := `local f, g = function()
    first()
end, function(x: integer)
    second(x)
end
M.run, M.stop = fn(x) => run(x), fn() => stop()
`
	res, err := NewNeluaExtractor().Extract("pairs.nelua", []byte(src))
	require.NoError(t, err)
	nodes := nodesByID(res.Nodes)
	for _, tc := range []struct {
		name, header, call                         string
		startLine, startColumn, endLine, endColumn int
	}{
		{"f", "local f = function()", "first", 1, 13, 3, 3},
		{"g", "local g = function(x: integer)", "second", 3, 5, 5, 3},
		{"M.run", "M.run = fn(x)", "run", 6, 16, 6, 31},
		{"M.stop", "M.stop = fn()", "stop", 6, 33, 6, 47},
	} {
		fn := nodes["pairs.nelua::"+tc.name]
		require.NotNil(t, fn, tc.name)
		assert.Equal(t, tc.header, fn.Meta["signature"], tc.name)
		assert.Equal(t, []int{tc.startLine, tc.startColumn, tc.endLine, tc.endColumn},
			[]int{fn.StartLine, fn.StartColumn, fn.EndLine, fn.EndColumn}, tc.name)
		assert.True(t, hasEdgeBetween(res.Edges, graph.EdgeCalls, fn.ID, "unresolved::"+tc.call), tc.name)
	}
}

func TestNeluaRequireEscapes(t *testing.T) {
	src := `require "core\x2estate"
require 'mod\046peer'
require "modules\u{2e}math"
require "foo\z
  .bar"
require [=[raw\x2etext]=]
require "bad\400"
require "bad\xZ1"
require "bad\u{}"
require "bad\q"
require "bad\0path"
`
	res, err := NewNeluaExtractor().Extract("app.nelua", []byte(src))
	require.NoError(t, err)
	var imports []string
	for _, edge := range edgesOfKind(res.Edges, graph.EdgeImports) {
		imports = append(imports, edge.To)
	}
	assert.Equal(t, []string{
		"unresolved::import::core.state", "unresolved::import::mod.peer",
		"unresolved::import::modules.math", "unresolved::import::foo.bar",
		`unresolved::import::raw\x2etext`,
	}, imports)
}

func TestNeluaModuleString(t *testing.T) {
	for _, tc := range []struct{ literal, want string }{
		{`a\\b\'\"`, `a\b'"`}, {`a\x2eb`, "a.b"}, {`\65\066c`, "ABc"},
		{`a\u{3c0}`, "aπ"}, {"a\\z \t\r\nb", "ab"}, {"a\\\r\nb", "a\nb"},
		{`a\q`, ""}, {`\256`, ""}, {`\u{d800}`, ""}, {`\u{110000}`, ""},
		{`a\x0`, ""}, {`bad\`, ""}, {"a\x00b", ""},
	} {
		assert.Equal(t, tc.want, neluaModuleString(tc.literal), "%q", tc.literal)
	}
}
