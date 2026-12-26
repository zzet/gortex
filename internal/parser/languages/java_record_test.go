package languages

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// javaRecordSource is the record shape from issue #3210: a record with two
// components and a compact constructor that makes a call.
const javaRecordSource = `package com.app;

public record Point(int x, int y) {
    public Point {
        validate(x);
    }

    int sum() { return x + y; }
}
`

// javaRecordNode returns the first node with the given ID, or nil.
func javaRecordNode(nodes []*graph.Node, id string) *graph.Node {
	for _, n := range nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

// javaRecordHasEdge reports whether an edge with the given (from, to, kind)
// exists.
func javaRecordHasEdge(edges []*graph.Edge, from, to string, kind graph.EdgeKind) bool {
	for _, e := range edgesByKind(edges, kind) {
		if e.From == from && e.To == to {
			return true
		}
	}
	return false
}

// TestJavaExtractor_RecordCompactConstructor covers the node identity of a
// compact constructor: it must land on the same `<file>::<Record>.<init>` ID
// an explicit canonical constructor gets, carry the record as its receiver,
// and own the calls made in its body.
func TestJavaExtractor_RecordCompactConstructor(t *testing.T) {
	nodes, edges := runJavaExtract(t, "Point.java", javaRecordSource)
	const ctorID = "Point.java::Point.<init>"
	ctor := javaRecordNode(nodes, ctorID)
	if ctor == nil {
		t.Fatalf("compact constructor node %q was not extracted", ctorID)
	}
	if ctor.Kind != graph.KindMethod {
		t.Errorf("compact constructor kind = %s, want %s", ctor.Kind, graph.KindMethod)
	}
	if got, _ := ctor.Meta["receiver"].(string); got != "Point" {
		t.Errorf("compact constructor receiver = %q, want %q", got, "Point")
	}
	if !javaRecordHasEdge(edges, ctorID, "Point.java::Point", graph.EdgeMemberOf) {
		t.Errorf("compact constructor has no member_of edge to the record")
	}
	// The call inside the compact constructor must be attributed to it.
	if !javaRecordHasEdge(edges, ctorID, "unresolved::*.validate", graph.EdgeCalls) {
		t.Errorf("call inside the compact constructor has no caller edge from %q", ctorID)
	}
}

// TestJavaExtractor_RecordCompactConstructorMatchesCanonicalID pins the
// identity rule: a canonical constructor written out by hand and a compact
// constructor must produce the same node ID for the same record.
func TestJavaExtractor_RecordCompactConstructorMatchesCanonicalID(t *testing.T) {
	const canonical = `package com.app;

public record Point(int x, int y) {
    public Point(int x, int y) {
        this.x = x;
        this.y = y;
    }
}
`
	nodes, edges := runJavaExtract(t, "Point.java", canonical)
	const ctorID = "Point.java::Point.<init>"
	ctor := javaRecordNode(nodes, ctorID)
	if ctor == nil {
		t.Fatalf("canonical constructor node %s was not extracted", ctorID)
	}
	if got, _ := ctor.Meta["receiver"].(string); got != "Point" {
		t.Errorf("canonical constructor receiver = %q, want %q", got, "Point")
	}
	if !javaRecordHasEdge(edges, ctorID, "Point.java::Point", graph.EdgeMemberOf) {
		t.Errorf("canonical constructor has no member_of edge to the record")
	}
	params := map[string]bool{}
	for _, e := range edgesByKind(edges, graph.EdgeParamOf) {
		if e.To != ctorID {
			continue
		}
		if p := javaRecordNode(nodes, e.From); p != nil && p.Kind == graph.KindParam {
			params[p.Name] = true
		}
	}
	if len(params) != 2 || !params["x"] || !params["y"] {
		t.Errorf("canonical constructor parameter nodes = %v, want x and y", params)
	}
}

// TestJavaExtractor_RecordComponents covers record components: each one is a
// field of the record, with the component type as its field type.
func TestJavaExtractor_RecordComponents(t *testing.T) {
	nodes, edges := runJavaExtract(t, "Point.java", javaRecordSource)
	if javaRecordNode(nodes, "Point.java::Point") == nil {
		t.Fatalf("record type node Point.java::Point was not extracted")
	}
	for _, name := range []string{"x", "y"} {
		id := "Point.java::Point." + name
		n := javaRecordNode(nodes, id)
		if n == nil {
			t.Fatalf("record component %q was not extracted as node %q", name, id)
		}
		if n.Kind != graph.KindField {
			t.Errorf("component %s kind = %s, want %s", name, n.Kind, graph.KindField)
		}
		if got, _ := n.Meta["receiver"].(string); got != "Point" {
			t.Errorf("component %s receiver = %q, want %q", name, got, "Point")
		}
		if got, _ := n.Meta["field_type"].(string); got != "int" {
			t.Errorf("component %s field_type = %q, want %q", name, got, "int")
		}
		if !javaRecordHasEdge(edges, id, "Point.java::Point", graph.EdgeMemberOf) {
			t.Errorf("component %s has no member_of edge to the record", name)
		}
	}
}

// TestJavaExtractor_RecordShapes covers nested, generic and implementing
// records: the type node, its component, and the members it owns.
func TestJavaExtractor_RecordShapes(t *testing.T) {
	cases := []struct {
		name, src, record, component, method string
	}{
		{"nested", "class Outer {\n  record Inner(int a) { int twice() { return a * 2; } }\n}", "A.java::Inner", "A.java::Inner.a", "A.java::twice"},
		{"generic", "record Box<T>(T value) { T get() { return value; } }", "A.java::Box", "A.java::Box.value", "A.java::get"},
		{"implements", "record Sq(int side) implements Shape { public int area() { return side * side; } }", "A.java::Sq", "A.java::Sq.side", "A.java::area"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nodes, edges := runJavaExtract(t, "A.java", tc.src)
			record := javaRecordNode(nodes, tc.record)
			if record == nil || record.Kind != graph.KindType {
				t.Fatalf("no type node %s", tc.record)
			}
			for _, id := range []string{tc.component, tc.method} {
				if !javaRecordHasEdge(edges, id, tc.record, graph.EdgeMemberOf) {
					t.Errorf("%s has no member_of edge to %s", id, tc.record)
				}
			}
		})
	}
}

