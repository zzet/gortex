package languages

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestJavaExtractor_EnumAndRecordConstructors(t *testing.T) {
	cases := []struct {
		name, src, ctor, receiver, memberOf string
	}{
		{"top-level enum", "enum Color { RED; Color(){} }", "A.java::Color.<init>", "Color", "A.java::Color"},
		{"nested enum", "class Outer {\n  enum Color { RED; Color(){} }\n}", "A.java::Color.<init>", "Color", "A.java::Color"},
		{"record", "record P(int x) { P(int x, int y){ this(x); } }", "A.java::P.<init>", "P", "A.java::P"},
		{"nested record", "class Outer {\n  record P(int x) { P(int x, int y){ this(x); } }\n}", "A.java::P.<init>", "P", "A.java::P"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nodes, edges := runJavaExtract(t, "A.java", tc.src)
			var receiver string
			found := false
			for _, n := range nodes {
				if n.ID == tc.ctor {
					found = true
					receiver, _ = n.Meta["receiver"].(string)
				}
			}
			if !found {
				t.Fatalf("no constructor node %s", tc.ctor)
			}
			if receiver != tc.receiver {
				t.Errorf("receiver = %q, want %q", receiver, tc.receiver)
			}
			var memberOf string
			for _, e := range edgesByKind(edges, graph.EdgeMemberOf) {
				if e.From == tc.ctor {
					memberOf = e.To
				}
			}
			if memberOf != tc.memberOf {
				t.Errorf("member_of = %q, want %q", memberOf, tc.memberOf)
			}
		})
	}
}

func TestJavaExtractor_NestedEnumAndRecordMembers(t *testing.T) {
	src := `class Outer {
  enum Color { RED(1); private final int code; Color(int v) { this.code = v; } }
  record Point(int x) { static int count; int twice() { return x * 2; } }
}`
	nodes, edges := runJavaExtract(t, "A.java", src)
	receivers := map[string]string{}
	for _, n := range nodes {
		receivers[n.ID], _ = n.Meta["receiver"].(string)
	}
	memberOf := map[string]string{}
	for _, e := range edgesByKind(edges, graph.EdgeMemberOf) {
		memberOf[e.From] = e.To
	}
	for _, tc := range []struct{ id, receiver, memberOf string }{
		{"A.java::Color.code", "Color", "A.java::Color"},
		{"A.java::Point.count", "Point", "A.java::Point"},
		{"A.java::twice", "Point", "A.java::Point"},
	} {
		receiver, found := receivers[tc.id]
		if !found {
			t.Errorf("no node %s", tc.id)
			continue
		}
		if receiver != tc.receiver {
			t.Errorf("%s: receiver = %q, want %q", tc.id, receiver, tc.receiver)
		}
		if memberOf[tc.id] != tc.memberOf {
			t.Errorf("%s: member_of = %q, want %q", tc.id, memberOf[tc.id], tc.memberOf)
		}
	}
}

func TestJavaExtractor_TopLevelEnumAndRecordFields(t *testing.T) {
	nodes, edges := runJavaExtract(t, "A.java", `enum E { A; int n; }
record R(int x) { static int c; }`)
	receivers := map[string]string{}
	for _, n := range nodes {
		receivers[n.ID], _ = n.Meta["receiver"].(string)
	}
	memberOf := map[string]string{}
	for _, e := range edgesByKind(edges, graph.EdgeMemberOf) {
		memberOf[e.From] = e.To
	}
	for _, tc := range []struct{ id, receiver, memberOf string }{
		{"A.java::E.n", "E", "A.java::E"},
		{"A.java::R.c", "R", "A.java::R"},
	} {
		receiver, found := receivers[tc.id]
		if !found {
			t.Errorf("no node %s", tc.id)
			continue
		}
		if receiver != tc.receiver {
			t.Errorf("%s: receiver = %q, want %q", tc.id, receiver, tc.receiver)
		}
		if memberOf[tc.id] != tc.memberOf {
			t.Errorf("%s: member_of = %q, want %q", tc.id, memberOf[tc.id], tc.memberOf)
		}
	}
}
