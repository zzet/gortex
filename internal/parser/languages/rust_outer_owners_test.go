package languages

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Every member keeps its path, so a file with many globs and many impl blocks
// must not multiply the two.
func TestRustOuterOwnerPathsStaySmall(t *testing.T) {
	var src strings.Builder
	fmt.Fprintf(&src, "use %s::{%s};\n", strings.Repeat("a", 2000), strings.Repeat("*,", 200))
	for i := range 300 {
		fmt.Fprintf(&src, "use m%d::*;\n", i)
	}
	for i := range 50 {
		fmt.Fprintf(&src, "impl A%d { fn f(&self) {} }\n", i)
	}
	result, err := NewRustExtractor().Extract("src/ops.rs", []byte(src.String()))
	require.NoError(t, err)
	members, size := 0, 0
	for _, e := range result.Edges {
		if e.Kind == graph.EdgeMemberOf {
			path, _ := e.Meta["rust_path"].(string)
			members++
			size += len(path)
		}
	}
	require.Equal(t, 50, members)
	require.Less(t, size, src.Len())
}
