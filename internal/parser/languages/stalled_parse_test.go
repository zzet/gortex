package languages

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/tsitter"
)

// TestStalledParseEnds pins that a parse which stops moving forward ends by
// itself and not by the timeout. The Pkl grammar never finishes this source,
// which is cut off inside a call.
func TestStalledParseEnds(t *testing.T) {
	reg := parser.NewRegistry()
	RegisterAll(reg)
	pkl, ok := reg.GetByLanguage("pkl")
	require.True(t, ok)
	_, err := pkl.Extract("a.pkl", []byte("open class Base\n"+
		"class Derived extends Base\n"+
		"class Other\n"+
		"\n"+
		"class X {\n"+
		"  function o(o: Any): Any = o\n"+
		"\n"+
		"  function s(s: String, ss: String): String = s + ss\n"+
		"\n"+
		"  function b(b: Boolean, c: Boolean): Boolean = b.xor(c"))
	require.ErrorIs(t, err, tsitter.ErrStalled)
}
