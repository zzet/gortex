package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestPerlExtractor_Module(t *testing.T) {
	src := []byte(`package My::Module;
use strict;
use warnings;
use List::Util qw(sum);

sub greet {
    my ($name) = @_;
    print "hello $name\n";
    log_call($name);
}

sub log_call {
    my ($n) = @_;
    print STDERR "called with $n\n";
}

1;
`)
	e := NewPerlExtractor()
	require.Equal(t, "perl", e.Language())

	res, err := e.Extract("Module.pm", src)
	require.NoError(t, err)

	var gotPkg, gotGreet, gotLog bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "My::Module":
			gotPkg = true
		case "greet":
			gotGreet = true
		case "log_call":
			gotLog = true
		}
	}
	var gotUse, gotCall bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::strict" {
			gotUse = true
		}
		if ed.Kind == graph.EdgeCalls && ed.To == "unresolved::log_call" {
			gotCall = true
		}
	}
	assert.True(t, gotPkg)
	assert.True(t, gotGreet)
	assert.True(t, gotLog)
	assert.True(t, gotUse)
	assert.True(t, gotCall)
}

func TestPerlExtractor_EmptyInput(t *testing.T) {
	res, err := NewPerlExtractor().Extract("e.pl", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestPerlExtractor_TextIsNoCode(t *testing.T) {
	src := []byte(`package Shape;
use v5.36;
use strict;
# sub hidden { }

=head1 SYNOPSIS

use this module to draw

sub example { draw() }

=cut

sub area {
    # calls helper()
    return compute(1);
}
__END__
sub ghost { }
`)
	res, err := NewPerlExtractor().Extract("Shape.pm", src)
	require.NoError(t, err)

	var names, links []string
	for _, n := range res.Nodes[1:] {
		names = append(names, n.Name)
	}
	for _, ed := range res.Edges {
		if ed.Kind != graph.EdgeDefines {
			links = append(links, ed.To)
		}
	}
	assert.Equal(t, []string{"Shape", "area"}, names)
	assert.Equal(t, []string{"unresolved::import::strict", "unresolved::compute"}, links)
}

func TestPerlExtractor_SeveralPackages(t *testing.T) {
	src := []byte(`package Shape;

sub area;
sub mean($;$);

sub new { init() }
sub area {
    return 1;
}
sub mean($;$) { 1 }

package Circle;
sub new { build() }

package Tiny {
    sub tiny { 1 }
}
sub after { 1 }
`)
	res, err := NewPerlExtractor().Extract("Shape.pm", src)
	require.NoError(t, err)

	got := map[string][2]int{}
	for _, n := range res.Nodes[1:] {
		got[n.ID] = [2]int{n.StartLine, n.EndLine}
	}
	assert.Equal(t, map[string][2]int{
		"Shape.pm::Shape":   {1, 11},
		"Shape.pm::new":     {6, 6},
		"Shape.pm::area":    {7, 9},
		"Shape.pm::mean":    {10, 10},
		"Shape.pm::Circle":  {12, 14},
		"Shape.pm::new_L13": {13, 13},
		"Shape.pm::Tiny":    {15, 17},
		"Shape.pm::tiny":    {16, 16},
		"Shape.pm::after":   {18, 18},
	}, got)

	callers := map[string]string{}
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeCalls {
			callers[ed.To] = ed.From
		}
	}
	assert.Equal(t, map[string]string{
		"unresolved::init":  "Shape.pm::new",
		"unresolved::build": "Shape.pm::new_L13",
	}, callers)
}

func TestPerlExtractor_Heredocs(t *testing.T) {
	src := []byte(`package Gen;
sub write_one {
    print $fh <<'EOF', <<~"END";
sub ghost { helper() }
=head1 NAME
__END__
EOF
        package Ghost;
        END
    done(1 <<WIDTH);
}
sub write_two { finish() }

package Child;
sub new { }
package Other;
sub new { my $self = SUPER::new(@_); init() }
`)
	res, err := NewPerlExtractor().Extract("Gen.pm", src)
	require.NoError(t, err)

	got := map[string][2]int{}
	for _, n := range res.Nodes[1:] {
		got[n.ID] = [2]int{n.StartLine, n.EndLine}
	}
	assert.Equal(t, map[string][2]int{
		"Gen.pm::Gen":       {1, 13},
		"Gen.pm::write_one": {2, 11},
		"Gen.pm::write_two": {12, 12},
		"Gen.pm::Child":     {14, 15},
		"Gen.pm::new":       {15, 15},
		"Gen.pm::Other":     {16, 18},
		"Gen.pm::new_L17":   {17, 17},
	}, got)

	var calls [][2]string
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeCalls {
			calls = append(calls, [2]string{ed.From, ed.To})
		}
	}
	assert.Equal(t, [][2]string{
		{"Gen.pm::write_one", "unresolved::done"},
		{"Gen.pm::write_two", "unresolved::finish"},
		{"Gen.pm::new_L17", "unresolved::init"},
	}, calls)
}

func TestPerlExtractor_QuoteLikeOperatorsAndVariablesAreNoCalls(t *testing.T) {
	src := []byte(`package Shape;
use List::Util qw(first any);
sub area {
    use POSIX qw(floor
        ceil);
    my @l = qw (a b c);
    my $s = q(text) . qq(a $b) . qx(ls);
    my $r = qr(^\d+$);
    $s =~ s(a)(b);
    $s =~ tr(a-z)(A-Z);
    $s =~ m(^x);
    $obj->y(1);
    $obj
        ->s(2);
    &y(3);
    &q(7);
    Text::q(6);
    return $ok && q(yes);
    return $ok &&
        m(no);
    my %h = (q => compute(1), m => 2);
    for my $item (@l) { }
    foreach my $s ( 1 ) { }
    $obj->$cb(4);
    $$self{x}->$name ( 5 );
    return real($s);
}
sub real { }
`)
	res, err := NewPerlExtractor().Extract("Shape.pm", src)
	require.NoError(t, err)

	var calls []string
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeCalls {
			calls = append(calls, ed.To)
		}
	}
	assert.Equal(t, []string{
		"unresolved::y", "unresolved::s", "unresolved::y", "unresolved::q", "unresolved::q",
		"unresolved::compute", "unresolved::real",
	}, calls)
}

func TestPerlExtractor_LogicalAndBeforeQuoteLikeIsNoCallCRLF(t *testing.T) {
	src := []byte("package P;\r\nsub f {\r\n    return $ok &&\r\n        q(no);\r\n    &q(1);\r\n}\r\n")
	res, err := NewPerlExtractor().Extract("P.pm", src)
	require.NoError(t, err)

	var calls []string
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeCalls {
			calls = append(calls, ed.To)
		}
	}
	assert.Equal(t, []string{"unresolved::q"}, calls)
}
