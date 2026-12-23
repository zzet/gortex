package graph

import "testing"

func TestUnresolvedSymbolName(t *testing.T) {
	for id, want := range map[string]string{
		"unresolved::Foo":                           "Foo",
		"unresolved::*.foo":                         "*.foo",
		"unresolved::import::a/b::c":                "import::a/b::c",
		"unresolved::extern::example.com/x::Foo":    "extern::example.com/x::Foo",
		"unresolved::lib/store/more.go::Store.Open": "Store.Open",
		"lib/store/more.go::Open":                   "",
	} {
		if got := UnresolvedSymbolName(id); got != want {
			t.Errorf("UnresolvedSymbolName(%q) = %q, want %q", id, got, want)
		}
	}
}
