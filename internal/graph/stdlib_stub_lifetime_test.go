package graph

import (
	"reflect"
	"testing"
)

// A stdlib symbol stub whose last reference sits in the replaced file goes,
// with its own membership and the module it was the last member of. Any other
// edge — another file's call or dataflow, another repository's binding, a
// payload row, an import of the module, a live sibling member, a membership
// the attribution did not write — keeps what it touches.
func TestOrphanedPathlessStubsRetiresStdlibMembership(t *testing.T) {
	const (
		covered = "repo/a.go"
		owner   = "repo/a.go::A"
		peer    = "repo/b.go::B"
		symbol  = "repo::stdlib::strings::ToLower"
		sibling = "repo::stdlib::strings::TrimSpace"
		module  = "repo::module::go:strings"
	)
	membership := func(from string) *Edge {
		return &Edge{From: from, To: module, Kind: EdgeMemberOf, Origin: OriginASTResolved}
	}
	both := []string{module, symbol}
	for _, tc := range []struct {
		name         string
		edges        []*Edge
		payloadEdges []*Edge
		want         []string
	}{
		{name: "last reference", want: both},
		{name: "other-file incoming", edges: []*Edge{{From: peer, To: symbol, Kind: EdgeCalls, FilePath: "repo/b.go"}}},
		{name: "other-file outgoing", edges: []*Edge{{From: symbol, To: peer, Kind: EdgeValueFlow, FilePath: "repo/b.go"}}},
		{name: "other repository", edges: []*Edge{{From: "other/c.go::C", To: symbol, Kind: EdgeCalls, FilePath: "other/c.go"}}},
		{name: "pending binding", edges: []*Edge{{From: peer, To: symbol, Kind: EdgeCalls, FilePath: "repo/b.go", Provisional: true}}},
		{name: "payload reference", payloadEdges: []*Edge{{From: owner, To: symbol, Kind: EdgeCalls, FilePath: covered}}},
		{name: "payload module member", payloadEdges: []*Edge{membership("repo::stdlib::strings::ToUpper")}, want: []string{symbol}},
		{name: "live sibling", edges: []*Edge{membership(sibling), {From: peer, To: sibling, Kind: EdgeCalls, FilePath: "repo/b.go"}}, want: []string{symbol}},
		{name: "module imported", edges: []*Edge{{From: peer, To: module, Kind: EdgeImports, FilePath: "repo/b.go"}}, want: []string{symbol}},
		{name: "foreign membership", edges: []*Edge{{From: symbol, To: "repo::module::go:bytes", Kind: EdgeMemberOf, Origin: OriginASTResolved}}},
		{name: "unknown origin", edges: []*Edge{{From: symbol, To: module, Kind: EdgeMemberOf}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := New()
			edges := []*Edge{
				{From: owner, To: symbol, Kind: EdgeCalls, FilePath: covered},
				{From: symbol, To: owner, Kind: EdgeValueFlow, FilePath: covered, Origin: OriginASTResolved},
			}
			if tc.name != "unknown origin" && tc.name != "foreign membership" {
				edges = append(edges, membership(symbol))
			}
			g.AddBatch([]*Node{
				{ID: owner, Kind: KindFunction, Name: "A", FilePath: covered},
				{ID: peer, Kind: KindFunction, Name: "B", FilePath: "repo/b.go"},
				{ID: "other/c.go::C", Kind: KindFunction, Name: "C", FilePath: "other/c.go"},
				{ID: symbol, Kind: KindFunction, Name: "ToLower", Language: "go", RepoPrefix: "repo"},
				{ID: sibling, Kind: KindFunction, Name: "TrimSpace", Language: "go", RepoPrefix: "repo"},
				{ID: "repo::module::go:bytes", Kind: KindModule, Name: "bytes", Language: "go", RepoPrefix: "repo"},
				{ID: module, Kind: KindModule, Name: "strings", Language: "go", RepoPrefix: "repo"},
			}, append(edges, tc.edges...))
			payloadNodes := []*Node{{ID: owner, Kind: KindFunction, Name: "A", FilePath: covered}}
			got := OrphanedPathlessStubs(g, map[string]struct{}{covered: {}}, payloadNodes, tc.payloadEdges)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("orphans = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStdlibStubModule(t *testing.T) {
	for id, want := range map[string]string{
		"repo::stdlib::strings::ToLower":     "repo::module::go:strings",
		"repo::stdlib::net/http::NewRequest": "repo::module::go:net/http",
		"stdlib::fmt::Errorf":                "module::go:fmt",
		"repo::builtin::go::len":             "",
		"repo/a.go::A":                       "",
		"repo::stdlib::strings":              "",
	} {
		got, ok := StdlibStubModule(id)
		if got != want || ok != (want != "") {
			t.Errorf("StdlibStubModule(%q) = %q, %v; want %q", id, got, ok, want)
		}
	}
}
