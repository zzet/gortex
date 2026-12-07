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

func TestRustScope_ArcTraitFieldRefusesBlanketDispatch(t *testing.T) {
	for _, tc := range []struct{ name, imports, extension string }{
		{"blanket method", "", "trait Ext { fn recover(&self); } impl<T: ?Sized> Ext for T { fn recover(&self) {} }"},
		{"default blanket method", "", "trait Ext { fn recover(&self) {} } impl<T: ?Sized> Ext for T {}"},
		{"external extension", "use other::Ext;", ""},
		{"external ordinary name", "use other::Methods;", ""},
		{"aliased external ordinary name", "use other::{Methods as Behavior};", ""},
		{"comment in grouped external import", "use other::{/* } */ Methods};", ""},
		{"opaque crate re-export", "use crate::bridge::Methods;", "mod bridge { pub use other::Methods; }"},
		{"anonymous import", "use other::Methods as _;", ""},
		{"glob import", "use other::{Something, nested::*};", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, map[string]string{"demo/src/lib.rs": "use std::sync::Arc;\n" + tc.imports + "\n" + tc.extension + `
trait Lifecycle { fn recover(&self); }
struct Engine { lifecycle: Arc<dyn Lifecycle> }
impl Engine { fn run(&self) { self.lifecycle.recover(); } }`})
			New(g).ResolveAll()
			ResolveRustScopeCalls(g)
			require.Equal(t, []string{"unresolved::rust_self_field/self.lifecycle.recover"}, callTargetsFromRust(g, "demo/src/lib.rs::Engine.run"))
		})
	}
}

func TestRustScope_BorrowedTraitFieldRefusesMutableObjects(t *testing.T) {
	g, _, _ := extractRustFixture(t, map[string]string{"demo/src/lib.rs": `
trait Lifecycle { fn recover(&self); }
struct Engine<'a> { elided: &'static mut dyn Lifecycle, explicit: &'a mut dyn Lifecycle }
struct Elided { field: &mut dyn Lifecycle }
impl Elided { fn run(&mut self) { self.field.recover(); } }
impl Engine<'_> {
    fn elided(&mut self) { self.elided.recover(); }
    fn explicit(&mut self) { self.explicit.recover(); }
}`})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	const lib = "demo/src/lib.rs::"
	require.Equal(t, []string{"unresolved::rust_self_field/self.field.recover"}, callTargetsFromRust(g, lib+"Elided.run"))
	require.Equal(t, []string{"unresolved::rust_self_field/self.elided.recover"}, callTargetsFromRust(g, lib+"Engine<'_>.elided"))
	require.Equal(t, []string{"unresolved::rust_self_field/self.explicit.recover"}, callTargetsFromRust(g, lib+"Engine<'_>.explicit"))
}

func TestRustScope_ArcTraitFieldRefusesStandardMethods(t *testing.T) {
	for _, name := range []string{"as_ref", "borrow", "source", "description", "cause", "max", "min", "clamp"} {
		t.Run(name, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, map[string]string{"demo/src/lib.rs": `
use std::sync::Arc;
trait Lifecycle { fn ` + name + `(&self); }
struct Engine { lifecycle: Arc<dyn Lifecycle> }
impl Engine { fn run(&self) { self.lifecycle.` + name + `(); } }`})
			New(g).ResolveAll()
			ResolveRustScopeCalls(g)
			require.Equal(t, []string{"unresolved::rust_self_field/self.lifecycle." + name}, callTargetsFromRust(g, "demo/src/lib.rs::Engine.run"))
		})
	}
}

func TestRustScope_ArcTraitFieldWrapperAndBounds(t *testing.T) {
	for _, tc := range []struct {
		name, imports, field string
		linked               bool
	}{
		{"standard auto traits", "use std::sync::Arc;", "Arc<dyn Lifecycle + Send + Sync>", true},
		{"qualified standard auto traits", "", "std::sync::Arc<dyn Lifecycle+std::marker::Send+::core::marker::Sync>", true},
		{"explicit Arc alias", "use std::sync::Arc as Shared;", "Shared<dyn Lifecycle>", true},
		{"Rc called Arc", "use std::rc::Rc as Arc;", "Arc<dyn Lifecycle>", false},
		{"shadowable auto trait name", "use std::sync::Arc; trait Send {}", "Arc<dyn Lifecycle + Send>", false},
		{"unknown wrapper", "", "Arc<dyn Lifecycle>", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, map[string]string{"demo/src/lib.rs": tc.imports + `
trait Lifecycle { fn recover(&self); }
struct Engine { lifecycle: ` + tc.field + ` }
impl Engine { fn run(&self) { self.lifecycle.recover(); } }`})
			New(g).ResolveAll()
			ResolveRustScopeCalls(g)
			want := "unresolved::rust_self_field/self.lifecycle.recover"
			if tc.linked {
				want = "demo/src/lib.rs::Lifecycle.recover"
			}
			require.Equal(t, []string{want}, callTargetsFromRust(g, "demo/src/lib.rs::Engine.run"))
		})
	}
}

func TestRustScope_ArcTraitFieldDistinguishesImportedDefaultImpl(t *testing.T) {
	const (
		concrete   = "struct Other; impl ExtensionLike for Other {}"
		linked     = "demo/src/lib.rs::Lifecycle.recover"
		unresolved = "unresolved::rust_self_field/self.lifecycle.recover"
	)
	for _, tc := range []struct{ name, module, impl, want string }{
		{"concrete", "mod extension;", concrete, linked},
		{"blanket", "mod extension;", "impl<T: ?Sized> ExtensionLike for T {}", unresolved},
		{"on Arc", "mod extension;", "use std::sync::Arc as Shared; impl ExtensionLike for Shared<dyn crate::Lifecycle> {}", unresolved},
		{"redirected module", `#[path = "bridge.rs"] mod extension;`, concrete, unresolved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := extractRustFixture(t, map[string]string{
				"demo/src/extension.rs": "pub trait ExtensionLike { fn recover(&self) {} }\n" + tc.impl,
				"demo/src/bridge.rs":    "pub use other::Methods as ExtensionLike;",
				"demo/src/lib.rs": tc.module + `
use crate::extension::ExtensionLike as Visible;
use std::sync::Arc;
trait Lifecycle { fn recover(&self); }
struct Engine { lifecycle: Arc<dyn Lifecycle> }
impl Engine { fn run(&self) { self.lifecycle.recover(); } }`,
			})
			New(g).ResolveAll()
			ResolveRustScopeCalls(g)
			require.Equal(t, []string{tc.want}, callTargetsFromRust(g, "demo/src/lib.rs::Engine.run"))
		})
	}
}
