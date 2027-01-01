//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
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

type startupLSPAnswers struct{ asked []string }

func (*startupLSPAnswers) SupportsPath(string) bool { return true }
func (h *startupLSPAnswers) Definition(path string, line int, name string) (string, int, bool) {
	h.asked = append(h.asked, name)
	if name == "Miss" {
		return "", 0, false
	}
	return "repo/target.ts", 50 + line, true
}

func TestStartupLSPResumesAcrossMasters(t *testing.T) {
	files := lspSpoolFiles(t)
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	defer store.Close()
	mi := NewMultiIndexer(store, nil, nil, nil, zap.NewNop())
	defer mi.Close(t.Context())
	h := &startupLSPAnswers{}
	mi.SetResolverLSPHelper(h)
	const caller = "repo/caller.ts::run"
	const wrong = "repo/caller.ts::Wrong"
	nodes := []*graph.Node{
		{ID: "repo/caller.ts", Kind: graph.KindFile, Name: "caller.ts", FilePath: "repo/caller.ts", RepoPrefix: "repo", Language: "typescript"},
		{ID: caller, Kind: graph.KindFunction, Name: "run", FilePath: "repo/caller.ts", StartLine: 1, EndLine: 9, RepoPrefix: "repo", Language: "typescript"},
		{ID: wrong, Kind: graph.KindFunction, Name: "Bound", FilePath: "repo/caller.ts", StartLine: 20, RepoPrefix: "repo", Language: "typescript"},
	}
	var edges []*graph.Edge
	for i, name := range []string{"Early", "Miss", "Bound", "Late", "Gone"} {
		nodes = append(nodes, &graph.Node{ID: "repo/target.ts::Real" + name, Kind: graph.KindFunction, Name: "Real" + name, FilePath: "repo/target.ts", StartLine: 52 + i, RepoPrefix: "repo", Language: "typescript"})
		edges = append(edges, &graph.Edge{From: caller, To: "unresolved::" + name, Kind: graph.EdgeCalls, FilePath: "repo/caller.ts", Line: 2 + i})
	}
	store.AddBatch(nodes, edges)
	at := func(line int) *graph.Edge {
		for _, e := range store.GetOutEdges(caller) {
			if e.Line == line && e.Kind == graph.EdgeCalls {
				return e
			}
		}
		t.Fatalf("missing call at line %d", line)
		return nil
	}
	bounded := func() {
		master := mi.newMasterResolver(true)
		// The budget starts at the first attempt, so exactly one call gets in.
		master.SetLSPResolvePassBudget(time.Nanosecond)
		stats, err := master.ResolveAllContext(t.Context())
		require.NoError(t, err)
		require.True(t, stats.LSPBudgetExhausted)
	}
	bounded()
	require.Equal(t, []string{"Early"}, h.asked)
	require.Equal(t, wrong, at(4).To)
	require.True(t, graph.IsUnresolvedTarget(at(5).To))
	require.NotEmpty(t, files())
	// The post-enrichment pass has no helper. It must not consume the queue.
	require.NoError(t, mi.runMasterResolve(nil, false))
	bounded()
	require.Equal(t, []string{"Early", "Miss"}, h.asked)
	// Miss is still unresolved and precedes Bound. A master starting at the
	// head would ask it again. Bound is no longer in the unresolved scan.
	bounded()
	require.Equal(t, []string{"Early", "Miss", "Bound"}, h.asked)
	gone := at(6)
	old := gone.To
	gone.To = wrong
	gone.Origin = graph.OriginLSPResolved
	require.Empty(t, graph.ApplyEdgeReindexes(store, []graph.EdgeReindex{{Edge: gone, OldTo: old}}))
	master := mi.newMasterResolver(true)
	master.SetLSPResolvePassBudget(0)
	_, err = master.ResolveAllContext(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"Early", "Miss", "Bound", "Late"}, h.asked)
	for line, name := range map[int]string{2: "Early", 4: "Bound", 5: "Late"} {
		edge := at(line)
		assert.Equal(t, "repo/target.ts::Real"+name, edge.To)
		assert.Equal(t, graph.OriginLSPResolved, edge.Origin)
	}
	assert.Equal(t, wrong, at(6).To)
	assert.Empty(t, files(), "draining the queue must delete the temporary spool")
}

func TestMultiIndexerCloseDiscardsPendingLSP(t *testing.T) {
	files := lspSpoolFiles(t)
	store := graph.New()
	mi := NewMultiIndexer(store, nil, nil, nil, zap.NewNop())
	addCallsForLSP(store)
	mi.SetResolverLSPHelper(anyDefinitionHelper{})
	master := mi.newMasterResolver(true)
	master.SetLSPResolvePassBudget(time.Nanosecond)
	stats, err := master.ResolveAllContext(t.Context())
	require.NoError(t, err)
	require.True(t, stats.LSPBudgetExhausted)
	require.NotEmpty(t, files())
	require.NoError(t, mi.Close(t.Context()))
	assert.Empty(t, files())
}

// A fresh pass that failed its graph write must not leave a temporary
// database behind when there was no continuation to begin with.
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

func TestMultiIndexerCloseDuringMasterLSP(t *testing.T) {
	files := lspSpoolFiles(t)
	store := graph.New()
	mi := NewMultiIndexer(store, nil, nil, nil, zap.NewNop())
	addCallsForLSP(store)
	h := waitingHelper{asked: make(chan struct{}, 2), answer: make(chan struct{})}
	mi.SetResolverLSPHelper(h)
	master := mi.newMasterResolver(true)
	master.SetLSPResolvePassBudget(time.Nanosecond)
	resolved := make(chan error, 1)
	go func() { _, err := master.ResolveAllContext(t.Context()); resolved <- err }()
	answer := sync.OnceFunc(func() { close(h.answer) })
	defer answer()
	select {
	case <-h.asked:
	case err := <-resolved:
		t.Fatalf("pass ended before first lookup: %v", err)
	}
	closed := make(chan error, 1)
	go func() { closed <- mi.Close(t.Context()) }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown waited for the language server")
	}
	require.NotEmpty(t, files(), "the active master still owns its spool")
	answer()
	require.NoError(t, <-resolved)
	assert.Empty(t, files(), "the closed owner must not take back the queue")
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
