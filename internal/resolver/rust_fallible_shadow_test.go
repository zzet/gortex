package resolver_test

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

// TestRustFallibleReceiverRespectsShadowing: a receiver type inferred from
// `Store::open().unwrap()` must not reach a call whose receiver a later
// binding (nested fn, nested impl, macro, block static, if/while let, match,
// for, closure parameter, block-local type) may have replaced. Standard
// non-binding macros such as assert_eq! do not shadow.
func TestRustFallibleReceiverRespectsShadowing(t *testing.T) {
	src := []byte(`
pub struct Store;
impl Store {
    pub fn open() -> Result<Self, ()> { Ok(Self) }
    pub fn load(&self) -> usize { 42 }
}
pub struct Other;
impl Other {
    pub fn load(&self) -> usize { 9 }
}
macro_rules! rebind { ($n:ident) => { let $n = Other; }; }

fn nested_fn_let() -> usize {
    let store = Store::open().unwrap();
    fn helper() -> usize {
        let store = Other;
        store.load()
    }
    helper()
}

fn nested_impl_method() {
    let store = Store::open().unwrap();
    struct Local;
    impl Local {
        fn go(&self) -> usize { let store = Other; store.load() }
    }
}

fn macro_shadow() -> usize {
    let store = Store::open().unwrap();
    rebind!(store);
    store.load()
}

fn block_static() -> usize {
    let store = Store::open().unwrap();
    {
        #[allow(non_upper_case_globals)]
        static store: Other = Other;
        store.load()
    }
}

fn if_let_shadow() -> usize {
    let store = Store::open().unwrap();
    if let Some(store) = Some(Other) { return store.load(); }
    0
}
fn while_let_shadow() {
    let store = Store::open().unwrap();
    while let Some(store) = None::<Other> { store.load(); }
}
fn match_shadow() -> usize {
    let store = Store::open().unwrap();
    match Some(Other) { Some(store) => store.load(), None => 0 }
}
fn for_shadow() {
    let store = Store::open().unwrap();
    for store in [Other] { store.load(); }
}
fn closure_shadow() {
    let store = Store::open().unwrap();
    let f = |store: Other| store.load();
}
fn block_type() {
    struct Store;
    impl Store { fn open() -> Result<Self, ()> { Ok(Self) } fn load(&self) -> usize { 1 } }
    fn inner() -> usize { let s = Store::open().unwrap(); s.load() }
}
fn assert_control() {
    let store = Store::open().unwrap();
    assert_eq!(store.load(), 42);
    store.load();
}
fn positive_control() -> usize {
    let store = Store::open().unwrap();
    store.load()
}
`)
	const path = "src/lib.rs"
	extracted, err := languages.NewRustExtractor().Extract(path, src)
	if err != nil {
		t.Fatal(err)
	}
	g := graph.New()
	for _, n := range extracted.Nodes {
		g.AddNode(n)
	}
	for _, e := range extracted.Edges {
		g.AddEdge(e)
	}
	resolver.New(g).ResolveAll()
	callsLoad := func(caller string) bool {
		for _, e := range g.GetOutEdges(path + "::" + caller) {
			if e.Kind == graph.EdgeCalls && e.To == path+"::Store.load" {
				return true
			}
		}
		return false
	}
	for _, caller := range []string{"nested_fn_let", "helper", "nested_impl_method", "Local.go", "macro_shadow", "block_static", "if_let_shadow", "while_let_shadow", "match_shadow", "for_shadow", "closure_shadow", "inner"} {
		if callsLoad(caller) {
			t.Errorf("%s: call bound to Store.load although the receiver may be shadowed", caller)
		}
	}
	for _, caller := range []string{"assert_control", "positive_control"} {
		if !callsLoad(caller) {
			t.Errorf("%s: call to Store.load lost", caller)
		}
	}
}

// TestRustFallibleReceiverSkipsBlockLocalType: a type declared in an
// enclosing block shadows the module's type of the same name, so a nested
// function's constructor call gets no module-level receiver type.
func TestRustFallibleReceiverSkipsBlockLocalType(t *testing.T) {
	src := []byte(`
pub struct Store;
impl Store {
    pub fn open() -> Result<Self, ()> { Ok(Self) }
    pub fn load(&self) -> usize { 42 }
}
fn outer() {
    struct Store;
    impl Store {
        fn open() -> Result<Self, ()> { Ok(Store) }
        fn load(&self) -> usize { 2 }
    }
    fn inner() -> usize {
        let s = Store::open().unwrap();
        s.load()
    }
}
`)
	extracted, err := languages.NewRustExtractor().Extract("src/lib.rs", src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range extracted.Edges {
		if e.Kind != graph.EdgeCalls || e.To != "unresolved::*.load" {
			continue
		}
		if rt, _ := e.Meta["receiver_type"].(string); rt != "" {
			t.Errorf("inner(): receiver_type %q stamped although Store is shadowed by outer()'s block item", rt)
		}
	}
}
