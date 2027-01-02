package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustParentGlobBindsRootFunction(t *testing.T) {
	const caller = "demo/src/tests/mod.rs::exercise"
	const target = "demo/src/lib.rs::recover"
	for _, tc := range []struct {
		name, root, child, main string
		want                    bool
	}{
		{"declared child", "#[cfg(test)] mod tests; fn recover() {}", "use super::*; fn exercise() { recover(); }", "", true},
		{"path override", "#[path = \"elsewhere.rs\"] mod tests; fn recover() {}", "use super::*; fn exercise() { recover(); }", "", false},
		{"second crate declares the module", "mod tests; fn recover() {}", "use super::*; fn exercise() { recover(); }", "mod tests; fn recover() {}", false},
		{"inline module is not the parent file", "mod tests {} fn recover() {}", "use super::*; fn exercise() { recover(); }", "", false},
		{"conditional duplicate modules", "#[cfg(test)] mod tests; #[cfg(not(test))] #[path = \"elsewhere.rs\"] mod tests; fn recover() {}", "use super::*; fn exercise() { recover(); }", "", false},
		{"named import wins", "mod tests; fn recover() {}", "use super::*; use external::recover; fn exercise() { recover(); }", "", false},
		{"grouped import", "mod tests; fn recover() {}", "use super::*; use external::{self, body::{Body, Bytes as Raw}, /* later */ response}; fn exercise() { recover(); }", "", true},
		{"grouped import wins", "mod tests; fn recover() {}", "use super::*; use external::{other, inner::{recover}}; fn exercise() { recover(); }", "", false},
		{"grouped import wins under its new name", "mod tests; fn recover() {}", "use super::*; use external::{restore as recover}; fn exercise() { recover(); }", "", false},
		{"competing glob in a group", "mod tests; fn recover() {}", "use super::*; use external::{other, inner::*}; fn exercise() { recover(); }", "", false},
		{"competing glob", "mod tests; fn recover() {}", "use super::*; use external::*; fn exercise() { recover(); }", "", false},
		{"lexical local wins", "mod tests; fn recover() {}", "use super::*; fn exercise(recover: impl FnOnce()) { recover(); }", "", false},
		{"parent function is not at module root", "mod tests; mod nested { pub fn recover() {} }", "use super::*; fn exercise() { recover(); }", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"demo/src/lib.rs": tc.root, "demo/src/tests/mod.rs": tc.child, "demo/src/decoy.rs": "pub fn recover() {}"}
			if tc.main != "" {
				files["demo/src/main.rs"] = tc.main
			}
			g, _, _ := extractRustFixture(t, files)
			New(g).ResolveAll()
			if tc.want {
				requireEdge(t, g, caller, target, graph.EdgeCalls, "an explicit super glob imports the declared parent's function")
				return
			}
			for _, e := range g.GetOutEdges(caller) {
				if e.Kind == graph.EdgeCalls {
					require.NotEqual(t, target, e.To)
				}
			}
		})
	}
}
