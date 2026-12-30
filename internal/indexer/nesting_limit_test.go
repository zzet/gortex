//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// TestIndexRecordsFileNestedTooDeeply pins that a file past the nesting limit
// is recorded as a failed parse, that the files beside it are indexed, and that
// it is indexed once its content allows it.
func TestIndexRecordsFileNestedTooDeeply(t *testing.T) {
	dir := t.TempDir()
	source := func(levels int) string {
		return "package p\n\nvar x = " + strings.Repeat("(", levels) + "1" + strings.Repeat(")", levels) + "\n\nfunc Deep() {}\n"
	}
	deep := filepath.Join(dir, "deep.go")
	writeFile(t, deep, source(6_000))
	writeFile(t, filepath.Join(dir, "chain.go"), "package p\n\nvar y = "+strings.Repeat("1 + ", 6_000)+"1\n\nfunc Chain() {}\n")
	writeFile(t, filepath.Join(dir, "next.go"), "package p\n\nfunc Next() {}\n")

	idx := newTestIndexer(graph.New())
	_, err := idx.Index(dir)
	require.NoError(t, err)

	n := idx.graph.GetNode("deep.go")
	require.NotNil(t, n)
	require.Equal(t, "parse_failed", n.Meta["skip_reason"])
	require.Contains(t, n.Meta["parse_error"], "nested too deeply")
	require.Nil(t, idx.graph.GetNode("deep.go::Deep"))
	require.NotNil(t, idx.graph.GetNode("chain.go::Chain"))
	require.NotNil(t, idx.graph.GetNode("next.go::Next"))

	writeFile(t, deep, source(10))
	_, err = idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.NotNil(t, idx.graph.GetNode("deep.go::Deep"))
}
