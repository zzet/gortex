package tsitter_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/golang"
)

// parens nests one expression in n pairs of parentheses, one level each.
func parens(n int) string { return strings.Repeat("(", n) + "1" + strings.Repeat(")", n) }

// chain adds n+1 terms. Each sum starts where the sum around it starts.
func chain(n int) string { return strings.Repeat("a+", n) + "a" }

func TestParseCtxLimitsNesting(t *testing.T) {
	const wrap = 4 // var_declaration, var_spec, expression_list and the literal
	const limit, slack = tsitter.MaxNesting, tsitter.MaxNesting / 8
	flat := strings.Repeat("var a = 1\n", limit)
	for _, tc := range []struct {
		name, src string
		tooDeep   bool
	}{
		{"flat file with many nodes", flat, false},
		{"at the limit", "var x = " + parens(limit-wrap) + "\n", false},
		{"past the slack", "var x = " + parens(limit+slack-wrap+1) + "\n", true},
		{"past the slack behind a flat part", flat + "var x = " + parens(limit+slack-wrap+1) + "\n" + flat, true},
		{"many nodes at the limit", "var x = " + strings.Repeat("(", limit-wrap-4) + "f(" + strings.Repeat("a+b,", limit) + "1)" + strings.Repeat(")", limit-wrap-4) + "\n", false},
		{"chain", "var x = " + chain(limit*4) + "\n", false},
		{"chain at the depth limit", "var x = " + chain(tsitter.MaxDepth-wrap) + "\n", false},
		{"chain past the depth limit", "var x = " + chain(tsitter.MaxDepth-wrap+1) + "\n", true},
		{"chain inside a nesting", "var x = " + strings.Repeat("(", limit/2) + chain(limit*2) + strings.Repeat(")", limit/2) + "\n", false},
		{"nesting inside a chain", "var x = " + parens(limit+slack) + "+" + chain(limit) + "\n", true},
		{"deep parts that do not add up", strings.Repeat("var x = "+parens(limit/2)+"\n", 5), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tsitter.NewParser()
			defer p.Close()
			p.SetLanguage(golang.GetLanguage())
			tree, err := p.ParseCtx(context.Background(), nil, []byte("package p\n"+tc.src))
			if err == nil {
				tree.Close()
			}
			if got := errors.Is(err, tsitter.ErrTooDeep); got != tc.tooDeep || (err != nil) != tc.tooDeep {
				t.Fatalf("too deep = %v (err %v), want %v", got, err, tc.tooDeep)
			}
		})
	}
}

// TestDeepTreeIsIndexed pins that climbing from a deep node does not search
// down from the root at every step.
func TestDeepTreeIsIndexed(t *testing.T) {
	for n, want := range map[int]bool{100: false, 2_000: true} {
		p := tsitter.NewParser()
		defer p.Close()
		p.SetLanguage(golang.GetLanguage())
		tree, err := p.ParseCtx(context.Background(), nil, []byte("package p\nvar x = "+parens(n)+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		defer tree.Close()
		if got := tsitter.Indexed(tree.RootNode()); got != want {
			t.Errorf("%d levels: indexed = %v, want %v", n, got, want)
		}
	}
}
