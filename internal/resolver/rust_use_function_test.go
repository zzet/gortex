package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustUseLeadsToTheFunction(t *testing.T) {
	const from = "crates/app/src/ui/page.rs"
	one := func(path, source string) map[string]string { return map[string]string{path: source} }
	for _, tc := range []struct {
		name, caller, source string
		files                map[string]string
		want                 string
		open                 bool
	}{
		{name: "module of another crate", source: "use lemon_db::connection::get_conn; fn call() { get_conn(); }",
			files: one("crates/db/src/connection.rs", "pub fn get_conn() {}"), want: "crates/db/src/connection.rs::get_conn"},
		{name: "in a group, second function", source: "use lemon_db::{connection::{self, get_conn}, Pool}; fn call() { get_conn(); }",
			files: map[string]string{"crates/db/src/connection.rs": "pub fn get_conn() {}", "crates/app/src/ui/other.rs": "pub fn get_conn() {}"},
			want:  "crates/db/src/connection.rs::get_conn"},
		{name: "module of the own crate", source: "use crate::draw::overlay::overlaid; fn call() { overlaid(); }",
			files: one("crates/app/src/draw/overlay.rs", "pub fn overlaid() {}"), want: "crates/app/src/draw/overlay.rs::overlaid"},
		{name: "parent module", source: "use super::super::draw::line; fn call() { line(); }",
			files: map[string]string{"crates/app/src/draw/mod.rs": "pub fn line() {}", "crates/app/src/ui/line.rs": "pub fn line() {}"},
			want:  "crates/app/src/draw/mod.rs::line"},
		{name: "library of the same package", caller: "crates/app/src/main.rs", source: "use lemon_app::start; fn call() { start(); }",
			files: map[string]string{"crates/app/src/lib.rs": "pub fn start() {}", "crates/db/src/lib.rs": "pub fn start() {}"},
			want:  "crates/app/src/lib.rs::start"},
		{name: "child module", caller: "crates/app/src/lib.rs", source: "mod draw; use draw::line; fn call() { line(); }",
			files: map[string]string{"crates/app/src/draw.rs": "pub fn line() {}", "crates/app/src/ui/draw.rs": "pub fn line() {}"},
			want:  "crates/app/src/draw.rs::line"},

		{name: "re-exported by another crate", source: "use lemon_db::get_conn; fn call() { get_conn(); }",
			files: map[string]string{"crates/db/src/lib.rs": "mod connection; pub use connection::get_conn;", "crates/db/src/connection.rs": "pub fn get_conn() {}",
				"crates/app/src/ui/other.rs": "pub fn get_conn() {}"}, want: "crates/db/src/connection.rs::get_conn"},
		{name: "re-exported twice, by globs", source: "use lemon_db::prelude::get_conn; fn call() { get_conn(); }",
			files: map[string]string{"crates/db/src/prelude.rs": "pub use crate::api::*;", "crates/db/src/api/mod.rs": "mod connection; pub use self::connection::*;",
				"crates/db/src/api/connection.rs": "pub fn get_conn() {}"}, want: "crates/db/src/api/connection.rs::get_conn"},
		{name: "re-exported from a library", source: "use crate::random; fn call() { random(); }",
			files: map[string]string{"crates/app/src/lib.rs": "mod helper; pub use rand::random;", "crates/app/src/helper.rs": "pub fn random() {}"}},
		{name: "re-exported from a library, next to a glob", source: "use crate::random; fn call() { random(); }",
			files: map[string]string{"crates/app/src/lib.rs": "mod helper; pub use helper::*; pub use rand::random;", "crates/app/src/helper.rs": "pub fn random() {}"}},
		{name: "not re-exported here", source: "use crate::prelude::go; fn call() { go(); }",
			files: map[string]string{"crates/app/src/prelude.rs": "pub use rand::prelude::*;", "crates/app/src/helper.rs": "pub fn go() {}"}},
		{name: "modules that re-export each other", source: "use crate::a::go; fn call() { go(); }",
			files: map[string]string{"crates/app/src/a.rs": "pub use crate::b::*;", "crates/app/src/b.rs": "pub use crate::a::*;", "crates/app/src/c.rs": "pub fn go() {}"}},

		{name: "re-exported from two modules", source: "use crate::go; fn call() { go(); }",
			files: map[string]string{"crates/app/src/lib.rs": "#[cfg(a)] pub use a::go; #[cfg(b)] pub use b::go;", "crates/app/src/a.rs": "pub fn go() {}",
				"crates/app/src/b.rs": "pub fn go() {}"}},

		{name: "call with a type", source: "use crate::a::go; fn call() { go::<u8>(); }",
			files: map[string]string{"crates/app/src/a.rs": "pub fn go<T>() {}", "crates/db/src/a.rs": "pub fn go<T>() {}"}, want: "crates/app/src/a.rs::go"},
		{name: "call with a type whose result nothing is known about", source: "use crate::a::go; fn call() { unsafe { go::<u8>() }; }",
			files: one("crates/app/src/a.rs", "pub fn go<T>() {}"), want: "crates/app/src/a.rs::go"},
		{name: "call in a macro", source: "use crate::a::go; fn call() { shown!(go(1)); }",
			files: map[string]string{"crates/app/src/a.rs": "pub fn go(n: u8) {}", "crates/db/src/a.rs": "pub fn go(n: u8) {}"}, want: "crates/app/src/a.rs::go"},
		{name: "call in a macro, hidden by a local", source: "use crate::a::go; fn call() { let go = |n: u8| n; shown!(go(1)); }", files: one("crates/app/src/a.rs", "pub fn go(n: u8) {}")},

		{name: "module of the tests", caller: "crates/app/tests/search/mod.rs", source: "use crate::common::go; fn call() { go(); }",
			files: map[string]string{"crates/app/tests/common/mod.rs": "pub fn go() {}", "crates/db/tests/common/mod.rs": "pub fn go() {}"},
			want:  "crates/app/tests/common/mod.rs::go"},
		{name: "module of one test file", caller: "tests/search.rs", source: "mod common; use common::go; fn call() { go(); }",
			files: map[string]string{"tests/common.rs": "pub fn go() {}", "src/common.rs": "pub fn go() {}"}, want: "tests/common.rs::go"},
		{name: "test in a folder of its own", caller: "tests/all/main.rs", source: "mod common; use crate::common::go; fn call() { go(); }",
			files: map[string]string{"tests/all/common.rs": "pub fn go() {}", "tests/common.rs": "pub fn go() {}"}, want: "tests/all/common.rs::go"},
		{name: "test of the library", caller: "crates/app/tests/start.rs", source: "use lemon_app::start; fn call() { start(); }",
			files: map[string]string{"crates/app/src/lib.rs": "pub fn start() {}", "crates/db/src/lib.rs": "pub fn start() {}"}, want: "crates/app/src/lib.rs::start"},
		{name: "build script", caller: "crates/app/build.rs", source: "use lemon_db::connection::go; fn call() { go(); }",
			files: map[string]string{"crates/db/src/connection.rs": "pub fn go() {}", "crates/app/src/connection.rs": "pub fn go() {}"}, want: "crates/db/src/connection.rs::go"},
		{name: "build script, not the module of the library", caller: "crates/app/build.rs", source: "use crate::common::go; fn call() { go(); }", files: one("crates/app/src/common.rs", "pub fn go() {}")},
		{name: "test, not the module of the library", caller: "tests/search.rs", source: "use crate::common::go; fn call() { go(); }", files: one("src/common.rs", "pub fn go() {}")},
		{name: "program next to the library", caller: "src/bin/tool.rs", source: "use crate::common::go; fn call() { go(); }", files: one("src/common.rs", "pub fn go() {}")},

		{name: "use inside the module of the caller", source: "mod tests { use super::super::draw::line; fn call() { line(); } }",
			files: map[string]string{"crates/app/src/ui/page/draw.rs": "pub fn line() {}", "crates/app/src/ui/draw.rs": "pub fn line() {}"},
			want:  "crates/app/src/ui/draw.rs::line"},
		{name: "another one re-exported by an inline module", source: "use crate::go;\nfn call() { go(); }",
			files: map[string]string{"crates/app/src/lib.rs": "pub mod a;\npub mod b;\npub use a::go;\npub mod prelude { pub use crate::b::go; }", "crates/app/src/a.rs": "pub fn go() {}", "crates/app/src/b.rs": "pub fn go() {}"}, want: "crates/app/src/a.rs::go"},
		{name: "use of the file, module that takes all of it", source: "use crate::a::go;\nmod tests {\n use super::*;\n fn call() { go(); }\n}",
			files: map[string]string{"crates/app/src/a.rs": "pub fn go() {}", "crates/app/src/b.rs": "pub fn go() {}"}, want: "crates/app/src/a.rs::go"},
		{name: "use of the file, module that takes all of it in a group", source: "use crate::a::go;\nmod tests {\n use super::{self, *};\n fn call() { go(); }\n}",
			files: map[string]string{"crates/app/src/a.rs": "pub fn go() {}", "crates/app/src/b.rs": "pub fn go() {}"}, want: "crates/app/src/a.rs::go"},
		{name: "use of the file, module that takes all of the next one", source: "use crate::a::go;\nmod b {}\nmod tests {\n use super::b::*;\n fn call() { go(); }\n}",
			files: map[string]string{"crates/app/src/a.rs": "pub fn go() {}", "crates/app/src/b.rs": "pub fn go() {}"}},
		{name: "use of the file, module that doesn't see it", source: "use crate::a::go;\nmod tests {\n use crate::b::*;\n fn call() { go(); }\n}",
			files: map[string]string{"crates/app/src/a.rs": "pub fn go() {}", "crates/app/src/b.rs": "pub fn go() {}"}, want: "crates/app/src/b.rs::go"},
		{name: "use inside the caller", source: "use crate::a::go; fn call() { use crate::b::go; go(); }",
			files: map[string]string{"crates/app/src/a.rs": "pub fn go() {}", "crates/app/src/b.rs": "pub fn go() {}"}, want: "crates/app/src/b.rs::go"},
		{name: "use inside another module", source: "use crate::b::*;\nfn call() { go(); }\nmod tests {\n use crate::a::go;\n}",
			files: map[string]string{"crates/app/src/a.rs": "pub fn go() {}", "crates/app/src/b.rs": "pub fn go() {}"}, want: "crates/app/src/b.rs::go"},
		{name: "use inside another function", source: "use crate::b::*;\nfn call() { go(); }\nfn other() {\n use crate::a::go;\n}",
			files: map[string]string{"crates/app/src/a.rs": "pub fn go() {}", "crates/app/src/b.rs": "pub fn go() {}"}, want: "crates/app/src/b.rs::go"},
		{name: "function in another module of the file", source: "use crate::a::go; fn call() { go(); } mod inner { pub fn go() {} }",
			files: one("crates/app/src/a.rs", "pub fn go() {}"), want: "crates/app/src/a.rs::go"},
		{name: "function of the test file, from a module in it", caller: "tests/search.rs", source: "fn go() {}\nmod inner {\n use super::go;\n fn call() { go(); }\n}",
			files: one("tests/start.rs", "fn go() {}"), want: "tests/search.rs::go"},
		{name: "crate without a source folder", caller: "core/flags/defs.rs", source: "use crate::flags::parse::go; fn call() { go(); }",
			files: one("core/flags/parse.rs", "pub fn go() {}"), want: "core/flags/parse.rs::go"},

		{name: "standard library", source: "use std::mem::swap; fn call() { swap(); }", files: one("crates/app/src/mem.rs", "pub fn swap() {}")},
		{name: "library", source: "use serde_json::from_str; fn call() { from_str(); }", files: one("crates/db/src/json.rs", "pub fn from_str() {}")},
		{name: "function of another crate", source: "use crate::json::from_str; fn call() { from_str(); }", files: one("crates/db/src/json.rs", "pub fn from_str() {}")},
		{name: "parameter hides it", source: "use crate::draw::line; fn call(line: impl Fn()) { line(); }", files: one("crates/app/src/draw.rs", "pub fn line() {}")},
		{name: "imports disagree", source: "#[cfg(unix)] use crate::unix::open; #[cfg(windows)] use crate::windows::open; fn call() { open(); }",
			files: map[string]string{"crates/app/src/unix.rs": "pub fn open() {}", "crates/app/src/windows.rs": "pub fn open() {}"}},
		{name: "one per platform", source: "use crate::path::open; fn call() { open(); }",
			files: one("crates/app/src/path.rs", "#[cfg(unix)] pub fn open() {}\n#[cfg(windows)] pub fn open() {}"), want: "crates/app/src/path.rs::open", open: true},
		{name: "one per platform, in an inline module", source: "use crate::path::sys::open; fn call() { open(); }",
			files: one("crates/app/src/path.rs", "pub mod sys {\n #[cfg(unix)] pub fn open() {}\n #[cfg(windows)] pub fn open() {}\n}"), want: "crates/app/src/path.rs::open", open: true},
		{name: "one per platform, re-exported", source: "use crate::open; fn call() { open(); }",
			files: map[string]string{"crates/app/src/lib.rs": "mod path; pub use path::open;", "crates/app/src/path.rs": "#[cfg(unix)] pub fn open() {}\n#[cfg(windows)] pub fn open() {}"}, want: "crates/app/src/path.rs::open", open: true},
		{name: "one per platform, in another crate only", source: "use std::fs::open; fn call() { open(); }",
			files: one("crates/app/src/fs.rs", "#[cfg(unix)] pub fn open() {}\n#[cfg(windows)] pub fn open() {}")},
		{name: "function inside a function", source: "use crate::draw::line; fn call() { line(); }", files: one("crates/app/src/draw.rs", "pub fn outer() { fn line() {} }")},
		{name: "another name", source: "use crate::draw::line as stroke; fn call() { stroke(); }",
			files: map[string]string{"crates/app/src/draw.rs": "pub fn line() {}", "crates/db/src/draw.rs": "pub fn stroke() {}"}},
	} {
		for _, mode := range []string{"whole index", "calling file", "file of the function"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				caller := tc.caller
				if caller == "" {
					caller = from
				}
				files := map[string]string{caller: tc.source}
				saved := []string{caller}
				for path, source := range tc.files {
					files[path] = source
					if mode == "file of the function" {
						saved = append(saved, path)
					}
				}
				if mode == "file of the function" {
					saved = saved[1:]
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
				if tc.open {
					require.Empty(t, e.Origin, "open which one is meant")
					return
				}
				require.Equal(t, graph.OriginASTResolved, e.Origin)
			})
		}
	}
}
