//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func haskellGraphShape(store graph.Store) (nodes, edges []string) {
	for _, n := range store.AllNodes() {
		nodes = append(nodes, fmt.Sprintf("%s %s %s %d-%d", n.ID, n.Kind, n.Name, n.StartLine, n.EndLine))
	}
	for _, e := range store.AllEdges() {
		edges = append(edges, fmt.Sprintf("%s %s %s %s:%d", e.From, e.Kind, e.To, e.FilePath, e.Line))
	}
	slices.Sort(nodes)
	slices.Sort(edges)
	return nodes, edges
}

func TestIncrementalSaveKeepsHaskellInstancesApart(t *testing.T) {
	const class = "module Pretty where\n\nclass Pretty a where\n  pretty :: a -> String\n"
	const header = "module Types where\n\nimport Pretty\n\ndata A = A\ndata B = B\n\n"
	const instanceA = "instance Pretty A where\n  pretty _ = \"A\"\n\n"
	const instanceB = "instance Pretty B where\n  pretty _ = \"B\"\n"

	freshIndex := func(t *testing.T, body string) (nodes, edges []string) {
		t.Helper()
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "Pretty.hs"), class)
		writeFile(t, filepath.Join(dir, "Types.hs"), body)
		idx, store := newSQLiteIndexer(t)
		idx.SetRootPath(dir)
		_, err := idx.Index(dir)
		require.NoError(t, err)
		return haskellGraphShape(store)
	}

	dir := t.TempDir()
	types := filepath.Join(dir, "Types.hs")
	writeFile(t, filepath.Join(dir, "Pretty.hs"), class)
	writeFile(t, types, header+instanceA)
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	for _, step := range []struct {
		name, body string
		instances  []string
	}{
		{"second instance added", header + instanceA + instanceB, []string{"Types.hs::instance:Pretty", "Types.hs::instance:Pretty_L11"}},
		{"first instance removed", header + instanceB, []string{"Types.hs::instance:Pretty"}},
	} {
		writeFile(t, types, step.body)
		_, err = idx.IncrementalReindexPaths(dir, []string{types})
		require.NoError(t, err)

		var instances []string
		for _, n := range store.AllNodes() {
			if n.Meta["type_kind"] == "instance" {
				instances = append(instances, n.ID)
			}
		}
		slices.Sort(instances)
		require.Equal(t, step.instances, instances, step.name)

		wantNodes, wantEdges := freshIndex(t, step.body)
		nodes, edges := haskellGraphShape(store)
		require.Equal(t, wantNodes, nodes, step.name)
		require.Equal(t, wantEdges, edges, step.name)
	}
}

func TestHaskellExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, file := range []string{"src/Types.hs", "src/Types.lhs"} {
		require.Equal(t, "haskell", ExtractorLangForFile(file))
		require.Contains(t, merkleSaltFor(file), "|haskell@2")
	}
	require.Contains(t, ExtractorVersionStaleLangs(snapshotJSON(t, nil, "haskell")), "haskell")
}
