package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A selector call on a self-rooted field-access receiver
// (`self.config.line_term.as_byte()`) binds by walking the declared field
// types from the enclosing impl type down the chain: Searcher.config ->
// Config, Config.line_term -> LineTerminator, then LineTerminator.as_byte.
func TestRustScope_FieldReceiverWalk(t *testing.T) {
	g := buildRustGraph(t, map[string]string{
		"lib.rs": `
struct LineTerminator { b: u8 }
impl LineTerminator {
    fn as_byte(&self) -> u8 { self.b }
}

struct Config { line_term: LineTerminator }

struct Searcher { config: Config }
impl Searcher {
    fn run(&self) -> u8 {
        self.config.line_term.as_byte()
    }
}
`,
	})
	ResolveRustScopeCalls(g)
	targets := callTargetsFromRust(g, "lib.rs::Searcher.run")
	require.Contains(t, targets, "lib.rs::LineTerminator.as_byte")
}

func TestRustScope_SelfFieldDoesNotGuessCallerOwner(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": `
use std::sync::Arc;
trait Lifecycle { fn recover(&self); }
struct Engine { lifecycle: Arc<dyn Lifecycle>, helper: Helper }
struct Helper;
impl Helper { fn recover(&self) {} }
impl Engine {
    fn recover(&self) { self.lifecycle.recover(); }
    fn recover_via_helper(&self) { self.helper.recover(); }
    fn recover_directly(&self) { self.recover(); }
}
`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	const lib = "demo/src/lib.rs::"
	require.Equal(t, []string{"unresolved::rust_self_field/self.lifecycle.recover"}, callTargetsFromRust(g, lib+"Engine.recover"))
	require.Contains(t, callTargetsFromRust(g, lib+"Engine.recover_via_helper"), lib+"Helper.recover")
	require.Contains(t, callTargetsFromRust(g, lib+"Engine.recover_directly"), lib+"Engine.recover")
}
