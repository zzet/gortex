package contracts

import "testing"

func TestIgnoreListMatch(t *testing.T) {
	cases := []struct {
		glob, id string
		want     bool
	}{
		{"http::GET::/v1/orders", "http::GET::/v1/orders", true},
		{"http::GET::/v1/orders", "http::GET::/v1/orders/1", false},
		{"http::*::/v2/**", "http::POST::/v2/a/b", true},
		{"http::*::/v2/*", "http::POST::/v2/a/b", false},
		{"http::*::/v2/*", "http::POST::/v2/a", true},
		{"env::OPTIONAL_*", "env::OPTIONAL_TOKEN", true},
		{"env::OPTIONAL_?", "env::OPTIONAL_AB", false},
		{"http::GET::/users/{id}", "http::GET::/users/{id}", true},
		{"http::GET::/a.b", "http::GET::/aXb", false},
	}
	for _, c := range cases {
		if got := NewIgnoreList([]string{c.glob}).Match(c.id); got != c.want {
			t.Errorf("%q vs %q: got %v, want %v", c.glob, c.id, got, c.want)
		}
	}
	if NewIgnoreList([]string{" ", ""}).Match("") {
		t.Error("a list of blank globs must match nothing")
	}
	// YAML `!!binary` decodes to invalid UTF-8; that glob is skipped, the rest still apply.
	if l := NewIgnoreList([]string{"\xff", "env::A"}); l.Match("\xff") || !l.Match("env::A") {
		t.Error("an invalid glob must be skipped without dropping the others")
	}
}
