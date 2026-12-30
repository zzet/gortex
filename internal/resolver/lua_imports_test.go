package resolver

import (
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zzet/gortex/internal/graph"
)

func luaRequire(g graph.Store, from, target string, roblox string) *graph.Edge {
	e := &graph.Edge{From: from, To: "unresolved::import::" + target, Kind: graph.EdgeImports, FilePath: from}
	if roblox != "" {
		e.Meta = map[string]any{"roblox_path": roblox}
	}
	g.AddEdge(e)
	return e
}

// TestResolveLuaRequires_StringModule pins the classic dotted require:
// require("mod.a.b.c") binds to the repo-relative mod/a/b/c.lua file.
func TestResolveLuaRequires_StringModule(t *testing.T) {
	g := graph.New()
	seedFile(g, "main.lua", "lua")
	seedFile(g, "mod/a/b/c.lua", "lua")
	e := luaRequire(g, "main.lua", "mod.a.b.c", "")

	New(g).ResolveAll()

	assert.Equal(t, "mod/a/b/c.lua", e.To)
	assert.Equal(t, graph.OriginASTResolved, e.Origin)
}

// TestResolveLuaRequires_InitModule pins that a require for a package directory
// binds to that directory's init.lua.
func TestResolveLuaRequires_InitModule(t *testing.T) {
	g := graph.New()
	seedFile(g, "main.lua", "lua")
	seedFile(g, "mod/a/b/init.lua", "lua")
	e := luaRequire(g, "main.lua", "mod.a.b", "")

	New(g).ResolveAll()

	assert.Equal(t, "mod/a/b/init.lua", e.To, "dir module resolves to init.lua")
}

// TestResolveLuaRequires_LuauExtension pins resolution onto a .luau file.
func TestResolveLuaRequires_LuauExtension(t *testing.T) {
	g := graph.New()
	seedFile(g, "main.luau", "luau")
	seedFile(g, "shared/util.luau", "luau")
	e := luaRequire(g, "main.luau", "shared.util", "")

	New(g).ResolveAll()

	assert.Equal(t, "shared/util.luau", e.To)
}

// TestResolveLuaRequires_PackageRootSuffix pins the package-root net: a dotted
// require resolves to a uniquely-matching file under a package root.
func TestResolveLuaRequires_PackageRootSuffix(t *testing.T) {
	g := graph.New()
	seedFile(g, "main.lua", "lua")
	seedFile(g, "src/a/b/c.lua", "lua") // under a package root, not at a/b/c.lua
	e := luaRequire(g, "main.lua", "a.b.c", "")

	New(g).ResolveAll()

	assert.Equal(t, "src/a/b/c.lua", e.To, "dotted require resolves under a package root")
}

// TestResolveLuaRequires_RobloxUnique pins a Roblox instance-path require
// binding by its unique leaf module file.
func TestResolveLuaRequires_RobloxUnique(t *testing.T) {
	g := graph.New()
	seedFile(g, "main.luau", "luau")
	seedFile(g, "src/components/Foo.luau", "luau")
	e := luaRequire(g, "main.luau", "Foo", "script.Parent.Foo")

	New(g).ResolveAll()

	assert.Equal(t, "src/components/Foo.luau", e.To)
}

// TestResolveLuaRequires_RobloxAmbiguousStaysExternal pins that an ambiguous
// Roblox module name does not bind.
func TestResolveLuaRequires_RobloxAmbiguousStaysExternal(t *testing.T) {
	g := graph.New()
	seedFile(g, "main.luau", "luau")
	seedFile(g, "a/Foo.luau", "luau")
	seedFile(g, "b/Foo.luau", "luau")
	e := luaRequire(g, "main.luau", "Foo", "script.Parent.Foo")

	New(g).ResolveAll()

	assert.Equal(t, "unresolved::import::Foo", e.To, "ambiguous Roblox module stays external")
}

// TestResolveLuaRequires_UnindexedStaysExternal pins that a require with no
// indexed target is left external.
func TestResolveLuaRequires_UnindexedStaysExternal(t *testing.T) {
	g := graph.New()
	seedFile(g, "main.lua", "lua")
	e := luaRequire(g, "main.lua", "nonexistent.module", "")

	New(g).ResolveAll()

	assert.Equal(t, "unresolved::import::nonexistent.module", e.To)
}

func luauTree(g graph.Store) {
	for _, f := range []string{
		"top.luau",
		"src/shared/MatchState.luau",
		"src/shared/MatchState/Child.luau",
		"src/shared/Economy.luau",
		"src/shared/Pkg/init.luau",
		"src/shared/Pkg/Inner.luau",
		"src/shared/Both.luau",
		"src/shared/Both/init.luau",
		"src/other/Util.luau",
	} {
		seedFile(g, f, "luau")
	}
}

