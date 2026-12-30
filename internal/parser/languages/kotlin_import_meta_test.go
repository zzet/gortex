package languages

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The file node lists the type names the file imports from exactly one place,
// without an alias; duplicates collapse, star imports and aliases list nothing.
func TestKotlinExtractor_ImportMeta(t *testing.T) {
	src := []byte("package app\n\nimport app.other.Test\nimport app.other.Test\nimport app.Util.run\nimport app.Thing as T\nimport app.misc.*\n\nfun use(t: Test) {}\n")
	e := NewKotlinExtractor()
	result, err := e.Extract("Use.kt", src)
	require.NoError(t, err)
	require.Equal(t, []string{"app.other.Test"}, result.Nodes[0].Meta["kotlin_imports"])

	result, err = e.Extract("Plain.kt", []byte("package app\n\nfun use(t: Test) {}\n"))
	require.NoError(t, err)
	require.Nil(t, result.Nodes[0].Meta["kotlin_imports"])
}
