package languages

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// A named field's declared type is a type use: struct, union and
// enum-variant payload fields must each carry an EdgeTypedAs from the
// field node, with any qualifier preserved as rust_type_path evidence
// (the basename target alone cannot tell same-named types apart).
func TestRustNamedFieldTypeEdges(t *testing.T) {
	src := `
pub struct Statement {
    pub stored: Payload,
    pub row: crate::worksheet::Row,
    pub wrapped: Vec<crate::measure::Row>,
    pub plain: u32,
}
pub union Value {
    pub num: crate::measure::Num,
}
pub enum Message {
    Named { item: crate::measure::Item },
}
`
	_, edges := runRustExtract(t, "src/lib.rs", src)

	typed := edgesByKind(edges, graph.EdgeTypedAs)
	byFrom := map[string]*graph.Edge{}
	for _, e := range typed {
		byFrom[e.From] = e
	}
	cases := []struct{ from, to, path string }{
		{"src/lib.rs::Statement.stored", "unresolved::Payload", "Payload"},
		{"src/lib.rs::Statement.row", "unresolved::Row", "crate::worksheet::Row"},
		{"src/lib.rs::Statement.wrapped", "unresolved::Row", "crate::measure::Row"},
		{"src/lib.rs::Value.num", "unresolved::Num", "crate::measure::Num"},
		{"src/lib.rs::Message.Named.item", "unresolved::Item", "crate::measure::Item"},
	}
	for _, tc := range cases {
		e, ok := byFrom[tc.from]
		if !ok {
			t.Errorf("missing EdgeTypedAs from %s; got %v", tc.from, edgeTargets(typed))
			continue
		}
		if e.To != tc.to {
			t.Errorf("%s: target = %q, want %q", tc.from, e.To, tc.to)
		}
		if got, _ := e.Meta["rust_type_path"].(string); got != tc.path {
			t.Errorf("%s: rust_type_path = %q, want %q", tc.from, got, tc.path)
		}
	}
	if _, ok := byFrom["src/lib.rs::Statement.plain"]; ok {
		t.Errorf("primitive field type must not emit EdgeTypedAs; got %v", edgeTargets(typed))
	}
}

// Qualified spellings survive on parameter, return and let-binding
// type uses too, so the resolver can bind by proven module scope
// instead of guessing among same-named types.
func TestRustQualifiedTypeUseEvidence(t *testing.T) {
	src := `
pub fn make(row: crate::worksheet::Row) -> crate::measure::Out {
    let local: crate::worksheet::Row = row;
    crate::measure::Out
}
pub fn generic(rows: Vec<crate::measure::Row>) {}
`
	_, edges := runRustExtract(t, "src/lib.rs", src)

	find := func(kind graph.EdgeKind, from, to string) *graph.Edge {
		for _, e := range edgesByKind(edges, kind) {
			if e.From == from && e.To == to {
				return e
			}
		}
		return nil
	}
	if e := find(graph.EdgeTypedAs, "src/lib.rs::make#param:row@0", "unresolved::Row"); e == nil {
		t.Errorf("param edge to Row missing; typed=%v", edgeTargets(edgesByKind(edges, graph.EdgeTypedAs)))
	} else if got, _ := e.Meta["rust_type_path"].(string); got != "crate::worksheet::Row" {
		t.Errorf("param rust_type_path = %q, want crate::worksheet::Row", got)
	}
	if e := find(graph.EdgeReturns, "src/lib.rs::make", "unresolved::Out"); e == nil {
		t.Errorf("return edge to Out missing; returns=%v", edgeTargets(edgesByKind(edges, graph.EdgeReturns)))
	} else if got, _ := e.Meta["rust_type_path"].(string); got != "crate::measure::Out" {
		t.Errorf("return rust_type_path = %q, want crate::measure::Out", got)
	}
	if e := find(graph.EdgeTypedAs, "src/lib.rs::make", "unresolved::Row"); e == nil {
		t.Errorf("let edge to Row missing; typed=%v", edgeTargets(edgesByKind(edges, graph.EdgeTypedAs)))
	} else if got, _ := e.Meta["rust_type_path"].(string); got != "crate::worksheet::Row" {
		t.Errorf("let rust_type_path = %q, want crate::worksheet::Row", got)
	}
	// The generic argument carries its own proven path, distinct from
	// the worksheet Row a same-named type in another module would give.
	found := false
	for _, e := range edgesByKind(edges, graph.EdgeReferences) {
		if e.To != "unresolved::Row" {
			continue
		}
		if got, _ := e.Meta["rust_type_path"].(string); got == "crate::measure::Row" {
			found = true
		}
	}
	if !found {
		t.Errorf("generic-arg reference to crate::measure::Row missing; refs=%v", edgeTargets(edgesByKind(edges, graph.EdgeReferences)))
	}
}

