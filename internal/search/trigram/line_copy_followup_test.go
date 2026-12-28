package trigram

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIdentifierSearchUnicodeBoundaries(t *testing.T) {
	root, paths := boundedSearchFixture(t, 4, func(i int) string {
		switch i {
		case 0:
			return "xéβ\néβx\n_éβ\néβ٢\n"
		case 1:
			return "αéβ\n(éβ)\r\n"
		case 2:
			return "\xfféβ\xff\n"
		default:
			return "éβ-éβ\n"
		}
	})
	want := []Match{{Path: paths[1], Line: 2, Text: "(éβ)"}, {Path: paths[2], Line: 1, Text: "\xfféβ\xff"}, {Path: paths[3], Line: 1, Text: "éβ-éβ"}}
	cold, stats := GrepLiteralPathsBounded(t.Context(), root, paths, "éβ", 0, 0, nil)
	require.ElementsMatch(t, want, cold)
	require.False(t, stats.Incomplete)
	warm, warmStats := Build(root, paths).GrepLiteralBounded(t.Context(), "éβ", 0, 0, nil)
	require.ElementsMatch(t, want, warm)
	require.False(t, warmStats.Incomplete)
}

func TestWarmSearchPreservesMatchText(t *testing.T) {
	root, paths := boundedSearchFixture(t, 2, func(i int) string {
		if i == 0 {
			return "ignore\r\nneedle-É\r\nneedle-\xff\nignore\nneedle-last"
		}
		return "needle-other\n"
	})
	s := Build(root, paths)
	want := []Match{{Path: paths[0], Line: 2, Text: "needle-É"}, {Path: paths[0], Line: 3, Text: "needle-\xff"}, {Path: paths[0], Line: 5, Text: "needle-last"}, {Path: paths[1], Line: 1, Text: "needle-other"}}
	require.Equal(t, want, s.Grep("needle-", 0))
	require.Equal(t, want, s.GrepRegexp(regexp.MustCompile("(?i)^needle-(é|�|LAST|other)$"), nil, "", 0))
	require.Equal(t, []Match{want[1]}, s.Grep("\xff", 0))
}

func BenchmarkSearchLineCopyFollowup(b *testing.B) {
	root, paths := boundedSearchFixture(b, 128, func(int) string {
		return strings.Repeat("skuValue = 1; return another identifier;\n", 128) + "needle-end\n"
	})
	ctx := context.Background()
	s := Build(root, paths)
	re := regexp.MustCompile("^needle-end$")
	for _, tc := range []struct {
		name string
		run  func() int
		want int
	}{
		{"identifier", func() int { hits, _ := GrepLiteralPathsBounded(ctx, root, paths, "ku", 0, 0, nil); return len(hits) }, 0},
		{"warm_literal", func() int { return len(s.Grep("needle-end", 0)) }, len(paths)},
		{"warm_regexp", func() int { return len(s.GrepRegexp(re, nil, "", 0)) }, len(paths)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			if got := tc.run(); got != tc.want {
				b.Fatalf("got %d want %d", got, tc.want)
			}
			b.ReportAllocs()
			for b.Loop() {
				tc.run()
			}
		})
	}
}
