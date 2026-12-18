package embedding

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChunkSymbolImba(t *testing.T) {
	for _, tc := range []struct{ lang, start, end string }{
		{"imba", "def tick\n", ""},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			src := tc.start + strings.Repeat("\tstep()\n", 24) + tc.end
			chunks := ChunkSymbol([]byte(src), tc.lang, "tick", ChunkOptions{ThresholdLines: 5, WindowLines: 5})
			require.Greater(t, len(chunks), 1)
			var full strings.Builder
			for _, chunk := range chunks {
				full.WriteString(chunk.Text)
			}
			assert.Equal(t, src, full.String())
		})
	}
}

func TestChunkSymbolImbaDoFunction(t *testing.T) {
	const header = "const f = do(x, y)\n"
	src := header + strings.Repeat("    step(x,y)\n", 12)
	chunks := ChunkSymbol([]byte(src), "imba", "f", ChunkOptions{ThresholdLines: 4, WindowLines: 3})
	require.Len(t, chunks, 4)
	var out strings.Builder
	for _, c := range chunks {
		assert.Equal(t, 3, strings.Count(c.Text, "step("))
		out.WriteString(c.Text)
	}
	assert.Equal(t, src, out.String())
}
