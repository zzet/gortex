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
struct Engine<'a> { lifecycle: Arc<dyn Lifecycle>, helper: Helper, borrowed: &'a dyn Lifecycle }
struct Helper;
impl Helper { fn recover(&self) {} }
impl Engine<'_> {
    fn recover(&self) {
        self
            .lifecycle
            .recover();
    }
    fn recover_borrowed(&self) { self.borrowed.recover(); }
    fn recover_via_helper(&self) { self.helper.recover(); }
    fn recover_directly(&self) { self.recover(); }
}
`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	const lib = "demo/src/lib.rs::"
	require.Contains(t, callTargetsFromRust(g, lib+"Engine<'_>.recover"), lib+"Lifecycle.recover")
	require.Contains(t, callTargetsFromRust(g, lib+"Engine<'_>.recover_via_helper"), lib+"Helper.recover")
	require.Contains(t, callTargetsFromRust(g, lib+"Engine<'_>.recover_directly"), lib+"Engine<'_>.recover")
	require.Contains(t, callTargetsFromRust(g, lib+"Engine<'_>.recover_borrowed"), lib+"Lifecycle.recover")
}

func TestRustScope_BorrowedTraitFieldRefusesCompetingDispatch(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": `
trait Lifecycle { fn recover(&self); }
trait Wrapper { fn recover(self); }
impl Wrapper for &dyn Lifecycle { fn recover(self) {} }
struct Engine<'a> { borrowed: &'a dyn Lifecycle }
impl Engine<'_> { fn recover(&self) { self.borrowed.recover(); } }
`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	require.Equal(t, []string{"unresolved::rust_self_field/self.borrowed.recover"}, callTargetsFromRust(g, "demo/src/lib.rs::Engine<'_>.recover"))
}

func TestRustScope_ArcTraitFieldLinksToTraitDeclaration(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{
		"demo/src/lib.rs": `
use std::sync::Arc;
trait Lifecycle { fn recover(&self); }
struct Engine { lifecycle: Arc<dyn Lifecycle> }
impl Engine {
    fn recover(&self) { self.lifecycle.recover(); }
    fn recover_multiline(&self) {
        self
            .lifecycle
            .recover();
    }
}
`,
	})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	const lib = "demo/src/lib.rs::"
	require.Contains(t, callTargetsFromRust(g, lib+"Engine.recover"), lib+"Lifecycle.recover")
	require.Contains(t, callTargetsFromRust(g, lib+"Engine.recover_multiline"), lib+"Lifecycle.recover")
}

func TestRustScope_ArcTraitFieldRefusesConflicts(t *testing.T) {
	const traitLink = "demo/src/lib.rs::Lifecycle.recover"
	t.Run("arc clone is not the local trait", func(t *testing.T) {
		g, _, _ := extractRustFixture(t, map[string]string{"demo/src/lib.rs": `
use std::sync::Arc;
trait Lifecycle { fn recover(&self); }
impl Lifecycle for Arc<dyn Lifecycle> { fn recover(&self) {} }
struct Engine { lifecycle: Arc<dyn Lifecycle> }
impl Engine { fn recover(&self) { let _c = self.lifecycle.clone(); } }`})
		New(g).ResolveAll()
		ResolveRustScopeCalls(g)
		targets := callTargetsFromRust(g, "demo/src/lib.rs::Engine.recover")
		require.Equal(t, []string{"unresolved::rust_self_field/self.lifecycle.clone"}, targets)
	})
	t.Run("arc inherent get_mut stays unresolved", func(t *testing.T) {
		g, _, _ := extractRustFixture(t, map[string]string{"demo/src/lib.rs": `
use std::sync::Arc;
trait Lifecycle { fn recover(&self); }
struct Engine { lifecycle: Arc<dyn Lifecycle> }
impl Engine { fn recover(&self) { let _ = self.lifecycle.get_mut(); } }`})
		New(g).ResolveAll()
		ResolveRustScopeCalls(g)
		targets := callTargetsFromRust(g, "demo/src/lib.rs::Engine.recover")
		require.Equal(t, []string{"unresolved::rust_self_field/self.lifecycle.get_mut"}, targets)
	})
	t.Run("competing impl on dyn remains unresolved", func(t *testing.T) {
		g, _, _ := extractRustFixture(t, map[string]string{"demo/src/lib.rs": `
use std::sync::Arc;
trait Lifecycle { fn recover(&self); }
trait Wrapper { fn recover(&self); }
impl Wrapper for dyn Lifecycle { fn recover(&self) {} }
struct Engine { lifecycle: Arc<dyn Lifecycle> }
impl Engine { fn recover(&self) { self.lifecycle.recover(); } }`})
		New(g).ResolveAll()
		ResolveRustScopeCalls(g)
		targets := callTargetsFromRust(g, "demo/src/lib.rs::Engine.recover")
		require.NotContains(t, targets, traitLink)
	})
	t.Run("by-value wrapper wins before deref", func(t *testing.T) {
		g, _, _ := extractRustFixture(t, map[string]string{"demo/src/lib.rs": `
use std::sync::Arc;
trait Lifecycle { fn recover(&self); }
trait Wrapper { fn recover(self); }
impl Wrapper for Arc<dyn Lifecycle> { fn recover(self) {} }
struct Engine { lifecycle: Arc<dyn Lifecycle> }
impl Engine { fn recover(&self) { self.lifecycle.recover(); } }`})
		New(g).ResolveAll()
		ResolveRustScopeCalls(g)
		targets := callTargetsFromRust(g, "demo/src/lib.rs::Engine.recover")
		require.NotContains(t, targets, traitLink)
	})
	t.Run("arc with extra bound is ambiguous", func(t *testing.T) {
		g, _, _ := extractRustFixture(t, map[string]string{"demo/src/lib.rs": `
use std::sync::Arc;
trait Lifecycle { fn recover(&self); }
trait SyncMarker {}
struct Engine { lifecycle: Arc<dyn Lifecycle + SyncMarker> }
impl Engine { fn recover(&self) { self.lifecycle.recover(); } }`})
		New(g).ResolveAll()
		ResolveRustScopeCalls(g)
		targets := callTargetsFromRust(g, "demo/src/lib.rs::Engine.recover")
		require.NotContains(t, targets, traitLink)
	})
}
