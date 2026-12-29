package analysis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/resolver"
)

func rustProjectionGraph(t *testing.T, src string) (*graph.Graph, string) {
	t.Helper()
	extracted, err := languages.NewRustExtractor().Extract("lib.rs", []byte(src))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(extracted.Nodes, extracted.Edges)
	// Production order: the generic resolver binds bare same-file
	// calls, then the Rust scope pass binds receiver/path calls.
	resolver.New(g).ResolveAll()
	resolver.ResolveRustScopeCalls(g)
	id := "lib.rs::make"
	require.NotNil(t, g.GetNode(id), "extraction did not produce the callee")
	return g, id
}

func verifyRustProjection(t *testing.T, src, proposal string) *VerifyResult {
	t.Helper()
	g, id := rustProjectionGraph(t, src)
	return VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: proposal}})
}

const rustProjectionOldNew = `
struct Old { title: u8, items: Vec<Old> }
struct New { name: u8, items: Vec<New> }
fn sink(_: u8) {}
`

func TestRustReturnProjectionFieldMissingOnIndexedElement(t *testing.T) {
	src := rustProjectionOldNew + `
fn make() -> Vec<Old> { Vec::new() }
fn caller() { let items = make(); sink(items[0].title); }
`
	r := verifyRustProjection(t, src, "fn make() -> Vec<New>")
	require.False(t, r.Clean)
	require.Len(t, r.Violations, 1)
	assert.Equal(t, "caller_mismatch", r.Violations[0].Kind)
	assert.Contains(t, r.Violations[0].Description, "title")
	assert.Contains(t, r.Violations[0].Description, "New")
}

func TestRustReturnProjectionNestedStoredAndAsserted(t *testing.T) {
	t.Run("nested binding", func(t *testing.T) {
		src := rustProjectionOldNew + `
fn make() -> Old { Old { title: 1, items: Vec::new() } }
fn caller() { let v = make(); let w = v.items[1].title; sink(w); }
`
		r := verifyRustProjection(t, src, "fn make() -> New")
		require.Len(t, r.Violations, 1, "%+v errors=%v", r.Violations, r.Errors)
		assert.Contains(t, r.Violations[0].Description, ".items[1].title")
	})
	t.Run("asserted stored value", func(t *testing.T) {
		src := rustProjectionOldNew + `
fn make() -> Old { Old { title: 1, items: Vec::new() } }
fn caller() { let v = make(); assert_eq!(v.title, 1); }
`
		r := verifyRustProjection(t, src, "fn make() -> New")
		require.Len(t, r.Violations, 1, "%+v errors=%v", r.Violations, r.Errors)
		assert.Contains(t, r.Violations[0].Description, "title")
	})
	t.Run("immediate indexed", func(t *testing.T) {
		src := rustProjectionOldNew + `
fn make() -> Vec<Old> { Vec::new() }
fn caller() { sink(make()[0].title); }
`
		r := verifyRustProjection(t, src, "fn make() -> Vec<New>")
		require.Len(t, r.Violations, 1, "%+v errors=%v", r.Violations, r.Errors)
	})
}

func TestRustReturnProjectionKnownCompatible(t *testing.T) {
	src := `
struct Old { title: u8 }
struct New { title: u8 }
fn make() -> Vec<Old> { Vec::new() }
fn caller() { let items = make(); sink(items[0].title); }
fn sink(_: u8) {}
`
	r := verifyRustProjection(t, src, "fn make() -> Vec<New>")
	assert.Empty(t, r.Errors)
	assert.Empty(t, r.Violations)
	assert.True(t, r.Clean)
}

func TestRustReturnProjectionUnknownNewType(t *testing.T) {
	src := rustProjectionOldNew + `
fn make() -> Old { Old { title: 1, items: Vec::new() } }
fn caller() { let v = make(); sink(v.title); }
`
	r := verifyRustProjection(t, src, "fn make() -> Mystery")
	assert.Empty(t, r.Violations, "an unresolved new type must not become a definite mismatch")
	assert.False(t, r.Clean)
	require.NotEmpty(t, r.Errors)
	assert.Contains(t, r.Errors[0], "compatibility unknown")
}

