package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRustDispatchDeclaredIntegrationModules(t *testing.T) {
	const caller = "demo/tests/exercise.rs"
	const helper = "demo/tests/support.rs"
	const types = `pub struct Record;
impl Record { pub fn inspect(&self) {} }
pub struct Job;
impl Job { pub fn submit(&mut self) {} }`
	for _, tc := range []struct {
		name, root, other, nested string
		want                      bool
	}{
		{"declared siblings", "mod exercise; mod support;", "", "", true},
		{"missing module", "mod exercise;", "", "", false},
		{"separate tests", "mod exercise;", "mod support;", "", false},
		{"shared caller", "mod exercise; mod support;", "mod exercise;", "", false},
		{"redirected module", `mod exercise; #[path = "other.rs"] mod support;`, "", "", false},
		{"two module files", "mod exercise; mod support;", "", "pub struct Other;", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"demo/tests/suite.rs": tc.root,
				"demo/src/support.rs": types,
				helper:                types,
				caller: `use crate::support::{Job, Record};
probe!(example, |record: Record, mut job: Job| {
    record.inspect();
    job.submit();
});`,
			}
			if tc.other != "" {
				files["demo/tests/another.rs"] = tc.other
			}
			if tc.nested != "" {
				files["demo/tests/support/mod.rs"] = tc.nested
			}
			g := buildRustGraph(t, files)
			New(g).ResolveAll()
			NewCrossRepo(g).ResolveAll()
			ResolveRustScopeCalls(g)
			targets := callTargetsFromRust(g, caller)
			if tc.want {
				require.Contains(t, targets, helper+"::Record.inspect")
				require.Contains(t, targets, helper+"::Job.submit")
			} else {
				require.Contains(t, targets, "unresolved::*.inspect")
				require.Contains(t, targets, "unresolved::*.submit")
			}
		})
	}
}

func TestRustDispatchNonstandardBinaryRoot(t *testing.T) {
	const caller = "apps/tool/options/parse.rs"
	const options = "apps/tool/options/mod.rs"
	const types = `mod parse;
enum Value { Switch }
impl Value { fn enabled(self) -> bool { true } }`
	g := buildRustGraph(t, map[string]string{
		"apps/tool/main.rs":         "mod options;",
		"apps/other/main.rs":        "mod options;",
		"apps/other/options/mod.rs": types,
		"src/options/mod.rs":        types,
		options:                     types,
		caller: `use crate::options::Value;
fn parse(value: Value) -> bool { value.enabled() }`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	require.Equal(t, []string{options + "::Value.enabled"}, callTargetsFromRust(g, caller+"::parse"))
}

func TestRustDispatchInlineNamedImports(t *testing.T) {
	const caller = "demo/src/engine/glue.rs"
	const helper = `pub(crate) struct Harness;
impl Harness {
    pub(crate) fn new() -> Self { Harness }
    pub(crate) fn check(&self) {}
}`
	g := buildRustGraph(t, map[string]string{
		"demo/src/lib.rs":        "mod engine; mod tools; mod alternate;",
		"demo/src/engine/mod.rs": "mod glue;",
		"demo/src/tools.rs":      helper,
		"demo/src/alternate.rs":  helper,
		caller: `use crate::alternate::Harness;
#[cfg(test)]
mod tests {
    use crate::{
        tools::{Harness, self},
    };
    use super::*;
    fn exercise() { Harness::new().check(); }
}
mod sibling {
    fn no_import() { Harness::new().check(); }
}
mod competing {
    use crate::tools::Harness;
    use crate::alternate::Harness;
    fn ambiguous() { Harness::new().check(); }
}
fn outer() { Harness::new().check(); }`,
	})
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	ResolveRustScopeCalls(g)
	ResolveFactoryChains(g)
	require.ElementsMatch(t, []string{"demo/src/tools.rs::Harness.new", "demo/src/tools.rs::Harness.check"}, callTargetsFromRust(g, caller+"::exercise"))
	require.ElementsMatch(t, []string{"demo/src/alternate.rs::Harness.new", "demo/src/alternate.rs::Harness.check"}, callTargetsFromRust(g, caller+"::outer"))
	for _, name := range []string{"no_import", "ambiguous"} {
		require.ElementsMatch(t, []string{"unresolved::new", "unresolved::*.check"}, callTargetsFromRust(g, caller+"::"+name))
	}
}
