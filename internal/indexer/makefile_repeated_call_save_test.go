//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func makefileGraphRows(g graph.Store) []string {
	var rows []string
	for _, n := range g.AllNodes() {
		rows = append(rows, fmt.Sprintf("node %s %s %s %d-%d", n.ID, n.Kind, n.Name, n.StartLine, n.EndLine))
	}
	for _, e := range g.AllEdges() {
		rows = append(rows, fmt.Sprintf("edge %s %s %s %s:%d", e.From, e.Kind, e.To, e.FilePath, e.Line))
	}
	sort.Strings(rows)
	return rows
}

func makefileFreshRows(t *testing.T, content string) []string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "Makefile"), content)
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return makefileGraphRows(store)
}

func TestIncrementalSaveKeepsRepeatedMakefileCalls(t *testing.T) {
	const filler = "\techo 1\n\techo 2\n\techo 3\n\techo 4\n\techo 5\n\techo 6\n\techo 7\n"
	const call = "\t$(MAKE) lib\n"
	const lib = "\nlib:\n\techo lib\n"
	const once = "all:\n" + call + filler + "\techo done\n" + lib
	const twice = "all:\n" + call + filler + call + lib
	const second = "all:\n\techo 0\n" + filler + call + lib

	dir := t.TempDir()
	path := filepath.Join(dir, "Makefile")
	writeFile(t, path, once)
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	callLines := func() []int {
		var lines []int
		for _, e := range store.GetOutEdges("Makefile::all") {
			if e.Kind == graph.EdgeCalls && e.To == "Makefile::lib" {
				lines = append(lines, e.Line)
			}
		}
		sort.Ints(lines)
		return lines
	}
	require.Equal(t, []int{2}, callLines())
	require.Equal(t, makefileFreshRows(t, once), makefileGraphRows(store))

	for _, step := range []struct {
		name, content string
		lines         []int
	}{
		{"second call added", twice, []int{2, 10}},
		{"first call removed", second, []int{10}},
	} {
		writeFile(t, path, step.content)
		_, err = idx.IncrementalReindexPaths(dir, []string{path})
		require.NoError(t, err)
		require.Equal(t, step.lines, callLines(), step.name)
		require.Equal(t, makefileFreshRows(t, step.content), makefileGraphRows(store), step.name)
	}
}

func TestMakefileUpgradeReadsUnchangedMakefilesAgain(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0o755))
	for _, name := range []string{"Makefile", "GNUmakefile", "sub/makefile", "rules.mk", "rules.make"} {
		writeFile(t, filepath.Join(dir, name), "all:\n\t$(MAKE) lib\n\nlib:\n\techo lib\n")
	}
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	state, found, err := store.GetRepoIndexState("")
	require.NoError(t, err)
	require.True(t, found)
	state.ExtractorVersions = snapshotJSON(t, nil, "makefile")
	require.NoError(t, store.SetRepoIndexState(state))

	res, err := idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Equal(t, 5, res.StaleFileCount)

	res, err = idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Zero(t, res.StaleFileCount)
}
