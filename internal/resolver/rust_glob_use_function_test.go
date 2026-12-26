package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRustGlobUseLeadsToTheFunction(t *testing.T) {
	const from = "crates/app/src/ui/page.rs"
	one := func(path, source string) map[string]string { return map[string]string{path: source} }
	for _, tc := range []struct {
		name, caller, source string
		files                map[string]string
		want                 string
	}{
		{name: "module of another crate", source: "use lemon_db::connection::*; fn call() { get_conn(); }",
			files: map[string]string{"crates/db/src/connection.rs": "pub fn get_conn() {}", "crates/app/src/ui/other.rs": "pub fn get_conn() {}"},
			want:  "crates/db/src/connection.rs::get_conn"},
		{name: "crate root, re-exported by a glob", source: "use lemon_db::*; fn call() { get_conn(); }",
			files: map[string]string{"crates/db/src/lib.rs": "mod connection; pub use connection::*;", "crates/db/src/connection.rs": "pub fn get_conn() {}",
				"crates/app/src/ui/other.rs": "pub fn get_conn() {}"}, want: "crates/db/src/connection.rs::get_conn"},
		{name: "in a group of globs", source: "use lemon_db::{connection::*, pool::*}; fn call() { get_conn(); }",
			files: map[string]string{"crates/db/src/connection.rs": "pub fn get_conn() {}", "crates/db/src/pool.rs": "pub fn put_conn() {}",
				"crates/app/src/ui/other.rs": "pub fn get_conn() {}"}, want: "crates/db/src/connection.rs::get_conn"},
		{name: "group glob of one module", source: "use crate::b::{self, *}; fn call() { go(); }",
			files: map[string]string{"crates/app/src/b.rs": "pub fn go() {}", "crates/app/src/a.rs": "pub fn go() {}"},
			want:  "crates/app/src/b.rs::go"},
		{name: "module of the own crate", source: "use crate::b::*; fn call() { go(); }",
			files: map[string]string{"crates/app/src/b.rs": "pub fn go() {}", "crates/app/src/a.rs": "pub fn go() {}"},
			want:  "crates/app/src/b.rs::go"},
		{name: "child module", caller: "crates/app/src/lib.rs", source: "mod draw; use draw::*; fn call() { line(); }",
			files: map[string]string{"crates/app/src/draw.rs": "pub fn line() {}", "crates/app/src/ui/draw.rs": "pub fn line() {}"},
			want:  "crates/app/src/draw.rs::line"},
		{name: "parent module's child", source: "use super::draw::*; fn call() { line(); }",
			files: map[string]string{"crates/app/src/ui/draw.rs": "pub fn line() {}", "crates/app/src/draw.rs": "pub fn line() {}"},
			want:  "crates/app/src/ui/draw.rs::line"},
		{name: "re-exported twice, by globs", source: "use lemon_db::prelude::*; fn call() { get_conn(); }",
			files: map[string]string{"crates/db/src/prelude.rs": "pub use crate::api::*;", "crates/db/src/api/mod.rs": "mod connection; pub use self::connection::*;",
				"crates/db/src/api/connection.rs": "pub fn get_conn() {}", "crates/app/src/ui/other.rs": "pub fn get_conn() {}"},
			want: "crates/db/src/api/connection.rs::get_conn"},
		{name: "glob inside the caller", source: "fn call() { use crate::b::*; go(); }",
			files: map[string]string{"crates/app/src/b.rs": "pub fn go() {}", "crates/app/src/a.rs": "pub fn go() {}"},
			want:  "crates/app/src/b.rs::go"},
		{name: "glob inside the caller's module", source: "mod tests { use crate::b::*; fn call() { go(); } }",
			files: map[string]string{"crates/app/src/b.rs": "pub fn go() {}", "crates/app/src/a.rs": "pub fn go() {}"},
			want:  "crates/app/src/b.rs::go"},
		{name: "named import wins over a glob", source: "use crate::b::*; use crate::a::go; fn call() { go(); }",
			files: map[string]string{"crates/app/src/b.rs": "pub fn go() {}", "crates/app/src/a.rs": "pub fn go() {}"},
			want:  "crates/app/src/a.rs::go"},
		{name: "aliased import does not shadow a glob", source: "use crate::a::go as stop; use crate::b::*; fn call() { go(); }",
			files: map[string]string{"crates/app/src/b.rs": "pub fn go() {}", "crates/app/src/a.rs": "pub fn go() {}"},
			want:  "crates/app/src/b.rs::go"},
		{name: "own definition wins over a glob", source: "use crate::b::*; fn go() {} fn call() { go(); }",
			files: one("crates/app/src/b.rs", "pub fn go() {}"), want: from + "::go"},
		{name: "glob through an aliased module", source: "use lemon_db::connection as conn; use conn::*; fn call() { get_conn(); }",
			files: map[string]string{"crates/db/src/connection.rs": "pub fn get_conn() {}", "crates/app/src/ui/other.rs": "pub fn get_conn() {}"},
			want:  "crates/db/src/connection.rs::get_conn"},
		{name: "glob through a grouped alias", source: "use crate::{b as bee}; use bee::*; fn call() { go(); }",
			files: map[string]string{"crates/app/src/b.rs": "pub fn go() {}", "crates/app/src/a.rs": "pub fn go() {}"},
			want:  "crates/app/src/b.rs::go"},
		{name: "glob inside the caller beats a glob at the root", source: "use crate::a::*; fn call() { use crate::b::*; go(); }",
			files: map[string]string{"crates/app/src/b.rs": "pub fn go() {}", "crates/app/src/a.rs": "pub fn go() {}"},
			want:  "crates/app/src/b.rs::go"},
		{name: "glob inside the caller without the name falls back to the root", source: "use crate::b::*; fn call() { use crate::c::*; go(); }",
			files: map[string]string{"crates/app/src/b.rs": "pub fn go() {}", "crates/app/src/c.rs": "pub fn other() {}"},
			want:  "crates/app/src/b.rs::go"},
		{name: "public module of another crate", source: "use lemon_db::connection::*; fn call() { get_conn(); }",
			files: map[string]string{"crates/db/src/lib.rs": "pub mod connection;", "crates/db/src/connection.rs": "pub fn get_conn() {}",
				"crates/app/src/ui/other.rs": "pub fn get_conn() {}"}, want: "crates/db/src/connection.rs::get_conn"},
		{name: "function that only the parent module sees", caller: "crates/app/src/ui/mod.rs", source: "mod draw; use draw::*; fn call() { line(); }",
			files: one("crates/app/src/ui/draw.rs", "pub(super) fn line() {}"), want: "crates/app/src/ui/draw.rs::line"},

		{name: "two globs bring different functions", source: "use crate::{a::*, b::*}; fn call() { go(); }",
			files: map[string]string{"crates/app/src/a.rs": "pub fn go() {}", "crates/app/src/b.rs": "pub fn go() {}"}},
		{name: "private function of another crate", source: "use lemon_db::connection::*; fn call() { get_conn(); }",
			files: map[string]string{"crates/db/src/connection.rs": "fn get_conn() {}", "crates/app/src/ui/other.rs": "pub fn get_conn() {}"}},
		{name: "crate-private function of another crate", source: "use lemon_db::connection::*; fn call() { get_conn(); }",
			files: one("crates/db/src/connection.rs", "pub(crate) fn get_conn() {}")},
		{name: "private function of a sibling module", source: "use crate::b::*; fn call() { go(); }",
			files: map[string]string{"crates/app/src/b.rs": "fn go() {}", "crates/app/src/a.rs": "pub fn go() {}"}},
		{name: "glob module has no such function", source: "use lemon_db::connection::*; fn call() { get_conn(); }",
			files: map[string]string{"crates/db/src/connection.rs": "pub fn other() {}", "crates/app/src/ui/other.rs": "pub fn get_conn() {}"}},
		{name: "glob inside another function", source: "fn call() { go(); } fn other() { use crate::b::*; }",
			files: one("crates/app/src/b.rs", "pub fn go() {}")},
		{name: "glob inside another module", source: "fn call() { go(); } mod tests { use crate::b::*; }",
			files: one("crates/app/src/b.rs", "pub fn go() {}")},
		{name: "glob inside another function, multiline", source: "fn call() { go(); }\nfn other() {\n use crate::b::*;\n}",
			files: one("crates/app/src/b.rs", "pub fn go() {}")},
		{name: "glob inside another module, multiline", source: "fn call() { go(); }\nmod tests {\n use crate::b::*;\n}",
			files: one("crates/app/src/b.rs", "pub fn go() {}")},
		{name: "named imports that disagree", source: "use crate::a::open; use crate::b::open; use crate::c::*; fn call() { open(); }",
			files: map[string]string{"crates/app/src/a.rs": "pub fn open() {}", "crates/app/src/b.rs": "pub fn open() {}", "crates/app/src/c.rs": "pub fn open() {}"}},
		{name: "private module of another crate", source: "use lemon_db::connection::*; fn call() { get_conn(); }",
			files: map[string]string{"crates/db/src/lib.rs": "mod connection;", "crates/db/src/connection.rs": "pub fn get_conn() {}",
				"crates/app/src/ui/other.rs": "pub fn get_conn() {}"}},
	} {
		for _, mode := range []string{"whole index", "calling file"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				caller := tc.caller
				if caller == "" {
					caller = from
				}
				files := map[string]string{caller: tc.source}
				saved := []string{caller}
				for path, source := range tc.files {
					files[path] = source
				}
				g, _, _ := extractRustFixture(t, files)
				for dir, library := range map[string]string{"crates/app": "lemon_app", "crates/db": "lemon_db"} {
					g.AddNode(&graph.Node{ID: dir + "/Cargo.toml", Kind: graph.KindFile, Name: "Cargo.toml", FilePath: dir + "/Cargo.toml",
						Language: "toml", Meta: map[string]any{"cargo_library_name": library}})
				}
				if mode == "whole index" {
					New(g).ResolveAll()
				} else {
					New(g).ResolveFilesAndIncoming(saved)
				}
				var e *graph.Edge
				for _, out := range g.GetOutEdges(caller + "::call") {
					if out.Kind == graph.EdgeCalls && out.Meta["rust_macro"] == nil {
						require.Nil(t, e, "one call")
						e = out
					}
				}
				require.NotNil(t, e)
				if tc.want == "" {
					require.True(t, graph.IsUnresolvedTarget(e.To), "bound to %s", e.To)
					return
				}
				require.Equal(t, tc.want, e.To)
				require.Equal(t, graph.OriginASTResolved, e.Origin)
			})
		}
	}
}

