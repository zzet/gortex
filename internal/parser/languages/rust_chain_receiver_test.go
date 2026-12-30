package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func rustCallEdge(t *testing.T, src, suffix string) *graph.Edge {
	t.Helper()
	e := NewRustExtractor()
	result, err := e.Extract("app.rs", []byte(src))
	require.NoError(t, err)
	for _, c := range edgesOfKind(result.Edges, graph.EdgeCalls) {
		if len(c.To) >= len(suffix) && c.To[len(c.To)-len(suffix):] == suffix {
			return c
		}
	}
	t.Fatalf("no call edge ending in %q", suffix)
	return nil
}

// `ref err` in a variant struct pattern binds the declared field; the
// chain records that field hop from the scrutinee (*self).
func TestRustChainReceiver_BoxVariantFieldPattern(t *testing.T) {
	src := `pub enum Error { WithPath { err: Box<Error> } }
impl Error {
    pub fn is_partial(&self) -> bool {
        match *self {
            Error::WithPath { ref err, .. } => err.is_partial(),
        }
    }
}`
	c := rustCallEdge(t, src, ".is_partial")
	assert.Equal(t, "self.err#field:WithPath", c.Meta["rust_recv_expr"])
	assert.Equal(t, "Error", c.Meta["rust_chain_root"])
}

func TestRustChainReceiver_SameNamePattern(t *testing.T) {
	for _, keyword := range []string{"if", "while"} {
		t.Run(keyword, func(t *testing.T) {
			src := `fn render(row: &Value) {
    ` + keyword + ` let Value::Record { val: row, .. } = row {
        row.columns();
    }
}`
			call := rustCallEdge(t, src, ".columns")
			require.Equal(t, "row.val#field:Record", call.Meta["rust_recv_expr"])
			require.Equal(t, "Value", call.Meta["rust_chain_root"])
		})
	}
}

func TestRustChainReceiver_PatternInitializerAndElseUseOuterBinding(t *testing.T) {
	const src = `fn render(row: &Value) {
    if let Some(row) = row.as_record() {
        row.columns();
    } else {
        row.describe();
    }
    for row in row.items() {
        row.display();
    }
}`
	for _, method := range []string{".as_record", ".describe", ".items"} {
		require.Equal(t, "Value", rustCallEdge(t, src, method).Meta["receiver_type"], method)
	}
	require.Equal(t, "row.as_record?", rustCallEdge(t, src, ".columns").Meta["rust_recv_expr"])
}

// if-let over a trait-bound field call: Some(...) unwraps the declared
// Option return, recorded as a `?` marker on the producing hop.
func TestRustChainReceiver_IfLetSomeTraitCall(t *testing.T) {
	src := `struct Core<M> { matcher: M }
impl<M> Core<M> {
    fn f(&self) {
        if let Some(x) = self.matcher.non_matching_bytes() { x.contains(1); }
    }
}`
	c := rustCallEdge(t, src, ".contains")
	assert.Equal(t, "self.matcher#field.non_matching_bytes?", c.Meta["rust_recv_expr"])
}

// `?` on a Result-returning call records the try unwrap.
func TestRustChainReceiver_TryOperator(t *testing.T) {
	src := `struct Args;
impl Args { fn walk_builder(&self) -> Result<WalkBuilder, String> { todo!() } }
struct WalkBuilder;
impl WalkBuilder { fn build_parallel(&self) -> bool { true } }
fn f(args: &Args) -> Result<bool, String> { args.walk_builder()?.build_parallel() }`
	c := rustCallEdge(t, src, ".build_parallel")
	assert.Equal(t, "args.walk_builder?", c.Meta["rust_recv_expr"])
	assert.Equal(t, "Args", c.Meta["rust_chain_root"])
}

// unwrap_err stays a named hop; the resolver reads the error type from
// the producer's declared Result<T, E>.
func TestRustChainReceiver_UnwrapErr(t *testing.T) {
	src := `struct InvalidPatternError;
impl InvalidPatternError { fn valid_up_to(&self) -> usize { 3 } }
fn pattern_from_bytes(p: &[u8]) -> Result<&str, InvalidPatternError> { todo!() }
fn f() { let err = pattern_from_bytes(b"x").unwrap_err(); err.valid_up_to(); }`
	c := rustCallEdge(t, src, ".valid_up_to")
	assert.Equal(t, "pattern_from_bytes().unwrap_err", c.Meta["rust_recv_expr"])
}

// A for binding over a declared slice gets the element receiver type;
// an untyped iterator shadows a same-named typed parameter instead.
func TestRustChainReceiver_ForSliceElement(t *testing.T) {
	src := `struct Glob;
impl Glob { fn regex(&self) -> String { String::new() } }
fn f(pats: &[Glob]) { for (i, p) in pats.iter().enumerate() { p.regex(); } }
fn g(p: Glob, xs: &[u8]) { for p in xs { p.regex(); } }`
	c := rustCallEdge(t, src, ".regex")
	assert.Equal(t, "Glob", c.Meta["receiver_type"])
}

