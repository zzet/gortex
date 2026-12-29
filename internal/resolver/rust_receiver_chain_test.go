package resolver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func rustReceiverChainGraph(t *testing.T, files map[string]string) graph.Store {
	t.Helper()
	g, _, _ := extractRustFixture(t, files)
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	return g
}

func rustAnyCallTarget(g graph.Store, suffix string) []string {
	var out []string
	for e := range g.EdgesByKind(graph.EdgeCalls) {
		if e != nil && strings.HasSuffix(e.To, suffix) {
			out = append(out, e.To)
		}
	}
	return out
}

func TestRustReceiverChain_SameNameRecordPattern(t *testing.T) {
	const file = "crates/nu-cmd-extra/src/extra/formats/to/html/mod.rs"
	g := rustReceiverChainGraph(t, map[string]string{file: `pub struct Record;
pub enum Value { Record { val: Record }, Empty }
impl Record { pub fn render(&self) {} }
impl Value { pub fn render(&self) {} }
pub fn html(row: &Value) {
    if let Value::Record { val: row, .. } = row {
        row.render();
    } else {
        row.render();
    }
}`})
	got := map[int]string{}
	for _, edge := range g.GetOutEdges(file + "::html") {
		if edge.Kind == graph.EdgeCalls {
			got[edge.Line] = edge.To
		}
	}
	require.Equal(t, file+"::Record.render", got[7])
	require.Equal(t, file+"::Value.render", got[9])
}

func TestRustReceiverChainLongBuilder(t *testing.T) {
	const file = "app/src/lib.rs"
	const body = `struct Builder;
impl Builder {
    fn new() -> Self { Builder }
    fn configure(&mut self) -> &mut Self { self }
    fn change(&mut self) -> Other { Other }
    fn finish(&self) {}
}
struct Other;
impl Other { fn finish(&self) {} }
fn make() -> Result<Builder, ()> { Ok(Builder) }
`
	steps := strings.Repeat(".configure()", 24)
	g := rustReceiverChainGraph(t, map[string]string{file: body +
		"fn direct() { Builder::new()" + steps + ".finish(); }\n" +
		"fn stored() { let mut b = Builder::new(); b" + steps + ".change().finish(); }\n" +
		"fn fallible() -> Result<(), ()> { make()?.finish(); Ok(()) }\n"})
	for caller, owner := range map[string]string{"direct": "Builder", "stored": "Other", "fallible": "Builder"} {
		var got []string
		for _, target := range callTargetsFromRust(g, file+"::"+caller) {
			if strings.HasSuffix(target, ".finish") {
				got = append(got, target)
			}
		}
		require.Equal(t, []string{file + "::" + owner + ".finish"}, got, caller)
	}
}

// A `ref err` Box field binding auto-derefs to the inherent method, but
// the same binding's clone() is Box::clone, never the inner trait impl.
func TestRustReceiverChain_BoxFieldDerefNotClone(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub enum Error { WithPath { err: Box<Error> } }
impl Clone for Error {
    fn clone(&self) -> Error { todo!() }
}
impl Error {
    pub fn is_partial(&self) -> bool {
        match *self {
            Error::WithPath { ref err, .. } => err.is_partial() && err.clone().is_partial(),
        }
    }
}`,
	})
	from := "src/lib.rs::Error.is_partial"
	targets := callTargetsFromRust(g, from)
	require.Contains(t, targets, "src/lib.rs::Error.is_partial")
	// err.clone() must not be credited to Error's trait clone impl.
	assert.NotContains(t, targets, "src/lib.rs::Error.clone")
}

// Some(x) over a trait-bound call unwraps the declared Option<&ByteSet>.
func TestRustReceiverChain_IfLetTraitOption(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub struct ByteSet;
impl ByteSet { pub fn contains(&self, b: u8) -> bool { true } }
pub trait Matcher { fn non_matching_bytes(&self) -> Option<&ByteSet>; }
pub struct Core<M> { matcher: M }
impl<M: Matcher> Core<M> {
    fn f(&self) -> bool {
        if let Some(x) = self.matcher.non_matching_bytes() { x.contains(1) } else { false }
    }
}`,
	})
	require.Contains(t, callTargetsFromRust(g, "src/lib.rs::Core<M>.f"), "src/lib.rs::ByteSet.contains")
}

