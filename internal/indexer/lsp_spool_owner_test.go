//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

type anyDefinitionHelper struct{}

func (anyDefinitionHelper) SupportsPath(string) bool { return true }

func (anyDefinitionHelper) Definition(string, int, string) (string, int, bool) {
	return "repo/target.ts", 50, true
}

// lspSpoolFiles gives the test its own temporary folder.
func lspSpoolFiles(t *testing.T) func() []string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, dir)
	}
	return func() []string {
		paths, err := filepath.Glob(filepath.Join(dir, "gortex-resolve-lsp-*"))
		require.NoError(t, err)
		return paths
	}
}

// refuseLSPAnswers drops the write of every answer, so that the question stays
// in the temporary database.
func refuseLSPAnswers(_ int, batch []graph.EdgeReindex) bool {
	return len(batch) > 0 && batch[0].Edge != nil && batch[0].Edge.Origin == graph.OriginLSPResolved
}

func addCallsForLSP(store graph.Store) {
	store.AddBatch([]*graph.Node{
		{ID: "repo/caller.ts", Kind: graph.KindFile, Name: "caller.ts", FilePath: "repo/caller.ts", RepoPrefix: "repo", Language: "typescript"},
		{ID: "repo/caller.ts::run", Kind: graph.KindFunction, Name: "run", FilePath: "repo/caller.ts", StartLine: 1, EndLine: 9, RepoPrefix: "repo", Language: "typescript"},
		{ID: "repo/target.ts::Target", Kind: graph.KindFunction, Name: "Target", FilePath: "repo/target.ts", StartLine: 50, RepoPrefix: "repo", Language: "typescript"},
	}, []*graph.Edge{
		{From: "repo/caller.ts::run", To: "unresolved::first", Kind: graph.EdgeCalls, FilePath: "repo/caller.ts", Line: 2},
		{From: "repo/caller.ts::run", To: "unresolved::second", Kind: graph.EdgeCalls, FilePath: "repo/caller.ts", Line: 3},
	})
}

// Every full pass over all repositories has a resolver of its own, so nothing
// reads the questions it leaves (#2863).
func TestMasterResolveLeavesNoLSPSpoolFiles(t *testing.T) {
	files := lspSpoolFiles(t)
	mi, store := newTestMultiIndexerWithRefusingStore(t, refuseLSPAnswers)
	addCallsForLSP(store)
	mi.SetResolverLSPHelper(anyDefinitionHelper{})

	require.ErrorIs(t, mi.runMasterResolve(nil, true), resolver.ErrReindexWriteRefused)

	assert.Empty(t, files())
}

func TestIndexerCloseDeletesLSPSpoolFiles(t *testing.T) {
	files := lspSpoolFiles(t)
	idx, store := newSQLiteIndexer(t)
	addCallsForLSP(store)
	idx.resolver.SetGraph(&countingRefuseReindexStore{Store: store, refuseFunc: refuseLSPAnswers})
	idx.SetResolverLSPHelper(anyDefinitionHelper{})

	idx.resolver.ResolveAll()
	require.NotEmpty(t, files(), "the next pass of this resolver reads the questions that are left")

	idx.Close()
	assert.Empty(t, files())
}
