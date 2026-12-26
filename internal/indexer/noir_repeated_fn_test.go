//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestNoirSaveOfRepeatedFnMatchesAFreshIndex(t *testing.T) {
	const types = "struct A {}\nstruct B {}\n\n"
	const implA = "impl A {\n    fn new() -> A {\n        A {}\n    }\n}\n\n"
	const implB = "impl B {\n    fn new() -> B {\n        B {}\n    }\n}\n"

	index := func(source string) (*Indexer, graph.Store, string) {
		dir := t.TempDir()
		path := filepath.Join(dir, "a.nr")
		writeFile(t, path, source)
		idx, store := newSQLiteIndexer(t)
		idx.SetRootPath(dir)
		_, err := idx.Index(dir)
		require.NoError(t, err)
		return idx, store, path
	}
	rows := func(store graph.Store) (nodes, edges []string) {
		for _, n := range store.AllNodes() {
			nodes = append(nodes, fmt.Sprintf("%s %s %s %d-%d", n.ID, n.Kind, n.Name, n.StartLine, n.EndLine))
		}
		for _, e := range store.AllEdges() {
			edges = append(edges, fmt.Sprintf("%s %s %s %d", e.From, e.Kind, e.To, e.Line))
		}
		sort.Strings(nodes)
		sort.Strings(edges)
		return nodes, edges
	}

	idx, store, path := index(types + implA)

	for _, save := range []struct {
		name, source string
		functions    []string
	}{
		{"the second new is added", types + implA + implB, []string{"a.nr::new", "a.nr::new_L11"}},
		{"the first new is removed", types + implB, []string{"a.nr::new"}},
	} {
		writeFile(t, path, save.source)
		_, err := idx.IncrementalReindexPaths(filepath.Dir(path), []string{path})
		require.NoError(t, err)

		_, fresh, _ := index(save.source)
		savedNodes, savedEdges := rows(store)
		freshNodes, freshEdges := rows(fresh)
		require.Equal(t, freshNodes, savedNodes, save.name)
		require.Equal(t, freshEdges, savedEdges, save.name)

		var functions []string
		for _, n := range store.AllNodes() {
			if n.Kind == graph.KindFunction {
				functions = append(functions, n.ID)
			}
		}
		require.ElementsMatch(t, save.functions, functions, save.name)
	}
}

func TestNoirExtractorVersionReachesUnchangedFiles(t *testing.T) {
	require.Equal(t, "noir", ExtractorLangForFile("src/main.nr"))
	require.Contains(t, merkleSaltFor("src/main.nr"), "|noir@2")
	require.Contains(t, ExtractorVersionStaleLangs(snapshotJSON(t, nil, "noir")), "noir")
}
