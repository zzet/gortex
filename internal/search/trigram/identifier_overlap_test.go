package trigram

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGrepLiteralOverlappingIdentifierBoundaries(t *testing.T) {
	for _, tc := range []struct {
		query, overlap, rejected, separated string
	}{
		{"a.a", "xa.a.a", "xa.a.aX", "xa.a a.a"},
		{"é.é", "xé.é.é", "xé.é.éX", "xé.é é.é"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			lines := []string{tc.overlap, tc.rejected, tc.separated, tc.query}
			root, paths := boundedSearchFixture(t, len(lines), func(i int) string {
				return lines[i] + "\n"
			})
			check := func(t *testing.T, matches []Match, stats BoundedSearchStats) {
				t.Helper()
				require.False(t, stats.Incomplete)
				got := make(map[string]string)
				for _, match := range matches {
					got[match.Path] = match.Text
				}
				require.Equal(t, map[string]string{
					paths[0]: tc.overlap,
					paths[2]: tc.separated,
					paths[3]: tc.query,
				}, got)
			}
			t.Run("cold", func(t *testing.T) {
				matches, stats := GrepLiteralPathsBounded(context.Background(), root, paths, tc.query, 24, 0, nil)
				check(t, matches, stats)
			})
			t.Run("warm", func(t *testing.T) {
				matches, stats := Build(root, paths).GrepLiteralBounded(context.Background(), tc.query, 24, 0, nil)
				check(t, matches, stats)
			})
		})
	}
}