// `?` unwraps the declared Result<T, E> to T for the next hop, and
// unwrap_err reads E from the producer's verbatim Result return.
func TestRustReceiverChain_TryAndUnwrapErr(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub struct WalkBuilder;
impl WalkBuilder { pub fn build_parallel(&self) -> bool { true } }
pub struct Args;
impl Args { pub fn walk_builder(&self) -> Result<WalkBuilder, String> { todo!() } }
pub struct InvalidPatternError;
impl InvalidPatternError { pub fn valid_up_to(&self) -> usize { 3 } }
pub fn pattern_from_bytes(p: &[u8]) -> Result<&str, InvalidPatternError> { todo!() }
pub fn f(args: &Args) -> Result<bool, String> {
    let err = pattern_from_bytes(b"x").unwrap_err();
    let _ = err.valid_up_to();
    args.walk_builder()?.build_parallel()
}`,
	})
	targets := callTargetsFromRust(g, "src/lib.rs::f")
	require.Contains(t, targets, "src/lib.rs::WalkBuilder.build_parallel")
	require.Contains(t, targets, "src/lib.rs::InvalidPatternError.valid_up_to")
}

// A for binding over &[Glob] via iter().enumerate() types the element;
// a same-named typed parameter shadowed by a byte-slice loop does not.
func TestRustReceiverChain_ForSliceElementAndShadow(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub struct Glob;
impl Glob { pub fn regex(&self) -> String { String::new() } }
pub fn f(pats: &[Glob]) { for (i, p) in pats.iter().enumerate() { p.regex(); } }
pub fn g(p: Glob, xs: &[u8]) { for p in xs { p.regex(); } }`,
	})
	require.Contains(t, callTargetsFromRust(g, "src/lib.rs::f"), "src/lib.rs::Glob.regex")
	requireRustOnlyNamed(t, g, "src/lib.rs::g", "src/lib.rs::Glob.regex")
}

// self.config.binary walks qualified field identities, so the searcher
// Config (not the same-named line_buffer Config) supplies BinaryDetection.
func TestRustReceiverChain_FieldIdentityDuplicateConfig(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub mod line_buffer; pub mod searcher;`,
		"src/line_buffer.rs": `pub struct BinaryDetection;
impl BinaryDetection { pub fn other(&self) -> bool { false } }
pub struct Config { pub binary: BinaryDetection }`,
		"src/searcher/mod.rs": `pub mod core;
pub struct BinaryDetection;
impl BinaryDetection { pub fn quit_byte(&self) -> Option<u8> { None } }
pub struct Config { pub binary: BinaryDetection }`,
		"src/searcher/core.rs": `use crate::searcher::Config;
pub struct Core { config: Config }
impl Core {
    pub fn f(&self) -> bool { self.config.binary.quit_byte().is_some() }
}`,
	})
	require.Contains(t, callTargetsFromRust(g, "src/searcher/core.rs::Core.f"), "src/searcher/mod.rs::BinaryDetection.quit_byte")
}

// A macro-local let produced by dir.command() carries TestCommand to
// later uses, including inside a nested eqnice!-style macro; an untyped
// root in a second macro stays uncredited.
func TestRustReceiverChain_MacroDirCommand(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"tests/tests.rs": `mod util; mod feature;`,
		"tests/util.rs": `pub struct Dir;
impl Dir { pub fn command(&self) -> TestCommand { TestCommand } }
pub struct TestCommand;
impl TestCommand {
    pub fn args(&mut self, a: &[&str]) {}
    pub fn stdout(&self) -> String { String::new() }
}`,
		"tests/feature.rs": `use crate::util::{Dir, TestCommand};
macro_rules! check { ($e:expr) => { $e }; }
pub fn positive() {
    rgtest!(t1, |dir: Dir, mut cmd: TestCommand| {
        let mut cmd = dir.command();
        cmd.args(&["-e", "foo"]);
        check!(cmd.stdout());
    });
}
pub fn negative() {
    rgtest!(t2, |dir, mut cmd: TestCommand| {
        let mut cmd = dir.command();
        cmd.args(&["-e", "foo"]);
    });
}`,
	})
	args := rustAnyCallTarget(g, "TestCommand.args")
	stdout := rustAnyCallTarget(g, "TestCommand.stdout")
	assert.Len(t, args, 1, "only the typed-root macro let may credit TestCommand.args")
	assert.Len(t, stdout, 1)
}

// Auto-deref is credited only through std Box/Arc to inherent methods:
// a custom wrapper with the same shape, and a same-named variant field
// of a different declared type, must not reach the inner method.
func TestRustReceiverChain_WrapperAndVariantNegatives(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub struct Glob;
impl Glob { pub fn regex(&self) -> String { String::new() } }
pub struct Wrap<T>(pub T);
pub enum Kind {
    Boxed { item: Box<Glob> },
    Arcced { item: std::sync::Arc<Glob> },
    Wrapped { item: Wrap<Glob> },
    Globbed { err: String },
}
impl Kind {
    pub fn boxed(&self) -> String {
        match self { Kind::Boxed { ref item } => item.regex(), _ => String::new() }
    }
    pub fn arced(&self) -> String {
        match self { Kind::Arcced { ref item } => item.regex(), _ => String::new() }
    }
    pub fn wrapped(&self) -> String {
        match self { Kind::Wrapped { ref item } => item.regex(), _ => String::new() }
    }
    pub fn globbed(&self) -> bool {
        match self { Kind::Globbed { ref err } => err.is_empty(), _ => false }
    }
}`,
	})
	require.Contains(t, callTargetsFromRust(g, "src/lib.rs::Kind.boxed"), "src/lib.rs::Glob.regex")
	require.Contains(t, callTargetsFromRust(g, "src/lib.rs::Kind.arced"), "src/lib.rs::Glob.regex")
	assert.NotContains(t, callTargetsFromRust(g, "src/lib.rs::Kind.wrapped"), "src/lib.rs::Glob.regex")
}

