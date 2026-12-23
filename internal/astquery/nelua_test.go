package astquery

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNeluaSourcePatterns(t *testing.T) {
	for _, tc := range []struct{ lang, src, pattern string }{
		{"nelua", "local function redraw() render() end", "(function_declaration name: (identifier) @match)"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			res, err := RunOnSource(t.Context(), Options{Pattern: tc.pattern}, "view."+tc.lang, tc.lang, []byte(tc.src))
			require.NoError(t, err)
			require.Equal(t, 1, res.Total)
		})
	}
}