// Inside a macro closure, a let produced by a typed root's call carries
// that chain to later selector uses, including nested macros.
func TestRustChainReceiver_MacroLetChain(t *testing.T) {
	src := `rgtest!(t1, |dir: Dir, mut cmd: TestCommand| {
    let mut cmd = dir.command();
    cmd.args(common);
    eqnice!(expected, cmd.stdout());
});
rgtest!(t2, |dir, mut cmd: TestCommand| {
    let mut cmd = dir.command();
    cmd.args(common);
});`
	e := NewRustExtractor()
	result, err := e.Extract("tests/feature.rs", []byte(src))
	require.NoError(t, err)
	var chainedArgs, shadowedArgs, stdout int
	for _, c := range edgesOfKind(result.Edges, graph.EdgeCalls) {
		switch c.To {
		case graph.UnresolvedMarker + "*.args":
			chainedArgs++
			assert.Equal(t, "dir.command", c.Meta["rust_recv_expr"])
			assert.Equal(t, "Dir", c.Meta["rust_chain_root"])
		case graph.UnresolvedMarker + graph.RustOpaqueMacroSelectorPrefix + "args":
			shadowedArgs++
			assert.NotContains(t, c.Meta, "rust_recv_expr")
			assert.NotContains(t, c.Meta, "receiver_type")
		}
		if len(c.To) >= 7 && c.To[len(c.To)-7:] == ".stdout" {
			stdout++
			assert.Equal(t, "dir.command", c.Meta["rust_recv_expr"])
		}
	}
	assert.Equal(t, 1, chainedArgs, "only the typed-root let may carry a chain")
	assert.Equal(t, 1, shadowedArgs, "the untyped-root shadow must stay unchained")
	assert.Equal(t, 1, stdout)
}

// A non-self field chain records field hops from the typed root.
func TestRustChainReceiver_FieldChainRoot(t *testing.T) {
	src := `struct Holder { config: Config }
struct Config { binary: BinaryDetection }
struct BinaryDetection;
impl BinaryDetection { fn quit_byte(&self) -> Option<u8> { None } }
fn f(x: &Holder) { x.config.binary.quit_byte(); }`
	c := rustCallEdge(t, src, ".quit_byte")
	assert.Equal(t, "x.config#field.binary#field", c.Meta["rust_recv_expr"])
	assert.Equal(t, "Holder", c.Meta["rust_chain_root"])
}

// Unknown iterator adapters and a closure-shadowed iterator root prove
// nothing about the element type, so no receiver_type may be stamped.
func TestRustChainReceiver_ForUnknownAdapterAndShadowedRoot(t *testing.T) {
	src := `struct Glob;
impl Glob { fn regex(&self) -> String { String::new() } }
fn f(pats: &[Glob]) {
    for p in pats.iter().map(|q| q) { p.regex(); }
    for p in pats.custom_adapter() { p.regex(); }
}
fn g(pats: &[Glob]) {
    let f = |pats| { for p in pats.iter() { p.regex() } };
}`
	e := NewRustExtractor()
	result, err := e.Extract("app.rs", []byte(src))
	require.NoError(t, err)
	n := 0
	for _, c := range edgesOfKind(result.Edges, graph.EdgeCalls) {
		if len(c.To) >= 6 && c.To[len(c.To)-6:] == ".regex" {
			n++
			if c.Meta != nil {
				_, has := c.Meta["receiver_type"]
				assert.False(t, has, "unknown/shadowed iterator stamped receiver_type %v", c.Meta["receiver_type"])
			}
		}
	}
	assert.Equal(t, 3, n)
}

// &mut Self / &'a mut Self returns are Self returns for chain
// following, exactly like a plain Self return.
func TestRustChainReceiver_MutSelfReturnStamp(t *testing.T) {
	src := `struct Builder;
impl Builder {
    fn configure(&mut self) -> &mut Self { self }
    fn named<'a>(&'a mut self) -> &'a mut Self { self }
    fn plain(&mut self) -> Self { Builder }
}`
	e := NewRustExtractor()
	result, err := e.Extract("app.rs", []byte(src))
	require.NoError(t, err)
	for _, name := range []string{"configure", "named", "plain"} {
		var found bool
		for _, n := range result.Nodes {
			if n.Name == name && n.Kind == graph.KindMethod {
				found = true
				assert.Equal(t, true, n.Meta["rust_returns_self"], name)
			}
		}
		require.True(t, found, name)
	}
}
