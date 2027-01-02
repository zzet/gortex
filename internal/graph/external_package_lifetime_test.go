package graph

import (
	"reflect"
	"testing"
)

func TestRetirableExternalPackageNodes(t *testing.T) {
	const call, module = "external-call::dep::x.org/z", "module::go:x.org/z"
	member := func(name string) *Edge {
		return &Edge{From: "dep::x.org/z::" + name, To: module, Kind: EdgeMemberOf, Origin: OriginASTResolved}
	}
	build := func(edges ...*Edge) *Graph {
		g := New()
		g.AddBatch([]*Node{
			{ID: "a.go::A", Kind: KindFunction, Name: "A", FilePath: "a.go"},
			{ID: call, Kind: KindModule, Name: "x.org/z", FilePath: "external-call::dep:x.org/z"},
			{ID: module, Kind: KindModule, Name: "z"},
			{ID: "dep::x.org/z::Info", Kind: KindFunction, Name: "Info"},
			{ID: "dep::x.org/z::Warn", Kind: KindFunction, Name: "Warn"},
		}, append(edges, member("Info"), member("Warn")))
		return g
	}
	all := []string{"dep::x.org/z::Info", "dep::x.org/z::Warn", call, module}
	use := &Edge{From: "a.go::A", To: call, Kind: EdgeCalls, FilePath: "a.go", Line: 3}
	waits := &Edge{From: "dep::x.org/z::Info", To: "a.go::A", Kind: EdgeValueFlow, FilePath: "a.go", Line: 3}
	direct := &Edge{From: "a.go::A", To: "dep::x.org/z::Info", Kind: EdgeCalls, FilePath: "a.go", Line: 4}
	inA := func(e *Edge) bool { return e.FilePath == "a.go" }
	for _, tc := range []struct {
		name  string
		edges []*Edge
		gone  func(*Edge) bool
		want  []string
	}{
		{"unused", nil, nil, all},
		{"called", []*Edge{use}, nil, nil},
		{"call is being removed", []*Edge{use, waits}, inA, all},
		{"dataflow still waits for a function", []*Edge{waits}, nil, []string{"dep::x.org/z::Warn", call}},
		{"a function is called directly", []*Edge{direct}, nil, []string{"dep::x.org/z::Warn", call}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RetirableExternalPackageNodes(build(tc.edges...), []string{call}, tc.gone)
			if len(got)+len(tc.want) > 0 && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExternalPackageCallNode(t *testing.T) {
	for id, want := range map[string]string{
		"external-call::external::lodash": "external-call::external::lodash",
		"dep::x.org/z::Info":              "external-call::dep::x.org/z",
		"dep::x.org/z":                    "", // a dependency that go.mod names
		"repo::stdlib::fmt::Println":      "",
		"a.go::A":                         "",
	} {
		if got, ok := ExternalPackageCallNode(id); got != want || ok != (want != "") {
			t.Errorf("ExternalPackageCallNode(%q) = %q, %t", id, got, ok)
		}
	}
}
