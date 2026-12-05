package graph

import "testing"

func TestJSBinding_FastAndSlowParity(t *testing.T) {
	cases := []struct {
		bindings string
		local    string
		want     string
	}{
		{"", "", ""},
		{"", "foo", ""},
		{"   ", "", ""},
		{"   ", "foo", ""},
		{"foo", "foo", "foo"},
		{"foo:bar", "foo", "bar"},
		{"f10 f1", "f1", "f1"},
		{"f10:orig10 f1:orig1", "f1", "orig1"},
		{"  foo   bar:baz  ", "bar", "baz"},
		{"foo:bar:baz", "foo", "bar:baz"},
		{"foo:bar:baz", "foo:bar", ""},
		{"foo:", "foo", ""},
		{"foo: foo:bar", "foo", ""},
		{":bar", "", "bar"},
		{"a\tb", "b", "b"},
		{"\t foo:bar", "foo", "bar"},
		{"foo:a\u00a0b", "foo", "a"},
		{"café:orig", "café", "orig"},
		{"foo\x00bar", "foo\x00bar", "foo\x00bar"},
		{"foo\x7fbar", "foo\x7fbar", "foo\x7fbar"},
	}
	for _, tc := range cases {
		got := JSBinding(tc.bindings, tc.local)
		slow := jsBindingSlow(tc.bindings, tc.local)
		if got != tc.want || got != slow {
			t.Errorf("JSBinding(%q, %q) = %q (slow=%q), want %q", tc.bindings, tc.local, got, slow, tc.want)
		}
	}
}
