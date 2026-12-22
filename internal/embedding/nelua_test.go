package embedding

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChunkSymbolNelua(t *testing.T) {
	for _, tc := range []struct{ lang, start, end string }{
		{"nelua", "local function tick()\n", "end\n"},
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