func TestRustReturnProjectionUnknownFieldTypeChange(t *testing.T) {
	src := `
struct Old { title: u8 }
struct New { title: u16 }
fn make() -> Old { Old { title: 1 } }
fn caller() { let v = make(); sink(v.title); }
fn sink(_: u8) {}
`
	r := verifyRustProjection(t, src, "fn make() -> New")
	assert.Empty(t, r.Violations)
	assert.False(t, r.Clean)
	require.NotEmpty(t, r.Errors)
	assert.Contains(t, r.Errors[0], "compatibility unknown")
}

func TestRustReturnProjectionAwaitQuestionMark(t *testing.T) {
	const head = `
struct Old { title: u8 }
struct New { name: u8 }
fn sink(_: u8) {}
`
	t.Run("propagated result loses its wrapper", func(t *testing.T) {
		src := head + `
async fn make() -> Result<Old, ()> { Ok(Old { title: 1 }) }
async fn caller() -> Result<(), ()> { make().await?; Ok(()) }
`
		g, id := rustProjectionGraph(t, src)
		r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: "async fn make() -> Old"}})
		require.Len(t, r.Violations, 1, "%+v errors=%v", r.Violations, r.Errors)
		assert.Contains(t, r.Violations[0].Description, "requires a Result or Option")
	})
	t.Run("propagated result with changed payload is discarded safely", func(t *testing.T) {
		src := head + `
async fn make() -> Result<Old, ()> { Ok(Old { title: 1 }) }
async fn caller() -> Result<(), ()> { make().await?; Ok(()) }
`
		g, id := rustProjectionGraph(t, src)
		r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: "async fn make() -> Result<New, ()>"}})
		assert.Empty(t, r.Errors)
		assert.Empty(t, r.Violations)
		assert.True(t, r.Clean)
	})
	t.Run("awaited field projection over result", func(t *testing.T) {
		src := head + `
async fn make() -> Result<Old, ()> { Ok(Old { title: 1 }) }
async fn caller() -> Result<(), ()> { let v = make().await?; sink(v.title); Ok(()) }
`
		g, id := rustProjectionGraph(t, src)
		r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: "async fn make() -> Result<New, ()>"}})
		require.Len(t, r.Violations, 1, "%+v errors=%v", r.Violations, r.Errors)
		assert.Contains(t, r.Violations[0].Description, "title")
	})
	t.Run("genuine await discard is not a problem", func(t *testing.T) {
		src := head + `
async fn make() -> Old { Old { title: 1 } }
async fn caller() { make().await; }
`
		g, id := rustProjectionGraph(t, src)
		r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: "async fn make() -> New"}})
		assert.Empty(t, r.Errors)
		assert.Empty(t, r.Violations)
		assert.True(t, r.Clean)
	})
}

func TestRustReturnProjectionShadowingUnaffected(t *testing.T) {
	src := `
struct Old { title: u8, outer_field: u8 }
struct New { title: u8 }
struct Other { inner_only: u8 }
fn make() -> Old { Old { title: 1, outer_field: 1 } }
fn make_other() -> Other { Other { inner_only: 1 } }
fn caller() {
    let v = make();
    {
        let v = make_other();
        sink(v.inner_only);
    }
    sink(v.title);
}
fn sink(_: u8) {}
`
	r := verifyRustProjection(t, src, "fn make() -> New")
	// v.title still exists on New, and the shadowed inner_only read
	// belongs to make_other: nothing about make's change is provable.
	assert.Empty(t, r.Violations)
	assert.Empty(t, r.Errors)
	assert.True(t, r.Clean)
}

