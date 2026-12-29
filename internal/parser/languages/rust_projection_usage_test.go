package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func rustProjectionStampFor(t *testing.T, edges []*graph.Edge, callee string) (string, *graph.Edge) {
	t.Helper()
	for _, e := range edges {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		if strings.HasSuffix(e.To, "::"+callee) || strings.HasSuffix(e.To, "*."+callee) {
			stamp, _ := e.Meta["rust_projection"].(string)
			return stamp, e
		}
	}
	t.Fatalf("no call edge to %q", callee)
	return "", nil
}

func TestRustProjectionImmediateFieldAndIndex(t *testing.T) {
	src := []byte(`
fn caller() {
    sink(make_one().title);
    sink(make_many()[0].title);
    sink(make_nested().items[2].title);
    sink(make_pair().0.title);
}
fn sink(_: u8) {}
`)
	result, err := NewRustExtractor().Extract("main.rs", src)
	require.NoError(t, err)

	stamp, _ := rustProjectionStampFor(t, result.Edges, "make_one")
	assert.Contains(t, stamp, "f:title")

	stamp, _ = rustProjectionStampFor(t, result.Edges, "make_many")
	assert.Contains(t, stamp, "i:0,f:title")

	stamp, _ = rustProjectionStampFor(t, result.Edges, "make_nested")
	assert.Contains(t, stamp, "f:items,i:2,f:title")

	stamp, _ = rustProjectionStampFor(t, result.Edges, "make_pair")
	assert.Contains(t, stamp, "t:0,f:title")
}

func TestRustProjectionSameLineSameCalleeSpanJoin(t *testing.T) {
	// Two calls to the same callee on one line: the discarded
	// projection and the bound-then-used projection must land on
	// their own edges, paired by call span, not by walk order.
	src := []byte(`
fn caller() { make().title; let v = make(); sink(v.title); }
fn sink(_: u8) {}
`)
	result, err := NewRustExtractor().Extract("main.rs", src)
	require.NoError(t, err)

	var stamps []string
	for _, e := range result.Edges {
		if e.Kind != graph.EdgeCalls || !strings.HasSuffix(e.To, "::make") {
			continue
		}
		stamp, _ := e.Meta["rust_projection"].(string)
		stamps = append(stamps, stamp)
	}
	require.Len(t, stamps, 2)
	assert.ElementsMatch(t, []string{"f:title;d", "f:title;u"}, stamps)
}

func TestRustProjectionStoredBindingAndAssertion(t *testing.T) {
	src := []byte(`
fn caller() {
    let v = make_one();
    assert_eq!(v.title, 1);
    let stored = make_many();
    sink(stored[1].title);
}
fn sink(_: u8) {}
`)
	result, err := NewRustExtractor().Extract("main.rs", src)
	require.NoError(t, err)

	stamp, _ := rustProjectionStampFor(t, result.Edges, "make_one")
	assert.Contains(t, stamp, "f:title;u")

	stamp, _ = rustProjectionStampFor(t, result.Edges, "make_many")
	assert.Contains(t, stamp, "i:1,f:title")
}

func TestRustProjectionStopsAtMethodSelectors(t *testing.T) {
	result, err := NewRustExtractor().Extract("main.rs", []byte(`
fn caller() {
    let _ = make_iter().collect::<Vec<_>>();
    let stored = make_payload();
    assert!(stored.items.is_empty());
    assert_eq!(stored.rows.collect::<Vec<_>>(), expected);
}
`))
	require.NoError(t, err)
	stamp, _ := rustProjectionStampFor(t, result.Edges, "make_iter")
	require.Empty(t, stamp)
	stamp, _ = rustProjectionStampFor(t, result.Edges, "make_payload")
	require.Equal(t, "f:items;u\nf:rows;u", stamp)
}

func TestRustProjectionStoredBindingThroughProjection(t *testing.T) {
	src := []byte(`
fn caller() {
    let first = make_many()[0];
    sink(first.title);
}
fn sink(_: u8) {}
`)
	result, err := NewRustExtractor().Extract("main.rs", src)
	require.NoError(t, err)

	stamp, _ := rustProjectionStampFor(t, result.Edges, "make_many")
	assert.Contains(t, stamp, "i:0,f:title")
}

func TestRustProjectionShadowingDoesNotLeak(t *testing.T) {
	src := []byte(`
fn caller() {
    let v = make_one();
    {
        let v = make_other();
        sink(v.inner_only);
    }
    sink(v.outer_field);
}
fn sink(_: u8) {}
`)
	result, err := NewRustExtractor().Extract("main.rs", src)
	require.NoError(t, err)

	stamp, _ := rustProjectionStampFor(t, result.Edges, "make_one")
	assert.Contains(t, stamp, "f:outer_field")
	assert.NotContains(t, stamp, "inner_only")

	stamp, _ = rustProjectionStampFor(t, result.Edges, "make_other")
	assert.Contains(t, stamp, "f:inner_only")
	assert.NotContains(t, stamp, "outer_field")
}

func TestRustProjectionAwaitQuestionMarkNotDiscarded(t *testing.T) {
	src := []byte(`
async fn caller() -> Result<(), ()> {
    fetch().await?;
    plain();
    awaited_only().await;
    Ok(())
}
`)
	result, err := NewRustExtractor().Extract("main.rs", src)
	require.NoError(t, err)

	stamp, edge := rustProjectionStampFor(t, result.Edges, "fetch")
	assert.Contains(t, stamp, "await,?;d")
	assert.Equal(t, graph.ReturnUsageDiscarded, graph.ReturnUsageOf(edge),
		"return-usage classification is unchanged: the Ok value is discarded")
	assert.Equal(t, true, edge.Meta["rust_projection_propagates"],
		"propagation is recorded in its own evidence key")

	_, edge = rustProjectionStampFor(t, result.Edges, "plain")
	assert.Equal(t, graph.ReturnUsageDiscarded, graph.ReturnUsageOf(edge),
		"a genuine bare discard stays discarded")

	stamp, edge = rustProjectionStampFor(t, result.Edges, "awaited_only")
	assert.Contains(t, stamp, "await;d")
	assert.Equal(t, graph.ReturnUsageDiscarded, graph.ReturnUsageOf(edge),
		"awaiting without ? discards the completed value")
}

func TestRustProjectionQuestionMarkOverStoredResult(t *testing.T) {
	src := []byte(`
fn caller() -> Result<Payload, ()> {
    let v = fetch()?;
    sink(v.title);
    Ok(Payload { title: 1 })
}
fn sink(_: u8) {}
struct Payload { title: u8 }
`)
	result, err := NewRustExtractor().Extract("main.rs", src)
	require.NoError(t, err)

	stamp, _ := rustProjectionStampFor(t, result.Edges, "fetch")
	assert.Contains(t, stamp, "?,f:title")
}
