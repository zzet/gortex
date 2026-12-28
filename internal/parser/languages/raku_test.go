package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRakuExtractor_ClassAndSubs(t *testing.T) {
	src := []byte(`use v6;
unit class Greeter;

has Str $.name;

method greet() {
    say "hi $.name";
}

sub shout($msg) {
    say $msg.uc;
}

multi sub handle(Int $x) { say "int" }
multi sub handle(Str $x) { say "str" }
`)
	e := NewRakuExtractor()
	require.Equal(t, "raku", e.Language())

	res, err := e.Extract("Greeter.rakumod", src)
	require.NoError(t, err)

	var gotClass, gotGreet, gotShout, gotHandle bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "Greeter":
			gotClass = true
		case "greet":
			gotGreet = true
		case "shout":
			gotShout = true
		case "handle":
			gotHandle = true
		}
	}
	assert.True(t, gotClass)
	assert.True(t, gotGreet)
	assert.True(t, gotShout)
	assert.True(t, gotHandle)
}

func TestRakuExtractor_RoleAndUse(t *testing.T) {
	src := []byte(`use Test;
role Printable {
    method print-me() { ... }
}
`)
	res, err := NewRakuExtractor().Extract("p.raku", src)
	require.NoError(t, err)

	var gotRole bool
	for _, n := range res.Nodes {
		if n.Name == "Printable" && n.Kind == graph.KindInterface {
			gotRole = true
		}
	}
	var gotUse bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::Test" {
			gotUse = true
		}
	}
	assert.True(t, gotRole)
	assert.True(t, gotUse)
}

func TestRakuExtractor_EmptyInput(t *testing.T) {
	res, err := NewRakuExtractor().Extract("e.raku", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestRakuExtractor_Ranges(t *testing.T) {
	src := []byte(`use v6.d;
use JSON::Fast:ver<0.19>;

unit class Shop::Cart;

class Item { ... }

=begin pod

    sub ghost() { }

=end pod

my class Item {
    method total(%opts = {}) {
        1
    }
    method !tax { "}" }
}
role Named {
    method total() { ... }
}
grammar Price {
    token TOP { <-["{]>+ '}' }
}
multi sub show(Int $x) { 1 }
multi show(Str $x) { 2 }
my sub isn't-empty($x) {
    say q:to/END/;
    sub ghost2() {
    END
}
enum Size <S M L>;
#` + "`" + `( sub ghost3() { }
)
method last() { 3 }
`)
	res, err := NewRakuExtractor().Extract("Cart.rakumod", src)
	require.NoError(t, err)

	got := map[string][2]int{}
	for _, n := range res.Nodes[1:] {
		got[n.ID] = [2]int{n.StartLine, n.EndLine}
	}
	assert.Equal(t, map[string][2]int{
		"Cart.rakumod::Shop::Cart":  {4, 37},
		"Cart.rakumod::Item":        {14, 19},
		"Cart.rakumod::total":       {15, 17},
		"Cart.rakumod::tax":         {18, 18},
		"Cart.rakumod::Named":       {20, 22},
		"Cart.rakumod::total_L21":   {21, 21},
		"Cart.rakumod::Price":       {23, 25},
		"Cart.rakumod::TOP":         {24, 24},
		"Cart.rakumod::show":        {26, 26},
		"Cart.rakumod::show_L27":    {27, 27},
		"Cart.rakumod::isn't-empty": {28, 32},
		"Cart.rakumod::Size":        {33, 33},
		"Cart.rakumod::last":        {36, 36},
	}, got)

	var imports []string
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports {
			imports = append(imports, ed.To)
		}
	}
	assert.Equal(t, []string{"unresolved::import::JSON::Fast"}, imports)
}

func TestRakuExtractor_Calls(t *testing.T) {
	src := []byte(`sub get-page($url) {
    my $page = fetch-url($url, :retry(3)); # ghost(1)
    if ($page) { $page.parse-all(1) }
    say "ghost(2)";
    &callback($page);
}
class Shop {
    method open() { self!unlock(1); self.greet(get-page("x")) }
}
`)
	res, err := NewRakuExtractor().Extract("shop.raku", src)
	require.NoError(t, err)

	var calls [][2]string
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeCalls {
			calls = append(calls, [2]string{ed.From, ed.To})
		}
	}
	assert.Equal(t, [][2]string{
		{"shop.raku::get-page", "unresolved::fetch-url"},
		{"shop.raku::get-page", "unresolved::*.parse-all"},
		{"shop.raku::open", "unresolved::*.unlock"},
		{"shop.raku::open", "unresolved::*.greet"},
		{"shop.raku::open", "unresolved::get-page"},
	}, calls)
}

func TestRakuExtractor_NamedToAndNegatedCalls(t *testing.T) {
	src := []byte(`sub copy-all($x, Int() $n, Str(Cool) $s) {
    move(:to(10), :to<archive>); # q:to/END/
    say "q:to/END/";
    store(qq:to:c/TXT/, Q:to<RAW>) if !is-valid($x) && ?has-any($x);
        ghost();
        TXT
    sub phantom() { }
    RAW
    $x.?close();
    $!callback();
    Files::remove(nqp::unbox_s($x));
}
sub declared(Int $x);
sub finish() { done-all() }
`)
	res, err := NewRakuExtractor().Extract("copy.raku", src)
	require.NoError(t, err)

	got := map[string][2]int{}
	for _, n := range res.Nodes[1:] {
		got[n.Name] = [2]int{n.StartLine, n.EndLine}
	}
	assert.Equal(t, map[string][2]int{"copy-all": {1, 12}, "declared": {13, 13}, "finish": {14, 14}}, got)

	calls := map[string][]string{}
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeCalls {
			calls[ed.From] = append(calls[ed.From], ed.To)
		}
	}
	assert.Equal(t, map[string][]string{
		"copy.raku::copy-all": {
			"unresolved::move", "unresolved::store", "unresolved::is-valid", "unresolved::has-any",
			"unresolved::*.close", "unresolved::remove",
		},
		"copy.raku::finish": {"unresolved::done-all"},
	}, calls)
}
