package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustMacroSelectorFollowsReceiverChain(t *testing.T) {
	const file = "demo/src/lib.rs"
	g := rustReceiverChainGraph(t, map[string]string{file: `pub struct Item;
impl Item { pub fn size(&self) -> u32 { 1 } }
pub struct Other;
impl Other { pub fn size(&self) -> u32 { 2 } }
pub struct List { items: Vec<Item> }
impl List {
    pub fn first(&self) -> Option<&Item> { self.items.first() }
    fn check(&self) { assert_eq!(self.first().unwrap().size(), 1); }
}
#[test]
fn first_has_a_size() {
    let list = List { items: vec![Item] };
    let size = list.first().unwrap().size();
    assert_eq!(list.first().unwrap().size(), size);
    assert_eq!(list.items[0].size(), 1);
}
fn probe(list: &List) -> Option<()> {
    assert_eq!(1, list.first()?.size());
    scenario!(|xs: List| {
        let item = xs.first();
        assert_eq!(item.expect("first").size(), 1);
    });
    check!({ let picked = list.first(); picked.unwrap().size() });
    check!({ let list = list.first(); list.unwrap().size() });
    check!({ let list = list.first().unwrap().size(); });
    check!({ let xs: List = make(); xs.first().unwrap().size() });
    Some(())
}`})
	for caller, lines := range map[string][]int{
		"List.check": {8}, "first_has_a_size": {13, 14}, "probe": {18, 21, 23, 24, 25, 26},
	} {
		var got []int
		for _, e := range g.GetOutEdges(file + "::" + caller) {
			if e.Kind != graph.EdgeCalls {
				continue
			}
			require.NotEqual(t, file+"::Other.size", e.To)
			if e.To == file+"::Item.size" {
				require.Equal(t, graph.OriginASTResolved, e.Origin)
				require.Equal(t, "receiver_chain", e.Meta["rust_resolution"])
				got = append(got, e.Line)
			}
		}
		require.ElementsMatch(t, lines, got, caller)
	}
}

func TestRustMacroSelectorSameLine(t *testing.T) {
	const file = "demo/src/lib.rs"
	g := rustReceiverChainGraph(t, map[string]string{file: `struct A;
impl A { fn size(&self) -> usize { 1 } }
struct B;
impl B { fn size(&self) -> usize { 2 } }
struct Pair { a: A, b: B }
fn check(pair: &Pair) {
    assert_ne!(pair.a.size(), pair.b.size());
}`})
	targets := callTargetsFromRust(g, file+"::check")
	require.Contains(t, targets, file+"::A.size")
	require.Contains(t, targets, file+"::B.size")
}

func TestRustMacroArmShadow(t *testing.T) {
	const file = "demo/src/lib.rs"
	g := rustReceiverChainGraph(t, map[string]string{file: `struct Handle;
impl Handle { fn process(&self, v: u8) {} }
fn run(handle: &Handle) {
    select! {
        v = rx.recv() => { handle.process(v) },
        Some(handle) = rx.recv() => { handle.process(0) },
    }
}`})
	targets := callTargetsFromRust(g, file+"::run")
	require.Contains(t, targets, file+"::Handle.process")
	require.Contains(t, targets, graph.UnresolvedMarker+graph.RustOpaqueMacroSelectorPrefix+"process")
}

func TestRustMacroSelectorSameLineOpen(t *testing.T) {
	const file = "demo/src/lib.rs"
	g := rustReceiverChainGraph(t, map[string]string{file: `struct Item;
impl Item { fn size(&self) -> usize { 1 } }
fn check(x: &Item) {
    assert_ne!(x.left().size(), x.right().size());
}`})
	targets := callTargetsFromRust(g, file+"::check")
	const prefix = graph.UnresolvedMarker + graph.RustOpaqueMacroSelectorPrefix
	require.Contains(t, targets, prefix+"size")
	require.Contains(t, targets, prefix+"1.size")
	require.NotContains(t, targets, file+"::Item.size")
}

func TestRustMacroSelectorRejectsUnprovenChains(t *testing.T) {
	const file = "demo/src/lib.rs"
	g := rustReceiverChainGraph(t, map[string]string{file: `struct Item;
impl Item { fn unique_size(&self) -> usize { 1 } }
struct List { items: Vec<Item> }
impl List { fn first(&self) -> &Item { &self.items[0] } }
fn probe(list: &List) {
    assert_eq!(list.items[0].unique_size(), 1);
    assert_eq!(make!(list).first().unique_size(), 1);
    assert_eq!((list + list).first().unique_size(), 1);
    assert_eq!(list.unknown().unique_size(), 1);
    assert_eq!(other::list.first().unique_size(), 1);
    check!({ let list = external(); list.first().unique_size() });
    assert_eq!(list.items[0].first().unique_size(), 1);
    check!({ let item = list.unknown(); item.unique_size() });
    assert!(matches!(source, Some(list) if list.first().unique_size() > 0));
}`})
	var open []int
	for _, e := range g.GetOutEdges(file + "::probe") {
		if e.Kind == graph.EdgeCalls {
			require.NotEqual(t, file+"::Item.unique_size", e.To)
			if graph.UnresolvedName(e.To) == graph.RustOpaqueMacroSelectorPrefix+"unique_size" {
				open = append(open, e.Line)
			}
		}
	}
	require.ElementsMatch(t, []int{6, 7, 8, 9, 10, 11, 12, 13, 14}, open)
}

func TestRustMacroSelectorNeverGuessesAnOpaqueReceiver(t *testing.T) {
	const file = "demo/src/lib.rs"
	g, _, _ := extractRustFixture(t, map[string]string{file: `pub struct ListOptions;
impl ListOptions { pub fn all(&self) -> bool { true } }
pub struct Wrapper { pub values: std::vec::IntoIter<u8> }
#[allow(dead_code)]
fn checks_iterator(values: Vec<u8>, options: &ListOptions, mut wrapped: Wrapper) {
    assert!(values.iter().all(|v| *v > 0));
    assert!(options.all());
    assert!(wrapped.values.all(|v| v > 0));
}`})
	New(g).ResolveAll()
	ResolveRustScopeCalls(g)
	fn := requireRustNode(t, g, "checks_iterator", file, graph.KindFunction)
	out := g.GetOutEdges(fn.ID)
	for _, tc := range []struct {
		line     int
		resolved bool
	}{{6, false}, {7, true}, {8, false}} {
		var all *graph.Edge
		for _, edge := range out {
			if edge.Kind == graph.EdgeCalls && edge.Line == tc.line && (edge.To == file+"::ListOptions.all" || graph.IsUnresolvedTarget(edge.To) && graph.UnresolvedName(edge.To) == graph.RustOpaqueMacroSelectorPrefix+"all") {
				require.Nil(t, all)
				all = edge
			}
		}
		require.NotNil(t, all, "keep the source call even when the owner is unknown on line %d", tc.line)
		require.Equal(t, tc.resolved, all.To == file+"::ListOptions.all", "proven receiver on line %d", tc.line)
	}
}
