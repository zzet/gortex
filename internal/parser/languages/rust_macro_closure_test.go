package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRsExtractor_MacroClosureReceiverTypes(t *testing.T) {
	calls := rustCallTargets(t, `scenario!(case, |store: Store, mut client: Client| {
    store.create("key");
    client.connect().send();
    let expected = 42;
    check!(expected, client.status());
    other.client.forward();
});
other![move |_: Context, item: &mut Entry| { item.reset(); }];`)
	for method, typ := range map[string]string{"create": "Store", "connect": "Client", "status": "Client", "reset": "Entry"} {
		call := calls["unresolved::*."+method]
		require.NotNil(t, call, method)
		assert.Equal(t, "probe.rs", call.From, method)
		assert.Equal(t, typ, call.Meta["receiver_type"], method)
	}
	assert.Equal(t, "scenario", calls["unresolved::*.create"].Meta["via_macro"])
	assert.Equal(t, "check", calls["unresolved::*.status"].Meta["via_macro"])
	assert.Equal(t, 5, calls["unresolved::*.status"].Line)
	for _, method := range []string{"send", "forward"} {
		call := calls[graph.UnresolvedMarker+graph.RustOpaqueMacroSelectorPrefix+method]
		require.NotNil(t, call, method)
		assert.NotContains(t, call.Meta, "receiver_type", method)
	}
}

func TestRsExtractor_MacroClosureReceiverScope(t *testing.T) {
	calls := rustCallTargets(t, `fn run(item: Outer) {
    visit!(|item: Inner, other: Peer| {
        item.first();
        { let mut item = replacement(); item.shadowed(); }
        nested!(|item| { item.untyped(); });
        nested!(|item: Child| { item.child(); });
        item.restored();
        let item = replacement();
        item.rebound();
        other.unrelated();
    }, item.outside());
    visit!(|item: Inner| { let (item, _) = pair(); item.destructured(); });
    visit!(|item: Inner| { for item in values { item.iterated(); } });
    visit!(|item: Inner| { match value { Some(item) => item.matched(), _ => () } });
    visit!(|(item, _): Pair| { item.pattern(); });
    visit!(|item: Wrapper<Entry>| { item.generic(); });
    visit!(|item| item.expression());
    visit!(mask | item: Inner | { item.not_closure(); });
}`)
	for method, typ := range map[string]string{
		"first": "Inner", "restored": "Inner", "unrelated": "Peer", "outside": "Outer", "child": "Child",
		"shadowed": "", "untyped": "", "rebound": "", "destructured": "", "iterated": "", "matched": "",
		"pattern": "", "generic": "", "expression": "", "not_closure": "",
	} {
		call := calls["unresolved::*."+method]
		require.NotNil(t, call, method)
		assert.Equal(t, "probe.rs::run", call.From, method)
		got, _ := call.Meta["receiver_type"].(string)
		assert.Equal(t, typ, got, method)
	}
}
