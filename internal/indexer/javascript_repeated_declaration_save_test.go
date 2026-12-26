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

func javaScriptGraphRows(g graph.Store) []string {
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

func javaScriptFreshRows(t *testing.T, files map[string]string) []string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		writeFile(t, filepath.Join(dir, name), content)
	}
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return javaScriptGraphRows(store)
}

func TestIncrementalSaveKeepsRepeatedJavaScriptDeclarations(t *testing.T) {
	const constant = "export const init = 42;\n\n"
	const plain = "function setup() {\n  return 1;\n}\n"
	const nested = "function setup() {\n  const init = () => 1;\n  return init();\n}\n"
	const user = "import { init } from './a';\n\nexport function run() {\n  return init;\n}\n"

	dir := t.TempDir()
	path := filepath.Join(dir, "a.js")
	writeFile(t, path, constant+plain)
	writeFile(t, filepath.Join(dir, "b.js"), user)
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	declarations := func() []string {
		var ids []string
		for _, n := range store.GetFileNodes("a.js") {
			if n.Name == "init" {
				ids = append(ids, n.ID+" "+string(n.Kind))
			}
		}
		sort.Strings(ids)
		return ids
	}
	require.Equal(t, []string{"a.js::init variable"}, declarations())
	require.Equal(t, javaScriptFreshRows(t, map[string]string{"a.js": constant + plain, "b.js": user}), javaScriptGraphRows(store))

	importsConstant := func() bool {
		for _, e := range store.GetInEdges("a.js::init") {
			if e.From == "b.js" && e.Kind == graph.EdgeImports {
				return store.GetNode("a.js::init").Kind == graph.KindVariable
			}
		}
		return false
	}
	require.True(t, importsConstant())

	for _, step := range []struct {
		name, content string
		declarations  []string
		constant      bool
	}{
		{"second declaration added", constant + nested, []string{"a.js::init variable", "a.js::init_L4 function"}, true},
		{"first declaration removed", nested, []string{"a.js::init function"}, false},
	} {
		writeFile(t, path, step.content)
		_, err = idx.IncrementalReindexPaths(dir, []string{path})
		require.NoError(t, err)
		require.Equal(t, step.declarations, declarations(), step.name)
		require.Equal(t, step.constant, importsConstant(), step.name)
		require.Equal(t, javaScriptFreshRows(t, map[string]string{"a.js": step.content, "b.js": user}), javaScriptGraphRows(store), step.name)
	}
}

func TestJavaScriptUpgradeReadsUnchangedScriptsAgain(t *testing.T) {
	const script = "const init = 42;\n"
	const page = "<script>\n" + script + "</script>\n"
	files := map[string]string{
		"a.js": script, "b.jsx": script, "c.mjs": script, "d.cjs": script, "e.xsjs": script, "f.xsjslib": script,
		"g.html": page, "h.vue": page, "i.svelte": page, "j.astro": page,
	}
	dir := t.TempDir()
	for name, content := range files {
		writeFile(t, filepath.Join(dir, name), content)
	}
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	state, found, err := store.GetRepoIndexState("")
	require.NoError(t, err)
	require.True(t, found)
	state.ExtractorVersions = snapshotJSON(t, map[string]int{"javascript": 11, "html": 2, "vue": 6, "svelte": 5, "astro": 5})
	require.NoError(t, store.SetRepoIndexState(state))

	res, err := idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Equal(t, len(files), res.StaleFileCount)

	res, err = idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Zero(t, res.StaleFileCount)
}
