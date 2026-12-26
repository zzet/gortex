package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustCallScopeSurvivesWorkspaceResolution(t *testing.T) {
	const file = "policy/tests/archive.rs"
	for _, mode := range []string{"full", "incremental"} {
		t.Run(mode, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, map[string]string{
				"application/src/lib.rs": `
struct Ledger;
impl Ledger { fn new() -> Self { Self } }
struct Book;
impl Book { fn procedure(&self) {} }
struct Mandates;
impl Mandates { fn control(&self) {} }
fn construct() -> Ledger { Ledger::new() }
`,
				"policy/tests/common/mod.rs": `
pub fn procedure() {}
pub fn control() {}
pub fn prepare() {}
`,
				"policy/tests/other.rs": `fn prepare() {}`,
				file: `
use std::sync::Arc;
mod common;
use common::*;
struct Registry;
impl Registry {
    fn publish(&self) { Arc::new(1); }
}
fn bare() { procedure(); }
fn qualified() { common::procedure(); }
fn fixture() { common::control(); }
fn ambiguous() { prepare(); }
fn ambiguous_path() { common::prepare(); }
fn local() {}
fn call_local() { self::local(); }
`,
				"application/src/other.rs": `fn local() {}`,
			})
			r, cr := New(g), NewCrossRepo(g)
			if mode == "full" {
				r.ResolveAll()
				cr.ResolveAll()
			} else {
				files := []string{file, "application/src/lib.rs"}
				r.ResolveFilesAndIncoming(files)
				cr.ResolveFilesAndIncoming(files)
			}
			ResolveRustScopeCalls(g)
			require.Equal(t, []string{"unresolved::new"}, callTargetsFromRust(g, file+"::Registry.publish"))
			require.Equal(t, []string{"application/src/lib.rs::Ledger.new"}, callTargetsFromRust(g, "application/src/lib.rs::construct"))
			require.Equal(t, []string{"policy/tests/common/mod.rs::procedure"}, callTargetsFromRust(g, file+"::qualified"))
			require.Equal(t, []string{"policy/tests/common/mod.rs::control"}, callTargetsFromRust(g, file+"::fixture"))
			require.Equal(t, []string{file + "::local"}, callTargetsFromRust(g, file+"::call_local"))
			// The bare call follows the glob import of common; the
			// qualified path has no such proof and stays unresolved.
			require.Equal(t, []string{"policy/tests/common/mod.rs::prepare"}, callTargetsFromRust(g, file+"::ambiguous"))
			require.Equal(t, []string{"unresolved::prepare"}, callTargetsFromRust(g, file+"::ambiguous_path"))
			bare := callTargetsFromRust(g, file+"::bare")
			require.Len(t, bare, 1)
			require.Contains(t, []string{"policy/tests/common/mod.rs::procedure", "unresolved::procedure"}, bare[0])
		})
	}
}

func TestRustBareCallWithoutHelperStaysUnresolved(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"app/lib.rs": `struct Book; impl Book { fn procedure(&self) {} }`,
		"tests/policy.rs": `use external::procedure;
fn fixture() { procedure(); }`,
	})
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	ResolveRustScopeCalls(g)
	require.Equal(t, []string{"unresolved::procedure"}, callTargetsFromRust(g, "tests/policy.rs::fixture"))
}

func TestRustLocalCallableDoesNotUseTheGlobalFunctionName(t *testing.T) {
	const file = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{file: `pub struct DeadlineSocket;
impl DeadlineSocket { pub fn read(&self) -> u8 { 7 } }
fn read() -> u8 { 5 }
fn wrapper(read: impl FnOnce() -> u8) -> u8 {
    read()
}
fn local() -> u8 {
    let read = || 11;
    read()
}
fn pattern_local() -> u8 {
    let (read, _) = (|| 1, 0);
    read()
}
fn initializer() -> u8 { let read = read(); read }
fn after_block() -> u8 { { let read = || 1; } read() }
fn free_function() -> u8 { read() }
fn typed_member(socket: &DeadlineSocket) -> u8 { socket.read() }`})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	for _, name := range []string{"wrapper", "local", "pattern_local"} {
		fn := requireRustNode(t, g, name, file, graph.KindFunction)
		seen := false
		for _, e := range g.GetOutEdges(fn.ID) {
			if e.Kind != graph.EdgeCalls {
				continue
			}
			require.True(t, graph.IsUnresolvedTarget(e.To), "%s calls a local value, not %s", name, e.To)
			seen = true
		}
		require.True(t, seen, "retain the source call on the local callable")
	}
	for _, name := range []string{"free_function", "initializer", "after_block"} {
		fn := requireRustNode(t, g, name, file, graph.KindFunction)
		requireEdge(t, g, fn.ID, file+"::read", graph.EdgeCalls, "an unshadowed free function still binds")
	}
	fn := requireRustNode(t, g, "typed_member", file, graph.KindFunction)
	requireEdge(t, g, fn.ID, file+"::DeadlineSocket.read", graph.EdgeCalls, "a typed selector still binds")
}