// A same-line tuple return keeps each element's own qualifier: both
// Rows survive as distinct edges instead of collapsing to one
// basename target.
func TestRustTupleTypePathsKeepBothQualifiers(t *testing.T) {
	src := `
pub fn pair() -> (crate::left::Row, crate::right::Row) {
    todo!()
}
`
	_, edges := runRustExtract(t, "src/lib.rs", src)
	var paths, targets []string
	for _, e := range edgesByKind(edges, graph.EdgeReturns) {
		if p, _ := e.Meta["rust_type_path"].(string); p != "" {
			paths = append(paths, p)
			targets = append(targets, e.To)
		}
	}
	if len(paths) != 2 || paths[0] != "crate::left::Row" || paths[1] != "crate::right::Row" {
		t.Errorf("tuple return paths = %v, want [crate::left::Row crate::right::Row]", paths)
	}
	// Both rows share one graph edge key on their basename, so the
	// qualifier is encoded into each target to keep them distinct.
	wantTargets := []string{"unresolved::crate::left::Row", "unresolved::crate::right::Row"}
	if len(targets) != 2 || targets[0] != wantTargets[0] || targets[1] != wantTargets[1] {
		t.Errorf("tuple return targets = %v, want %v", targets, wantTargets)
	}
}

// A field inside an inline module carries the module it is declared
// in, so a bare same-module type name resolves module-relative.
func TestRustNamedFieldScopeMod(t *testing.T) {
	src := `
pub mod inner {
    pub struct Holder {
        pub plan: Plan,
    }
}
`
	nodes, _ := runRustExtract(t, "src/lib.rs", src)
	for _, n := range nodes {
		if n.Kind == graph.KindField && n.Name == "plan" {
			if got, _ := n.Meta["scope_mod"].(string); got != "inner" {
				t.Errorf("field scope_mod = %q, want inner", got)
			}
			return
		}
	}
	t.Fatalf("plan field node not found in %v", nodes)
}

// A generic reference inside an inline module carries that module's
// scope on the edge, even though the file node owns it.
func TestRustGenericRefCarriesInlineScope(t *testing.T) {
	src := `
pub struct Row;
pub mod m {
    pub struct Row;
    pub struct S {
        pub x: Vec<self::Row>,
    }
}
`
	_, edges := runRustExtract(t, "src/lib.rs", src)
	found := false
	for _, e := range edgesByKind(edges, graph.EdgeReferences) {
		if e.To == "unresolved::Row" {
			if got, _ := e.Meta["rust_scope_mod"].(string); got == "m" {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("generic reference in inline mod must carry rust_scope_mod=m; refs=%v", edgeTargets(edgesByKind(edges, graph.EdgeReferences)))
	}
}

// A qualified generic argument is emitted even when a type
// parameter of the same basename is declared on the function.
func TestRustQualifiedGenericArgNotParamVetoed(t *testing.T) {
	src := `
pub fn f<Row>(x: Result<(), crate::data::Row>) {}
`
	_, edges := runRustExtract(t, "src/lib.rs", src)
	found := false
	for _, e := range edgesByKind(edges, graph.EdgeReferences) {
		if e.To == "unresolved::Row" {
			if got, _ := e.Meta["rust_type_path"].(string); got == "crate::data::Row" {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("qualified generic arg must be emitted despite <Row> param; refs=%v", edgeTargets(edgesByKind(edges, graph.EdgeReferences)))
	}
}