func TestRustReturnProjectionTupleStructIndex(t *testing.T) {
	src := `
struct Old { title: u8 }
struct New { name: u8 }
struct OldPair(Old);
struct NewPair(New);
fn make() -> OldPair { OldPair(Old { title: 1 }) }
fn caller() { sink(make().0.title); }
fn sink(_: u8) {}
`
	r := verifyRustProjection(t, src, "fn make() -> NewPair")
	require.Len(t, r.Violations, 1, "%+v errors=%v", r.Violations, r.Errors)
	assert.Contains(t, r.Violations[0].Description, "title")
}

func TestRustReturnProjectionGenericSubstitution(t *testing.T) {
	const head = `
struct Old { title: u8 }
struct New { name: u8 }
struct Same { title: u8 }
struct Page<T> { items: Vec<T> }
fn make() -> Page<Old> { Page { items: Vec::new() } }
fn caller() { sink(make().items[0].title); }
fn sink(_: u8) {}
`
	t.Run("field type through generic struct", func(t *testing.T) {
		r := verifyRustProjection(t, head, "fn make() -> Page<New>")
		require.Len(t, r.Violations, 1, "%+v errors=%v", r.Violations, r.Errors)
		assert.Contains(t, r.Violations[0].Description, "title")
	})
	t.Run("same field through generic struct is compatible", func(t *testing.T) {
		r := verifyRustProjection(t, head, "fn make() -> Page<Same>")
		assert.Empty(t, r.Errors)
		assert.Empty(t, r.Violations)
		assert.True(t, r.Clean)
	})
}

func TestRustReturnProjectionGenericAliasSubstitution(t *testing.T) {
	src := `
struct Old { title: u8 }
struct New { name: u8 }
type Res<T> = Result<T, ()>;
fn make() -> Res<Old> { Ok(Old { title: 1 }) }
fn caller() -> Res<()> { let v = make()?; sink(v.title); Ok(()) }
fn sink(_: u8) {}
`
	r := verifyRustProjection(t, src, "fn make() -> Res<New>")
	require.Len(t, r.Violations, 1, "%+v errors=%v", r.Violations, r.Errors)
	assert.Contains(t, r.Violations[0].Description, "title")
}

func TestRustReturnProjectionResultErrorTypeChange(t *testing.T) {
	src := `
struct Old { title: u8 }
fn make() -> Result<Old, E1> { Ok(Old { title: 1 }) }
fn caller() -> Result<(), E1> { make()?; Ok(()) }
`
	r := verifyRustProjection(t, src, "fn make() -> Result<Old, E2>")
	assert.Empty(t, r.Violations, "a changed error type needs a From impl the graph cannot see")
	assert.False(t, r.Clean)
	require.NotEmpty(t, r.Errors)
	assert.Contains(t, r.Errors[0], "error type changed")
}

func TestRustReturnProjectionAsyncRemoval(t *testing.T) {
	src := `
struct Old { title: u8 }
async fn make() -> Old { Old { title: 1 } }
fn caller() { sink(make().await.title); }
fn sink(_: u8) {}
`
	r := verifyRustProjection(t, src, "fn make() -> Old")
	require.Len(t, r.Violations, 1, "%+v errors=%v", r.Violations, r.Errors)
	assert.Contains(t, r.Violations[0].Description, "no longer async")
}