// The same enum reuses a field name with different declared types per
// variant: only the Box<Error> variant may auto-deref to Error methods,
// and a shadowed binding inside the arm loses the pattern evidence.
func TestRustReceiverChain_UnrelatedVariantField(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub enum Error {
    WithPath { err: Box<Error> },
    Glob { err: String },
}
impl Error {
    pub fn is_partial(&self) -> bool {
        match *self {
            Error::WithPath { ref err, .. } => err.is_partial(),
            Error::Glob { ref err, .. } => err.is_partial(),
        }
    }
    pub fn shadowed(&self, mystery: u8) -> bool {
        match *self {
            Error::WithPath { ref err, .. } => { let err = mystery; err.is_partial() }
            _ => false,
        }
    }
}`,
	})
	count := 0
	for _, to := range callTargetsFromRust(g, "src/lib.rs::Error.is_partial") {
		if to == "src/lib.rs::Error.is_partial" {
			count++
		}
	}
	assert.Equal(t, 1, count, "only the Box variant may credit Error.is_partial")
	requireRustOnlyNamed(t, g, "src/lib.rs::Error.shadowed", "src/lib.rs::Error.is_partial")
}

// Custom Option/Result-shaped enums and unknown iterator adapters do
// not unwrap or type elements by name similarity.
func TestRustReceiverChain_CustomWrapperAndUnknownAdapter(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub struct Glob;
impl Glob { pub fn regex(&self) -> String { String::new() } }
pub enum MyOption<T> { Some(T), None }
pub enum MyResult<T, E> { Ok(T), Err(E) }
pub fn pattern_from_bytes(p: &[u8]) -> MyResult<&str, Glob> { todo!() }
pub fn make() -> MyOption<Glob> { todo!() }
pub fn f(pats: &[Glob]) {
    if let MyOption::Some(x) = make() { x.regex(); }
    let err = pattern_from_bytes(b"x").unwrap_err();
    err.regex();
    for p in pats.iter().map(|q| q) { p.regex(); }
}`,
	})
	requireRustOnlyNamed(t, g, "src/lib.rs::f", "src/lib.rs::Glob.regex")
}

// requireRustOnlyNamed checks that nothing about the receiver proves a call.
// The name alone may link it, and the link says so.
func requireRustOnlyNamed(t *testing.T, g graph.Store, from, to string) {
	t.Helper()
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls && e.To == to {
			require.Equal(t, graph.OriginASTInferred, e.Origin, "%s: %v", from, e.Meta)
		}
	}
}

