package indexer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"go.uber.org/zap"
)

func coldReceiptFixture(t *testing.T) (*Indexer, *store_sqlite.Store, string) {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	idx := New(store, newTestRegistry(), config.IndexConfig{}, zap.NewNop())
	idx.SetRepoPrefix("repo")
	root := t.TempDir()
	idx.storeRootPath(root)
	t.Cleanup(func() { idx.Close(); require.NoError(t, store.Close()) })
	return idx, store, root
}

func writeColdReceiptFile(t *testing.T, root, name, body string) (string, int64) {
	t.Helper()
	path := filepath.Join(root, name)
	require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	info, err := os.Stat(path)
	require.NoError(t, err)
	return path, info.ModTime().UnixNano()
}

func coldReceiptGraphRows(t *testing.T, store graph.Store) map[string]string {
	t.Helper()
	rows := make(map[string]string)
	var ids []string
	for _, node := range store.AllNodes() {
		encoded, err := json.Marshal(node)
		require.NoError(t, err)
		rows["node:"+node.ID] = string(encoded)
		ids = append(ids, node.ID)
	}
	for _, edges := range store.GetOutEdgesByNodeIDs(ids) {
		for _, edge := range edges {
			encoded, err := json.Marshal(edge)
			require.NoError(t, err)
			rows["edge:"+string(encoded)] = string(encoded)
		}
	}
	return rows
}

// Embed only the base Store method set: the real SQLite backend supplies
// graph behavior but cannot accidentally promote its optional Deleter.
type manifestReplacerWithoutDelete struct {
	graph.Store
	graph.FileMtimeReader
	replacer     graph.FileMtimeReplacer
	replaceCalls int
}

func (s *manifestReplacerWithoutDelete) ReplaceFileMtimes(repo string, mtimes map[string]int64) error {
	s.replaceCalls++
	// Delegate to the real contract: empty input is deliberately a no-op,
	// while nonempty replacement prunes omitted keys for this repository.
	return s.replacer.ReplaceFileMtimes(repo, mtimes)
}

type manifestWriterReplacerWithoutDelete struct {
	*manifestReplacerWithoutDelete
	graph.FileMtimeWriter
}

var _ graph.FileMtimeReplacer = (*manifestReplacerWithoutDelete)(nil)
var _ graph.FileMtimeWriter = (*manifestWriterReplacerWithoutDelete)(nil)
