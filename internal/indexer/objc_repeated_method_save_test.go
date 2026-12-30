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

func objcGraphRows(g graph.Store) []string {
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

func objcFreshRows(t *testing.T, name, content string) []string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, name), content)
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return objcGraphRows(store)
}

func TestIncrementalSaveKeepsRepeatedObjCMethods(t *testing.T) {
	const first = "@implementation A\n- (void)run {\n    [self first];\n}\n@end\n\n"
	const second = "@implementation B\n- (void)run {\n    [self second];\n}\n@end\n\n"
	const targets = "@implementation T\n- (void)first {\n}\n- (void)second {\n}\n@end\n"

	for _, name := range []string{"a.m", "a.mm"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			writeFile(t, path, first+targets)
			idx, store := newSQLiteIndexer(t)
			idx.SetRootPath(dir)
			_, err := idx.Index(dir)
			require.NoError(t, err)

			callees := func() []string {
				var out []string
				for _, n := range store.AllNodes() {
					if n.Name != "run" {
						continue
					}
					for _, e := range store.GetOutEdges(n.ID) {
						if e.Kind == graph.EdgeReferences {
							out = append(out, fmt.Sprintf("%s:%d", n.ID, e.Line))
						}
					}
				}
				sort.Strings(out)
				return out
			}
			require.Equal(t, []string{name + "::run:3"}, callees())
			require.Equal(t, objcFreshRows(t, name, first+targets), objcGraphRows(store))

			for _, step := range []struct {
				label, content string
				callees        []string
			}{
				{"second method added", first + second + targets, []string{name + "::run:3", name + "::run_L8:9"}},
				{"first method removed", second + targets, []string{name + "::run:3"}},
			} {
				writeFile(t, path, step.content)
				_, err = idx.IncrementalReindexPaths(dir, []string{path})
				require.NoError(t, err)
				require.Equal(t, step.callees, callees(), step.label)
				require.Equal(t, objcFreshRows(t, name, step.content), objcGraphRows(store), step.label)
			}
		})
	}
}
