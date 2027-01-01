package languages

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// A call records the module that its receiver requires, by the line it is on.
func TestLuaCallRecordsReceiverModule(t *testing.T) {
	const src = `local a, b = require("m.a"), require "m.b"
local c <const> = require("m.c")
local again = require("m.again")
local field = require("m.f").field
local patched = require("m.patched")
local named = require(where)
local function f(x, b, ...)
  a.one(1)
  b.two()
  c:three()
  again.four()
  field.five()
  patched.six()
  patched.seven()
  named.eight()
  a.sub.nine()
  require("m.z").ten()
  require("m.z"):eleven()
  unknown.twelve()
end
local function g()
  local a = require("m.inner")
  a.one()
  do
    local a = 1
    a.two()
  end
  a.three()
  for _, a in ipairs(a.four()) do
    a.five()
  end
  for a = 1, 2 do a.six() end
  repeat
    local a = other()
  until a.seven()
  each(function(a) a.eight() end)
  local a = a.nine()
  a.ten()
  c.twice(c.twice())
  c.mixed(a.mixed())
end
again = nil
function patched.six() end
`
	want := map[int]string{
		8: "m.a", 10: "m.c", 14: "m.patched", 17: "m.z", 18: "m.z",
		23: "m.inner", 28: "m.inner", 29: "m.inner", 37: "m.inner", 39: "m.c",
	}
	for name, extractor := range map[string]parser.Extractor{"a.lua": NewLuaExtractor(), "a.luau": NewLuauExtractor()} {
		t.Run(name, func(t *testing.T) {
			result, err := extractor.Extract(name, []byte(src))
			require.NoError(t, err)
			got, calls := map[int]string{}, 0
			for _, e := range edgesOfKind(result.Edges, graph.EdgeCalls) {
				calls++
				if module, ok := e.Meta[graph.LuaModuleMeta].(string); ok {
					got[e.Line] = module
				}
			}
			require.Equal(t, want, got)
			require.Greater(t, calls, len(want))
		})
	}
}

// `require` is only Lua's own where nothing hides it.
func TestLuaCallRecordsModuleOfOwnRequireOnly(t *testing.T) {
	const src = `local require = require
local a = require("m.a")
local function f(require)
  local b = require("m.b")
  b.one()
  require("m.b").two()
  a.three()
end
local function g()
  local b, require = require("m.b"), loader()
  b.four()
  require("m.c").five()
  local d = require("m.d")
  d.six()
end
`
	for name, extractor := range map[string]parser.Extractor{"a.lua": NewLuaExtractor(), "a.luau": NewLuauExtractor()} {
		for source, want := range map[string]map[int]string{
			src: {7: "m.a", 11: "m.b"},
			"local a = require(\"m.a\")\nlocal function f()\n  a.one()\nend\nfunction require() end\n": {},
			"local a = require(\"m.a\")\nlocal function f()\n  a.one()\nend\nrequire = other\n":        {},
		} {
			result, err := extractor.Extract(name, []byte(source))
			require.NoError(t, err)
			got := map[int]string{}
			for _, e := range edgesOfKind(result.Edges, graph.EdgeCalls) {
				if module, ok := e.Meta[graph.LuaModuleMeta].(string); ok {
					got[e.Line] = module
				}
			}
			require.Equal(t, want, got, "%s: %s", name, source)
		}
	}
}

func TestLuaCallRecordsRobloxReceiverModule(t *testing.T) {
	const src = `local Shared = game:GetService("ReplicatedStorage").Shared
local Util: any = require(Shared.Util)
local function f(Util2: number)
	Util.run()
end
`
	result, err := NewLuauExtractor().Extract("a.luau", []byte(src))
	require.NoError(t, err)
	for _, e := range edgesOfKind(result.Edges, graph.EdgeCalls) {
		if e.To == "unresolved::*.run" {
			require.Equal(t, map[string]any{graph.LuaModuleMeta: "Util", "roblox_path": "Shared.Util"}, e.Meta)
			return
		}
	}
	t.Fatal("no call of run")
}