// A glob use whose head isn't declared as a module in the file can still stay in the crate.
// Then it says nothing against the only function of the name.
func TestRustGlobUseThatStaysInTheCrate(t *testing.T) {
	const lib, page = "crates/app/src/lib.rs", "crates/app/src/ui/page.rs"
	for _, tc := range []struct{ name, caller, source, file, want string }{
		{"module in a macro", lib, "cfg_net! { mod imp; } use imp::*; fn call() { open(); }", "crates/app/src/imp.rs", "crates/app/src/imp.rs::open"},
		{"module in a macro of a module", "crates/app/src/ui/mod.rs", "cfg_net! { mod imp; } use imp::*; fn call() { open(); }", "crates/app/src/ui/imp.rs", "crates/app/src/ui/imp.rs::open"},
		{"path from the root, as in the 2015 edition", "crates/app/src/a.rs", "use util::*; fn call() { open(); }", "crates/app/src/util.rs", "crates/app/src/util.rs::open"},
		{"module in a macro of a test", "crates/app/tests/a.rs", "cfg_net! { mod imp; } use imp::*; fn call() { open(); }", "crates/app/tests/imp.rs", "crates/app/tests/imp.rs::open"},
		{"module in a macro, no folder of the crate", "main.rs", "cfg_net! { mod imp; } use imp::*; fn call() { open(); }", "imp.rs", "imp.rs::open"},
		{"enum of the file, next to an included file", lib, "pub enum Kind { A } use Kind::*; include!(\"gen.rs\"); fn call() { open(); }", "crates/app/src/gen.rs", "crates/app/src/gen.rs::open"},

		{"library", lib, "use tokio::*; fn call() { open(); }", "crates/app/src/imp.rs", ""},
		{"library that the file is named after", "crates/app/src/tokio.rs", "use tokio::*; fn call() { open(); }", "crates/app/src/imp.rs", ""},
		{"standard library, next to a module of the name", page, "use core::mem::*; fn call() { open(); }", "crates/app/src/ui/page/core.rs", ""},
		{"struct named as a library", lib, "pub struct tokio; use tokio::*; fn call() { open(); }", "crates/app/src/imp.rs", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, map[string]string{tc.caller: tc.source, tc.file: "pub fn open() {}"})
			New(g).ResolveAll()
			got := rustGlobCallTarget(t, g, tc.caller)
			if tc.want == "" {
				require.True(t, graph.IsUnresolvedTarget(got), "bound to %s", got)
				return
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// TestRustGlobUseSwitchesWhenImportChangesOnSave saves the calling file with
// its glob import moved from one module to another: the parked call must
// follow the new import, not the module it used to name.
func TestRustGlobUseSwitchesWhenImportChangesOnSave(t *testing.T) {
	const caller = "crates/app/src/ui/page.rs"
	g, _, _ := extractRustFixture(t, map[string]string{
		caller:                "use crate::a::*; fn call() { go(); }",
		"crates/app/src/a.rs": "pub fn go() {}",
		"crates/app/src/b.rs": "pub fn go() {}",
	})
	New(g).ResolveAll()
	require.Equal(t, "crates/app/src/a.rs::go", rustGlobCallTarget(t, g, caller))

	result, err := languages.NewRustExtractor().Extract(caller, []byte("use crate::b::*; fn call() { go(); }"))
	require.NoError(t, err)
	// The resolved graph retains the import and call edges under the
	// identities the resolver settled on, not the extractor's spellings:
	// remove exactly the edges now present, by their actual endpoints.
	removedImports := 0
	for _, out := range g.GetOutEdges(caller) {
		if out.Kind == graph.EdgeImports && g.RemoveEdge(out.From, out.To, out.Kind) {
			removedImports++
		}
	}
	require.Equal(t, 1, removedImports, "old glob import removed")
	removedCalls := 0
	for _, out := range g.GetOutEdges(caller + "::call") {
		if out.Kind == graph.EdgeCalls && g.RemoveEdge(out.From, out.To, out.Kind) {
			removedCalls++
		}
	}
	require.Equal(t, 1, removedCalls, "old call removed")
	for _, node := range result.Nodes {
		g.AddNode(node)
	}
	for _, edge := range result.Edges {
		g.AddEdge(edge)
	}

	New(g).ResolveFilesAndIncoming([]string{caller})
	require.Equal(t, "crates/app/src/b.rs::go", rustGlobCallTarget(t, g, caller))
}

func addRustGlobManifest(t *testing.T, g graph.Store, file, source string) {
	t.Helper()
	manifest, err := languages.NewTOMLExtractor().Extract(file, []byte(source))
	require.NoError(t, err)
	addRustExtraction(g, manifest)
}

// TestRustGlobUseFollowsCargoManifest: with the caller's manifest indexed,
// its dependency tables decide which crate a glob head names. A renamed
// dependency resolves to the checkout its path names, a same-named sibling
// package does not, and an undeclared head resolves to nothing.
func TestRustGlobUseFollowsCargoManifest(t *testing.T) {
	const caller = "crates/app/src/ui/page.rs"
	const real = "crates/db/src/connection.rs::get_conn"
	for _, tc := range []struct {
		name, source, deps string
		want               string
	}{
		{name: "renamed dependency", source: "use db::connection::*; fn call() { get_conn(); }",
			deps: "db = { package = \"lemon_db\", path = \"../db\" }", want: real},
		{name: "bogus sibling package", source: "use lemon_db::connection::*; fn call() { get_conn(); }",
			deps: "lemon_db = { path = \"../db\" }", want: real},
		{name: "undeclared head", source: "use notdeclared::connection::*; fn call() { get_conn(); }",
			deps: "", want: "unresolved::get_conn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, map[string]string{
				caller:                                 tc.source,
				"crates/db/src/lib.rs":                 "pub mod connection;",
				"crates/db/src/connection.rs":          "pub fn get_conn() {}",
				"crates/otherdb/src/connection.rs":     "pub fn get_conn() {}",
				"crates/notdeclared/src/connection.rs": "pub fn get_conn() {}",
			})
			addRustGlobManifest(t, g, "crates/app/Cargo.toml", "[package]\nname = \"lemon_app\"\n[dependencies]\n"+tc.deps+"\n")
			addRustGlobManifest(t, g, "crates/db/Cargo.toml", "[package]\nname = \"lemon_db\"\n")
			addRustGlobManifest(t, g, "crates/otherdb/Cargo.toml", "[package]\nname = \"lemon_db\"\n")
			addRustGlobManifest(t, g, "crates/notdeclared/Cargo.toml", "[package]\nname = \"notdeclared\"\n")
			New(g).ResolveAll()
			require.Equal(t, tc.want, rustGlobCallTarget(t, g, caller))
		})
	}
}

func rustGlobCallTarget(t *testing.T, g graph.Store, callerFile string) string {
	t.Helper()
	var e *graph.Edge
	for _, out := range g.GetOutEdges(callerFile + "::call") {
		if out.Kind == graph.EdgeCalls && out.Meta["rust_macro"] == nil {
			require.Nil(t, e, "one call")
			e = out
		}
	}
	require.NotNil(t, e)
	return e.To
}
