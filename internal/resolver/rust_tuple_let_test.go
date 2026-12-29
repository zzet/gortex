package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// `let (mut app, _) = open();` gives each name the type at its place in the
// tuple that the call returns.
func TestRustTupleLetGivesEachNameItsType(t *testing.T) {
	const types = "pub struct App;\nimpl App {\n    pub fn new() -> App { App }\n    pub fn step(&self) {}\n}\n" +
		"pub struct Page;\nimpl Page {\n    pub fn new() -> Page { Page }\n    pub fn step(&self) {}\n}\n" +
		"pub fn open() -> (App, Page) { (App, Page) }\n" +
		"pub fn wrapped() -> (Option<App>, Page) { (None, Page) }\n" +
		"pub fn single() -> App { App }\n"
	for _, tc := range []struct{ name, body, to string }{
		{"the first", "let (app, _page) = open();\n    app.step();", "src/types.rs::App.step"},
		{"the first, changeable", "let (mut app, _) = open();\n    app.step();", "src/types.rs::App.step"},
		{"the second", "let (_, page) = open();\n    page.step();", "src/types.rs::Page.step"},
		{"a value inside a wrapper", "let (app, _) = wrapped();\n    app.unwrap().step();", "src/types.rs::App.step"},
		{"a written tuple", "let (app, page) = (App::new(), Page::new());\n    page.step();", "src/types.rs::Page.step"},
		{"a written type", "let (app, page): (App, Page) = todo!();\n    page.step();", "src/types.rs::Page.step"},
		{"a place behind an open one", "let (.., page) = open();\n    page.step();", ""},
		{"no tuple", "let (app, _) = single();\n    app.step();", ""},
		{"a later plain binding", "let (app, _) = open();\n    let app = Page::new();\n    app.step();", "src/types.rs::Page.step"},
		{"a later tuple", "let app = Page::new();\n    let (app, _) = open();\n    app.step();", "src/types.rs::App.step"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := "use crate::types::*;\npub fn go() {\n    " + tc.body + "\n}\n"
			g, _, _ := extractRustFixture(t, map[string]string{"src/types.rs": types, "src/user.rs": user})
			New(g).ResolveAll()
			ResolveRustScopeCalls(g)
			var to string
			for _, e := range g.GetOutEdges("src/user.rs::go") {
				if e.Kind == graph.EdgeCalls && e.Line == lastRustCallLine(user) && !graph.IsUnresolvedTarget(e.To) && g.GetNode(e.To) != nil {
					to = e.To
				}
			}
			require.Equal(t, tc.to, to)
		})
	}
}
