package languages

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser/tsitter"
)

// TestStalledParseEnds pins that a parse which stops moving forward ends by
// itself and not by the timeout. The grammar never finishes this unfinished
// match and takes more memory the longer it runs.
func TestStalledParseEnds(t *testing.T) {
	src := "let f =\n    match immutQuery with\n    | CallJoin([ F(A, B)\n                 G([A\n                 "
	_, err := NewFSharpExtractor().Extract("a.fs", []byte(src))
	require.ErrorIs(t, err, tsitter.ErrStalled)
}