// TestResolveLuaRequires_LuauPaths pins Luau's require-by-string resolution.
func TestResolveLuaRequires_LuauPaths(t *testing.T) {
	cases := []struct {
		name, from, spec, want string
	}{
		{"sibling", "src/shared/MatchState.luau", "./Economy", "src/shared/Economy.luau"},
		{"parent", "src/shared/MatchState.luau", "../other/Util", "src/other/Util.luau"},
		{"directory module", "src/shared/MatchState.luau", "./Pkg", "src/shared/Pkg/init.luau"},
		{"self child", "src/shared/MatchState.luau", "@self/Child", "src/shared/MatchState/Child.luau"},
		{"init self", "src/shared/Pkg/init.luau", "@self/Inner", "src/shared/Pkg/Inner.luau"},
		{"init sibling is its folder's sibling", "src/shared/Pkg/init.luau", "./Economy", "src/shared/Economy.luau"},
		{"missing stays unresolved", "src/shared/MatchState.luau", "./Missing", ""},
		{"no suffix fallback", "src/other/Util.luau", "./Economy", ""},
		{"file and init module collide", "src/shared/MatchState.luau", "./Both", ""},
		{"climbs out of the root", "top.luau", "../Economy", ""},
		{"config alias not modelled", "src/shared/MatchState.luau", "@game/ReplicatedStorage/Shared/Economy", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			luauTree(g)
			e := luaRequire(g, tc.from, tc.spec, "")

			New(g).ResolveAll()

			want := tc.want
			if want == "" {
				want = "unresolved::import::" + tc.spec
			}
			assert.Equal(t, want, e.To)
		})
	}
}

// TestResolveLuaRequires_OwnRepositoryOnly pins that a file of another tracked
// repository neither takes a require nor makes it ambiguous.
func TestResolveLuaRequires_OwnRepositoryOnly(t *testing.T) {
	g := graph.New()
	for _, f := range [][2]string{
		{"app", "app/main.lua"}, {"app", "app/lib/util.lua"}, {"app", "app/lib/Foo.luau"}, {"app", "app/lib/use.luau"},
		{"other", "other/util.lua"}, {"other", "other/Foo.luau"}, {"other", "other/only.lua"},
	} {
		lang := strings.TrimPrefix(path.Ext(f[1]), ".")
		g.AddNode(&graph.Node{ID: f[1], Kind: graph.KindFile, Name: f[1], FilePath: f[1], Language: lang, RepoPrefix: f[0]})
	}
	util := luaRequire(g, "app/main.lua", "util", "")
	direct := luaRequire(g, "app/main.lua", "lib.util", "")
	roblox := luaRequire(g, "app/lib/use.luau", "Foo", "script.Parent.Foo")
	relative := luaRequire(g, "app/lib/use.luau", "./Foo", "")
	outside := luaRequire(g, "app/lib/use.luau", "../../other/Foo", "")
	foreign := luaRequire(g, "app/main.lua", "only", "")

	New(g).ResolveAll()

	assert.Equal(t, "app/lib/util.lua", util.To)
	assert.Equal(t, "app/lib/util.lua", direct.To)
	assert.Equal(t, "app/lib/Foo.luau", roblox.To)
	assert.Equal(t, "app/lib/Foo.luau", relative.To)
	assert.Equal(t, "unresolved::import::../../other/Foo", outside.To)
	assert.Equal(t, "unresolved::import::only", foreign.To)
}

// TestResolveLuaRequire_FileListedTwice pins that a second entry of the same file,
// which a forced refresh in a scoped pass can add, doesn't make it ambiguous.
func TestResolveLuaRequire_FileListedTwice(t *testing.T) {
	r := New(graph.New())
	for range 2 {
		for _, f := range []string{"src/lib/util.lua", "ui/Foo.luau"} {
			lang := strings.TrimPrefix(path.Ext(f), ".")
			r.indexLuaModule(graph.FileNodeIdentity{ID: f, FilePath: f, Language: lang})
		}
	}
	edge := &graph.Edge{From: "main.lua", FilePath: "main.lua", Kind: graph.EdgeImports}
	assert.Equal(t, "src/lib/util.lua", r.resolveLuaRequire(edge, "", "lib.util"))
	edge.Meta = map[string]any{"roblox_path": "script.Parent.Foo"}
	assert.Equal(t, "ui/Foo.luau", r.resolveLuaRequire(edge, "", "Foo"))
}

// A module without a file is a library's unless a file of the repository fits its
// whole path. Several that fit, and a Luau alias, leave the call to the name.
func TestResolveLuaModuleCall_LibraryOrUnknown(t *testing.T) {
	for module, want := range map[string]string{
		"pl.path": "", "lib.dup": "own.lua::M.run", "@pkg/Tool": "own.lua::M.run", "@pkg/React": "", "Tool.React": "",
		"pl.dup": "", "@pkg/pl/dup": "", "./dup": "", "../lib/dup": "", "./both": "own.lua::M.run",
	} {
		g := graph.New()
		for _, file := range []string{"main.lua", "own.lua", "a/lib/dup.lua", "b/lib/dup.lua", "ui/Tool/init.luau", "lib/init.lua", "both.luau", "both/init.luau"} {
			seedFile(g, file, "lua")
		}
		g.AddNode(&graph.Node{ID: "main.lua::f", Kind: graph.KindFunction, Name: "f", FilePath: "main.lua", Language: "lua"})
		g.AddNode(&graph.Node{ID: "own.lua::M.run", Kind: graph.KindMethod, Name: "run", FilePath: "own.lua", Language: "lua", Meta: map[string]any{"receiver": "M"}})
		e := &graph.Edge{From: "main.lua::f", To: "unresolved::*.run", Kind: graph.EdgeCalls, FilePath: "main.lua", Line: 1, Meta: map[string]any{graph.LuaModuleMeta: module}}
		g.AddEdge(e)
		New(g).ResolveAll()
		if want == "" {
			assert.True(t, graph.IsUnresolvedTarget(e.To), "%s: %s", module, e.To)
		} else {
			assert.Equal(t, want, e.To, module)
		}
	}
}
