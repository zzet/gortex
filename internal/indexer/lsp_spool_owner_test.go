//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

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

// waitingHelper answers a question only when the test lets it.
type waitingHelper struct{ asked, answer chan struct{} }

func (waitingHelper) SupportsPath(string) bool { return true }

func (h waitingHelper) Definition(string, int, string) (string, int, bool) {
	h.asked <- struct{}{}
	<-h.answer
	return "", 0, false
}

// `gortex mcp` indexes in the background, so its client can quit while the
// language servers are being asked.
func TestIndexerCloseDoesNotWaitForLSPQuestions(t *testing.T) {
	files := lspSpoolFiles(t)
	idx, store := newSQLiteIndexer(t)
	addCallsForLSP(store)
	helper := waitingHelper{asked: make(chan struct{}, 2), answer: make(chan struct{})}
	idx.SetResolverLSPHelper(helper)
	resolved := make(chan struct{})
	go func() {
		defer close(resolved)
		idx.resolver.ResolveAll()
	}()
	answer := sync.OnceFunc(func() { close(helper.answer) })
	t.Cleanup(func() { answer(); <-resolved })
	<-helper.asked

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		idx.Close()
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close waits for the language servers")
	}
	assert.NotEmpty(t, files(), "the running pass still uses its database")

	answer()
	<-resolved
	assert.Eventually(t, func() bool { return len(files()) == 0 }, 10*time.Second, 10*time.Millisecond)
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
