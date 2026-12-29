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

// TestStubKind pins the stub-id grammar: a kind counts only as the
// first or second "::"-separated segment, and only when "::" follows it.
func TestStubKind(t *testing.T) {
	t.Parallel()

	cases := []struct{ id, kind string }{
		// Legacy form, no repo prefix.
		{"stdlib::fmt::Errorf", StubKindStdlib},
		{"external_call::requests.get", StubKindExternalCall},
		{"builtin::go::len", StubKindBuiltin},
		{"module::lodash", StubKindModule},
		// Per-repo form.
		{"gortex::stdlib::fmt::Errorf", StubKindStdlib},
		{"gortex::external_call::requests.get", StubKindExternalCall},
		{"tree-sitter-dart::builtin::dart::print", StubKindBuiltin},
		{"gortex::module::lodash", StubKindModule},
		// The kind segment may end the id, and the repo prefix may be empty.
		{"stdlib::", StubKindStdlib},
		{"gortex::module::", StubKindModule},
		{"::builtin::go::len", StubKindBuiltin},
		// A leading kind wins over a second-segment one.
		{"builtin::stdlib::x", StubKindBuiltin},
		// Not stubs.
		{"", ""},
		{"stdlib", ""},
		{"stdlib:", ""},
		{"stdlib:fmt", ""},
		{"gortex::stdlib", ""},
		{"gortex::stdlib:fmt", ""},
		{"Stdlib::fmt", ""},
		{"stdlibs::fmt", ""},
		{"xmodule::lodash", ""},
		{"a::b::stdlib::fmt", ""},
		{"gortex/internal/graph/stub.go::StubKind", ""},
		{"unresolved::Foo", ""},
	}
	for _, c := range cases {
		if got := StubKind(c.id); got != c.kind {
			t.Errorf("StubKind(%q) = %q, want %q", c.id, got, c.kind)
		}
		if got := IsStub(c.id); got != (c.kind != "") {
			t.Errorf("IsStub(%q) = %v, want %v", c.id, got, c.kind != "")
		}
	}
}

// BenchmarkStubKind measures the per-candidate stub check the resolver
// runs while filtering name-lookup results, which are mostly
// first-party ids.
func BenchmarkStubKind(b *testing.B) {
	for _, bc := range []struct{ name, id string }{
		{"first_party", "gortex/internal/resolver/resolver.go::withoutAttributedTerminals"},
		{"repo_stub", "gortex::external_call::requests.get"},
		{"legacy_stub", "module::lodash"},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				StubKind(bc.id)
			}
		})
	}
}