// A bare factory in a child inline module reaches the file-root factory
// only through that module's own use (super::* or super::name). An
// unimported sibling stays open. An explicit import from another file
// must use that factory's return type, never the file-root homonym.
func TestRustReceiverChain_FreeRootScopeGate(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub struct ErrT;
impl ErrT { pub fn valid_up_to(&self) -> usize { 3 } }
pub fn pattern_from_bytes(p: &[u8]) -> Result<&str, ErrT> { todo!() }
mod tests {
    use super::*;
    pub fn bytes_star() { let err = pattern_from_bytes(b"x").unwrap_err(); err.valid_up_to(); }
}
mod explicit {
    use super::pattern_from_bytes;
    pub fn bytes_explicit() { let err = pattern_from_bytes(b"x").unwrap_err(); err.valid_up_to(); }
}
mod sneaky {
    pub fn bytes_sneaky() { let err = pattern_from_bytes(b"x").unwrap_err(); err.valid_up_to(); }
}
mod decoy_factory;
mod decoy {
    use crate::decoy_factory::pattern_from_bytes;
    pub fn bytes_decoy() { let err = pattern_from_bytes(b"x").unwrap_err(); err.valid_up_to(); }
}`,
		"src/decoy_factory.rs": `pub struct OtherErr;
impl OtherErr { pub fn valid_up_to(&self) -> usize { 9 } }
pub fn pattern_from_bytes(p: &[u8]) -> Result<&str, OtherErr> { todo!() }`,
	})
	for _, from := range []string{"src/lib.rs::bytes_star", "src/lib.rs::bytes_explicit"} {
		require.Contains(t, callTargetsFromRust(g, from), "src/lib.rs::ErrT.valid_up_to", from)
	}
	sneaky := callTargetsFromRust(g, "src/lib.rs::bytes_sneaky")
	assert.NotContains(t, sneaky, "src/lib.rs::ErrT.valid_up_to")
	assert.NotContains(t, sneaky, "src/decoy_factory.rs::OtherErr.valid_up_to")
	decoy := callTargetsFromRust(g, "src/lib.rs::bytes_decoy")
	assert.NotContains(t, decoy, "src/lib.rs::ErrT.valid_up_to")
	assert.Contains(t, decoy, "src/decoy_factory.rs::OtherErr.valid_up_to")
}

// Lifetimes and generics on the owner, Matcher bound on the impl, and
// the contains() call nested in a further if in the Some consequence.
func TestRustReceiverChain_IfLetTraitOptionLifetimes(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub struct ByteSet;
impl ByteSet { pub fn contains(&self, b: u8) -> bool { true } }
pub trait Matcher { fn non_matching_bytes(&self) -> Option<&ByteSet>; }
pub struct Config { pub line_term: u8 }
pub struct Core<'s, M: 's, S> { config: &'s Config, matcher: M, sink: S }
impl<'s, M: Matcher, S> Core<'s, M, S> {
    fn f(&self) -> bool {
        if let Some(non_matching) = self.matcher.non_matching_bytes() {
            if non_matching.contains(self.config.line_term) {
                return true;
            }
        }
        false
    }
}`,
	})
	require.Contains(t, callTargetsFromRust(g, "src/lib.rs::Core<'s, M, S>.f"), "src/lib.rs::ByteSet.contains")
}

// anyhow::Result<T> alias return spelling.
func TestRustReceiverChain_TryAnyhowAlias(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub mod anyhow { pub type Result<T> = std::result::Result<T, String>; }
pub struct WalkBuilder;
impl WalkBuilder { pub fn build_parallel(&self) -> bool { true } }
pub struct Args;
impl Args { pub fn walk_builder(&self) -> anyhow::Result<WalkBuilder> { todo!() } }
pub fn f(args: &Args) -> anyhow::Result<bool> { args.walk_builder()?.build_parallel() }`,
	})
	require.Contains(t, callTargetsFromRust(g, "src/lib.rs::f"), "src/lib.rs::WalkBuilder.build_parallel")
}

// #[cfg(test)] mod tests with use super::*, unwrap_err binding, and an
// assert_eq! macro around the terminal call.
func TestRustReceiverChain_UnwrapErrInTestModuleMacro(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub struct InvalidPatternError;
impl InvalidPatternError { pub fn valid_up_to(&self) -> usize { 3 } }
pub fn pattern_from_bytes(p: &[u8]) -> Result<&str, InvalidPatternError> { todo!() }
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn bytes() {
        let pat = b"abc";
        let err = pattern_from_bytes(pat).unwrap_err();
        assert_eq!(3, err.valid_up_to());
    }
}`,
	})
	require.Contains(t, callTargetsFromRust(g, "src/lib.rs::bytes"), "src/lib.rs::InvalidPatternError.valid_up_to")
}

