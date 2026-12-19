package indexer

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func rawEdgeProofRemoveMarker(f *contractJobFixture, path string) {
	for _, node := range f.store.GetFileNodes(path) {
		if node.Kind == graph.KindFile {
			copied := *node
			copied.Meta = map[string]any{}
			for k, v := range node.Meta {
				if k != sourceRawEdgesFingerprintMeta {
					copied.Meta[k] = v
				}
			}
			f.store.AddNode(&copied)
		}
	}
}
func rawEdgeProofSave(t *testing.T, f *contractJobFixture, name, source string) *IndexResult {
	t.Helper()
	path := filepath.Join(f.root, name)
	writeFile(t, path, source)
	result, err := f.mi.IncrementalReindexRepo("fixture", []string{path})
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	return result
}
func rawEdgeProofRepoFactRows(t *testing.T, reader graph.RefFactsReader) []string {
	t.Helper()
	facts, err := reader.LoadRefFactsByFiles("fixture", nil)
	require.NoError(t, err)
	rows := make([]string, 0, len(facts))
	for _, fact := range facts {
		data, err := json.Marshal(fact)
		require.NoError(t, err)
		rows = append(rows, string(data))
	}
	sort.Strings(rows)
	return rows
}
