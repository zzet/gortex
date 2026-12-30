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

func phpAnonymousGraphRows(g graph.Store) []string {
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

func phpAnonymousFreshRows(t *testing.T, content string) []string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "pick.php"), content)
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return phpAnonymousGraphRows(store)
}

func TestIncrementalSaveKeepsRepeatedPHPAnonymousClasses(t *testing.T) {
	const left = "new class { public function run() { left(); } }"
	const right = "new class { public function run() { right(); } }"
	const head = "<?php\nfunction left() {}\nfunction right() {}\nfunction pick($x) {\n"
	const once = head + "    return " + left + ";\n}\n"
	const twice = head + "    return $x ? " + left + " : " + right + ";\n}\n"
	const second = head + "    return " + right + ";\n}\n"

	dir := t.TempDir()
	path := filepath.Join(dir, "pick.php")
	writeFile(t, path, once)
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	methods := func() []string {
		var ids []string
		for _, n := range store.AllNodes() {
			if n.Kind == graph.KindMethod {
				ids = append(ids, n.ID)
			}
		}
		sort.Strings(ids)
		return ids
	}
	first := "pick.php::class@anonymous:5.run"
	require.Equal(t, []string{first}, methods())
	require.Equal(t, phpAnonymousFreshRows(t, once), phpAnonymousGraphRows(store))

	for _, step := range []struct {
		name, content string
		methods       []string
	}{
		{"second class added", twice, []string{first, "pick.php::class@anonymous:5_L5.run"}},
		{"first class removed", second, []string{first}},
	} {
		writeFile(t, path, step.content)
		_, err = idx.IncrementalReindexPaths(dir, []string{path})
		require.NoError(t, err)
		require.Equal(t, step.methods, methods(), step.name)
		require.Equal(t, phpAnonymousFreshRows(t, step.content), phpAnonymousGraphRows(store), step.name)
	}
}

func TestPHPUpgradeReadsUnchangedPHPFilesAgain(t *testing.T) {
	dir := t.TempDir()
	names := []string{"a.php", "b.phtml", "c.module", "d.install", "e.inc", "f.theme", "g.profile", "h.engine"}
	for _, name := range names {
		writeFile(t, filepath.Join(dir, name), "<?php\nreturn new class { public function run() {} };\n")
	}
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	state, found, err := store.GetRepoIndexState("")
	require.NoError(t, err)
	require.True(t, found)
	state.ExtractorVersions = snapshotJSON(t, map[string]int{"php": 6})
	require.NoError(t, store.SetRepoIndexState(state))

	res, err := idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Equal(t, len(names), res.StaleFileCount)

	res, err = idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Zero(t, res.StaleFileCount)
}