// Lifetime-carrying &'s Config fields and generic owners, with
// duplicate Config identities in one crate.
func TestRustReceiverChain_FieldIdentityLifetimes(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"src/lib.rs": `pub mod line_buffer; pub mod searcher;`,
		"src/line_buffer.rs": `pub struct BinaryDetection;
impl BinaryDetection { pub fn other(&self) -> bool { false } }
pub struct Config { pub binary: BinaryDetection }`,
		"src/searcher/mod.rs": `pub mod core; pub mod glue;
pub struct BinaryDetection;
impl BinaryDetection { pub fn quit_byte(&self) -> Option<u8> { None } }
pub struct Config { pub binary: BinaryDetection }`,
		"src/searcher/core.rs": `use crate::line_buffer::BinaryDetection;
use crate::searcher::Config;
pub struct Core<'s, M, S> { config: &'s Config, matcher: M, sink: S }
impl<'s, M, S> Core<'s, M, S> {
    pub fn detect_binary(&self) -> bool { self.config.binary.quit_byte().is_some() }
}`,
		"src/searcher/glue.rs": `use crate::searcher::Config;
pub struct ReadByLine<'s, M, R, S> { config: &'s Config, core: M, rdr: R, sink: S }
impl<'s, M, R, S> ReadByLine<'s, M, R, S> {
    fn should_binary_quit(&self) -> bool { self.config.binary.quit_byte().is_some() }
}`,
	})
	require.Contains(t, callTargetsFromRust(g, "src/searcher/core.rs::Core<'s, M, S>.detect_binary"), "src/searcher/mod.rs::BinaryDetection.quit_byte")
	require.Contains(t, callTargetsFromRust(g, "src/searcher/glue.rs::ReadByLine<'s, M, R, S>.should_binary_quit"), "src/searcher/mod.rs::BinaryDetection.quit_byte")
}

// rgtest! at file top level (caller is the file node), eqnice! nested
// inside the closure body.
func TestRustReceiverChain_MacroDirCommandTopLevel(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"tests/tests.rs": `mod util; mod feature;`,
		"tests/util.rs": `pub struct Dir;
impl Dir { pub fn command(&self) -> TestCommand { TestCommand } }
pub struct TestCommand;
impl TestCommand {
    pub fn args(&mut self, a: &[&str]) {}
    pub fn stdout(&self) -> String { String::new() }
}`,
		"tests/feature.rs": `use crate::util::{Dir, TestCommand};
rgtest!(t1, |dir: Dir, mut cmd: TestCommand| {
    let mut cmd = dir.command();
    cmd.args(&["-e", "foo"]);
    eqnice!(expected, cmd.stdout());
});`,
	})
	assert.Len(t, rustAnyCallTarget(g, "TestCommand.args"), 1)
	assert.Len(t, rustAnyCallTarget(g, "TestCommand.stdout"), 1)
}

// Identical Config/BinaryDetection names in two crates: the alpha
// caller's binary field has no quit_byte, and the beta type's method
// must not be reached across the crate boundary. The beta caller's
// own chain (same-crate identity) still resolves.
func TestRustReceiverChain_FieldIdentityCrossCrateNegative(t *testing.T) {
	g := rustReceiverChainGraph(t, map[string]string{
		"crates/alpha/src/lib.rs": `pub mod model;
pub struct Core { config: model::Config }
impl Core {
    pub fn detect(&self) -> bool { self.config.binary.quit_byte().is_some() }
}`,
		"crates/alpha/src/model.rs": `pub struct BinaryDetection;
impl BinaryDetection { pub fn other(&self) -> bool { false } }
pub struct Config { pub binary: BinaryDetection }`,
		"crates/beta/src/lib.rs": `pub mod model;
pub struct Core { config: model::Config }
impl Core {
    pub fn detect(&self) -> bool { self.config.binary.quit_byte().is_some() }
}`,
		"crates/beta/src/model.rs": `pub struct BinaryDetection;
impl BinaryDetection { pub fn quit_byte(&self) -> Option<u8> { None } }
pub struct Config { pub binary: BinaryDetection }`,
	})
	alpha := callTargetsFromRust(g, "crates/alpha/src/lib.rs::Core.detect")
	assert.NotContains(t, alpha, "crates/beta/src/model.rs::BinaryDetection.quit_byte")
	for _, to := range alpha {
		assert.False(t, strings.HasSuffix(to, "BinaryDetection.quit_byte"), "cross-crate credit: %s", to)
	}
	require.Contains(t, callTargetsFromRust(g, "crates/beta/src/lib.rs::Core.detect"), "crates/beta/src/model.rs::BinaryDetection.quit_byte")
}