// TestJavaExtractor_RecordImplementsOwner pins the owner of a record's
// implements clause: the record, not the file.
func TestJavaExtractor_RecordImplementsOwner(t *testing.T) {
	_, edges := runJavaExtract(t, "A.java", "record Sq(int side) implements Shape {}")
	if !javaRecordHasEdge(edges, "A.java::Sq", "unresolved::Shape", graph.EdgeReferences) {
		t.Errorf("implements clause is not owned by the record")
	}
}

// TestJavaExtractor_AnonymousClassMethodInRecord keeps a method of an
// anonymous class from being counted as a member of the surrounding record.
func TestJavaExtractor_AnonymousClassMethodInRecord(t *testing.T) {
	_, edges := runJavaExtract(t, "A.java", "record R(int x) {\n  Runnable task() {\n    return new Runnable() {\n      public void run() {}\n    };\n  }\n}")
	if javaRecordHasEdge(edges, "A.java::run", "A.java::R", graph.EdgeMemberOf) {
		t.Errorf("anonymous class method is a member of the record")
	}
}

// TestJavaExtractor_RecordConfigurationProperties covers the Spring config
// stamp on a record.
func TestJavaExtractor_RecordConfigurationProperties(t *testing.T) {
	nodes, _ := runJavaExtract(t, "A.java", `@ConfigurationProperties(prefix = "app")
record Props(String name) {}`)
	record := javaRecordNode(nodes, "A.java::Props")
	if record == nil {
		t.Fatal("no type node A.java::Props")
	}
	if keys, _ := record.Meta["spring_config_keys"].([]string); len(keys) != 1 || keys[0] != "app.*" {
		t.Errorf("spring_config_keys = %v, want [app.*]", keys)
	}
}

// TestJavaExtractor_RecordComponentKeepsOtherReceivers gives a record component
// the name of a field and of a `var` in another class of the file: calls on those
// keep their own type.
func TestJavaExtractor_RecordComponentKeepsOtherReceivers(t *testing.T) {
	for name, src := range map[string]string{
		"field":        "class Service {\n  record Request(String repo) {}\n  private final OrderRepo repo;\n  void run() { repo.save(); }\n}",
		"other record": "record Request(Other repo) {}\nclass Service {\n  private final OrderRepo repo;\n  void run() { repo.save(); }\n}",
		"var":          "class Service {\n  record Request(Other repo) {}\n  void run() { var repo = new OrderRepo(); repo.save(); }\n}",
	} {
		t.Run(name, func(t *testing.T) {
			_, edges := runJavaExtract(t, "A.java", src)
			for _, e := range edgesByKind(edges, graph.EdgeCalls) {
				if e.To != "unresolved::*.save" {
					continue
				}
				if got := e.Meta["receiver_type"]; got != "OrderRepo" {
					t.Errorf("receiver type = %v, want OrderRepo", got)
				}
				return
			}
			t.Fatal("no call to save")
		})
	}
}