func TestRustReturnProjectionAsyncAddition(t *testing.T) {
	const head = `
struct Old { title: u8 }
fn make() -> Old { Old { title: 1 } }
fn sink(_: u8) {}
`
	t.Run("field projection without await", func(t *testing.T) {
		src := head + `
fn caller() { sink(make().title); }
`
		r := verifyRustProjection(t, src, "async fn make() -> Old")
		require.Len(t, r.Violations, 1, "%+v errors=%v", r.Violations, r.Errors)
		assert.Contains(t, r.Violations[0].Description, "now async")
		assert.Contains(t, r.Violations[0].Description, ".title")
	})
	t.Run("indexed projection without await", func(t *testing.T) {
		src := `
struct Old { items: Vec<u8> }
fn make() -> Old { Old { items: Vec::new() } }
fn caller() { sink(make().items[0]); }
fn sink(_: u8) {}
`
		r := verifyRustProjection(t, src, "async fn make() -> Old")
		require.Len(t, r.Violations, 1, "%+v errors=%v", r.Violations, r.Errors)
		assert.Contains(t, r.Violations[0].Description, "now async")
	})
	t.Run("await-first projection stays compatible", func(t *testing.T) {
		src := head + `
fn caller() { sink(make().await.title); }
`
		r := verifyRustProjection(t, src, "async fn make() -> Old")
		// The old fixture never compiled (await on a non-future), but
		// adding async makes the await-first chain well-formed; the
		// output type is unchanged, so nothing is provably broken.
		assert.Empty(t, r.Errors)
		assert.Empty(t, r.Violations)
		assert.True(t, r.Clean)
	})
}

func TestRustReturnProjectionDerefNewtype(t *testing.T) {
	src := `
struct Old { title: u8 }
struct Wrapper(Old);
impl Deref for Wrapper {
    type Target = Old;
    fn deref(&self) -> &Self::Target { &self.0 }
}
fn make() -> Old { Old { title: 1 } }
fn caller() { sink(make().title); }
fn sink(_: u8) {}
`
	r := verifyRustProjection(t, src, "fn make() -> Wrapper")
	assert.Empty(t, r.Violations, "field access auto-derefs through the Deref impl")
	assert.False(t, r.Clean)
	require.NotEmpty(t, r.Errors)
	assert.Contains(t, r.Errors[0], "Deref")
}

func TestRustReturnProjectionOptionHasNoField(t *testing.T) {
	src := `
struct Old { title: u8 }
fn make() -> Old { Old { title: 1 } }
fn caller() { sink(make().title); }
fn sink(_: u8) {}
`
	r := verifyRustProjection(t, src, "fn make() -> Option<Old>")
	require.Len(t, r.Violations, 1, "%+v errors=%v", r.Violations, r.Errors)
	assert.Contains(t, r.Violations[0].Description, "has no field")
}

func TestRustReturnProjectionDecoyTypeInUnrelatedFile(t *testing.T) {
	// Decoy has the needed field, but it lives in an unrelated file
	// with no import evidence from the callee's file. Borrowing it
	// would manufacture a compatible verdict from a name collision.
	extract := func(file, src string) (*graph.Graph, string) {
		extracted, err := languages.NewRustExtractor().Extract(file, []byte(src))
		require.NoError(t, err)
		g := graph.New()
		g.AddBatch(extracted.Nodes, extracted.Edges)
		return g, file
	}
	g, _ := extract("a.rs", `
struct Old { title: u8 }
fn make() -> Old { Old { title: 1 } }
fn caller() { let v = make(); sink(v.title); }
fn sink(_: u8) {}
`)
	other, _ := extract("b.rs", `struct Decoy { title: u8 }`)
	for _, n := range other.AllNodes() {
		g.AddNode(n)
	}
	resolver.New(g).ResolveAll()
	resolver.ResolveRustScopeCalls(g)
	id := "a.rs::make"
	require.NotNil(t, g.GetNode(id))
	r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: "fn make() -> Decoy"}})
	assert.Empty(t, r.Violations, "the unrelated Decoy must not prove a definite mismatch either")
	assert.False(t, r.Clean, "the unrelated Decoy must not prove compatibility")
	require.NotEmpty(t, r.Errors)
	assert.Contains(t, r.Errors[0], "compatibility unknown")
}

func TestRustReturnProjectionUnchangedTypeIsClean(t *testing.T) {
	src := rustProjectionOldNew + `
fn make() -> Old { Old { title: 1, items: Vec::new() } }
fn caller() { let v = make(); sink(v.title); }
`
	r := verifyRustProjection(t, src, "fn make() -> Old")
	assert.Empty(t, r.Violations)
	assert.Empty(t, r.Errors)
	assert.True(t, r.Clean)
}
