package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A call that nothing proves goes to the one declaration of its name, as a
// guess, unless something says that another one is meant.
func TestRustCallByNameOnly(t *testing.T) {
	const cell = "pub struct Cell;\nimpl Cell {\n    pub fn turn(&self) {}\n    pub fn push(&self) {}\n}\n"
	for _, tc := range []struct {
		name  string
		files map[string]string
		to    string // the end of the target's id, or "" while the call is open
	}{
		{"one method of the name", map[string]string{"src/cell.rs": cell, "src/user.rs": "pub fn go() {\n    cells()[0].turn();\n}\n"}, "src/cell.rs::Cell.turn"},
		{"two types have it", map[string]string{"src/cell.rs": cell, "src/other.rs": "pub struct Other;\nimpl Other {\n    pub fn turn(&self) {}\n}\n", "src/user.rs": "pub fn go() {\n    cells()[0].turn();\n}\n"}, ""},
		{"only a function has it", map[string]string{"src/cell.rs": "pub fn turn() {}\n", "src/user.rs": "pub fn go() {\n    cells()[0].turn();\n}\n"}, ""},
		{"a name of the standard library", map[string]string{"src/cell.rs": cell, "src/user.rs": "pub fn go() {\n    cells()[0].push();\n}\n"}, ""},
		{"a type of a test", map[string]string{"tests/cell.rs": cell, "src/user.rs": "pub fn go() {\n    cells()[0].turn();\n}\n"}, ""},
		{"a receiver of another library's type", map[string]string{"src/cell.rs": cell, "src/user.rs": "use regex::Regex;\npub fn go() {\n    Regex::new(\"a\").turn();\n}\n"}, ""},
		{"a glob of a module without the type", map[string]string{"src/cell.rs": cell, "src/far.rs": "pub fn far() {}\n", "src/user.rs": "use crate::far::*;\npub fn go() {\n    Cell::turn(&c);\n}\n"}, ""},
		{"a glob that goes on to another module", map[string]string{"src/cell.rs": cell, "src/far.rs": "pub use made::up::*;\n", "src/user.rs": "use crate::far::*;\npub fn go() {\n    Cell::turn(&c);\n}\n"}, "src/cell.rs::Cell.turn"},
		{"a glob from outside", map[string]string{"src/cell.rs": cell, "src/user.rs": "use gtk::*;\npub fn go() {\n    Cell::turn(&c);\n}\n"}, ""},
		{"an own type that lacks the method", map[string]string{"src/cell.rs": cell, "src/user.rs": "pub struct Held(crate::cell::Cell);\nimpl std::ops::Deref for Held {\n    type Target = crate::cell::Cell;\n    fn deref(&self) -> &crate::cell::Cell { &self.0 }\n}\npub fn go(held: &Held) {\n    held.turn();\n}\n"}, "src/cell.rs::Cell.turn"},
		{"a type of another library that is not known here", map[string]string{"src/cell.rs": cell, "src/user.rs": "use gtk::Wheel;\npub fn go(wheel: &Wheel) {\n    wheel.turn();\n}\n"}, ""},
		{"a shared pointer", map[string]string{"src/cell.rs": cell, "src/user.rs": "use std::sync::Arc;\npub fn go(held: Arc<dyn std::any::Any>) {\n    held.turn();\n}\n"}, "src/cell.rs::Cell.turn"},
		{"an imported type that its file does not have", map[string]string{"src/cell.rs": cell, "src/far.rs": "pub fn far() {}\nimpl Far {\n    odd! {}\n}\n", "src/user.rs": "use crate::far::Cell;\npub fn go() {\n    Cell::turn(&c);\n}\n"}, ""},
		{"an imported type that a macro of its file can have", map[string]string{"src/cell.rs": cell, "src/far.rs": "cfg_rt! {\n    pub use crate::cell::Cell;\n}\n", "src/user.rs": "use crate::far::Cell;\npub fn go() {\n    Cell::turn(&c);\n}\n"}, "src/cell.rs::Cell.turn"},
		{"a trait beside the macro that derives it", map[string]string{"src/cell.rs": "pub trait Cell {\n    fn turn(&self) {}\n}\n", "src/lib.rs": "pub mod cell;\npub mod user;\n", "src/far.rs": "#[proc_macro_derive(Cell)]\npub fn derive(input: TokenStream) -> TokenStream { input }\n", "src/user.rs": "use crate::far::Cell;\npub fn go() {\n    Cell::turn(&c);\n}\n"}, "src/cell.rs::Cell.turn"},
		{"a written path that leads nowhere", map[string]string{"src/cell.rs": cell, "src/user.rs": "pub fn go() {\n    gtk::Cell::turn(&c);\n}\n"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, tc.files)
			New(g).ResolveAll()
			ResolveRustScopeCalls(g)
			var to string
			for _, e := range g.GetOutEdges("src/user.rs::go") {
				if e.Kind == graph.EdgeCalls && e.Line == lastRustCallLine(tc.files["src/user.rs"]) && !graph.IsUnresolvedTarget(e.To) && g.GetNode(e.To) != nil {
					to = e.To
					require.Equal(t, graph.OriginASTInferred, e.Origin, "a guess says so")
				}
			}
			require.Equal(t, tc.to, to)
		})
	}
}

// lastRustCallLine is the line above the closing brace of the last function.
func lastRustCallLine(source string) int {
	lines := 0
	for _, c := range source {
		if c == '\n' {
			lines++
		}
	}
	return lines - 1
}
