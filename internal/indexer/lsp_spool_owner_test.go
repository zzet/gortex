//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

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

func addStartupLSPCalls(store graph.Store, file string, names ...string) {
	caller := file + "::run"
	nodes := []*graph.Node{
		{ID: file, Kind: graph.KindFile, Name: filepath.Base(file), FilePath: file, RepoPrefix: "repo", Language: "typescript"},
		{ID: caller, Kind: graph.KindFunction, Name: "run", FilePath: file, StartLine: 1, EndLine: 9, RepoPrefix: "repo", Language: "typescript"},
		{ID: file + "::Wrong", Kind: graph.KindFunction, Name: "Bound", FilePath: file, StartLine: 20, RepoPrefix: "repo", Language: "typescript"},
	}
	var edges []*graph.Edge
	for i, name := range names {
		nodes = append(nodes, &graph.Node{ID: "repo/target.ts::Real" + name, Kind: graph.KindFunction, Name: "Real" + name, FilePath: "repo/target.ts", StartLine: 52 + i, RepoPrefix: "repo", Language: "typescript"})
		edges = append(edges, &graph.Edge{From: caller, To: "unresolved::" + name, Kind: graph.EdgeCalls, FilePath: file, Line: 2 + i, Meta: map[string]any{"details": map[string]any{"count": 2.5, "args": []any{"item", map[string]any{"weight": 0.125}}}}})
	}
	store.AddBatch(nodes, edges)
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
	addStartupLSPCalls(store, "repo/caller.ts", "Early", "Miss", "Bound", "Late", "Gone")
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

// Close both the owner and the store before the next simulated startup.
func withStartupLSP(t *testing.T, path string, run func(*MultiIndexer, *store_sqlite.Store, *startupLSPAnswers)) {
	t.Helper()
	store, err := store_sqlite.Open(path)
	require.NoError(t, err)
	defer func() { assert.NoError(t, store.Close()) }()
	mi := NewMultiIndexer(store, nil, nil, nil, zap.NewNop())
	defer func() { assert.NoError(t, mi.Close(t.Context())) }()
	h := &startupLSPAnswers{}
	mi.SetResolverLSPHelper(h)
	run(mi, store, h)
}

func TestStartupLSPResumesAfterReopen(t *testing.T) {
	files := lspSpoolFiles(t)
	path := filepath.Join(t.TempDir(), "graph.sqlite")
	t.Setenv(resolver.LSPResolvePassBudgetEnv, "1ns")
	const file = "repo/caller.test.ts"
	const caller = file + "::run"
	requireAnswer := func(store graph.Store, line int, name string) {
		t.Helper()
		target := "repo/target.ts::Real" + name
		e := findEdge(store, graph.EdgeCalls, caller, target)
		require.NotNil(t, e, "missing call to %s", target)
		require.Equal(t, line, e.Line)
		require.Equal(t, graph.OriginLSPResolved, e.Origin)
		require.Equal(t, map[string]any{"count": 2.5, "args": []any{"item", map[string]any{"weight": 0.125}}}, e.Meta["details"])
		require.NotNil(t, findEdge(store, graph.EdgeTests, caller, target), "test projection missed %s", target)
	}

	withStartupLSP(t, path, func(mi *MultiIndexer, store *store_sqlite.Store, h *startupLSPAnswers) {
		addStartupLSPCalls(store, file, "Early", "Bound", "Late", "Gone")
		require.NoError(t, mi.runMasterResolve(nil, true))
		require.Equal(t, []string{"Early"}, h.asked)
		requireAnswer(store, 2, "Early")
		require.NotNil(t, findEdge(store, graph.EdgeCalls, caller, file+"::Wrong"))
		require.NotNil(t, findEdge(store, graph.EdgeCalls, caller, "unresolved::Late"))
	})
	require.Empty(t, files(), "the next owner must not depend on the temporary spool")

	withStartupLSP(t, path, func(mi *MultiIndexer, store *store_sqlite.Store, h *startupLSPAnswers) {
		requireAnswer(store, 2, "Early")
		// Replace one unanswered call at the same site. Neither its obsolete
		// lookup nor a fresh scan of the new name belongs in a clean restart.
		gone := findEdge(store, graph.EdgeCalls, caller, "unresolved::Gone")
		require.NotNil(t, gone)
		old := gone.To
		gone.To = "unresolved::Replacement"
		require.Empty(t, graph.ApplyEdgeReindexes(store, []graph.EdgeReindex{{Edge: gone, OldTo: old}}))

		mi.SetResolverLSPHelper(nil)
		require.NoError(t, mi.ResumeStartupLSP(t.Context()))
		mi.SetResolverLSPHelper(h)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, mi.ResumeStartupLSP(ctx), context.Canceled)
		require.NoError(t, mi.ResumeStartupLSP(t.Context()))
		require.Equal(t, []string{"Bound"}, h.asked)
		requireAnswer(store, 3, "Bound")
		require.Nil(t, findEdge(store, graph.EdgeCalls, caller, file+"::Wrong"))
	})

	t.Setenv(resolver.LSPResolvePassBudgetEnv, "off")
	withStartupLSP(t, path, func(mi *MultiIndexer, store *store_sqlite.Store, h *startupLSPAnswers) {
		// The changed file is unrelated to the remaining lookup.
		store.AddNode(&graph.Node{ID: "repo/delta.ts::Delta", Kind: graph.KindFunction, Name: "Delta", FilePath: "repo/delta.ts", RepoPrefix: "repo", Language: "typescript"})
		ready := false
		require.NoError(t, mi.RunPreEnrichResolveFiles(t.Context(), []string{"repo/delta.ts"}, func() {
			ready = true
			require.Empty(t, h.asked, "saved lookups must wait for readiness")
		}))
		require.True(t, ready)
		require.Equal(t, []string{"Late"}, h.asked)
		requireAnswer(store, 4, "Late")
		require.Empty(t, files())
	})

	withStartupLSP(t, path, func(mi *MultiIndexer, store *store_sqlite.Store, h *startupLSPAnswers) {
		pages, err := store.LoadDeferredLSP(t.Context())
		require.NoError(t, err)
		require.Empty(t, pages)
		require.NoError(t, mi.ResumeStartupLSP(t.Context()))
		require.Empty(t, h.asked)
		requireAnswer(store, 2, "Early")
		requireAnswer(store, 3, "Bound")
		requireAnswer(store, 4, "Late")
		require.NotNil(t, findEdge(store, graph.EdgeCalls, caller, "unresolved::Replacement"))
	})
}

type checkpointFaultStore struct {
	*store_sqlite.Store
	loadErr, saveErr error
}

func (s *checkpointFaultStore) LoadDeferredLSP(ctx context.Context) ([][]byte, error) {
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	return s.Store.LoadDeferredLSP(ctx)
}

func (s *checkpointFaultStore) SaveDeferredLSP(ctx context.Context, pages [][]byte) error {
	if s.saveErr != nil {
		return s.saveErr
	}
	return s.Store.SaveDeferredLSP(ctx, pages)
}

func TestStartupLSPBadCheckpointDoesNotBlockMaster(t *testing.T) {
	for _, fault := range []string{"corrupt page", "older format", "read error", "cleanup refused"} {
		t.Run(fault, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "graph.sqlite")
			ctx := t.Context()
			t.Setenv(resolver.LSPResolvePassBudgetEnv, "1ns")
			withStartupLSP(t, path, func(mi *MultiIndexer, store *store_sqlite.Store, h *startupLSPAnswers) {
				addStartupLSPCalls(store, "repo/caller.ts", "Early", "Late")
				require.NoError(t, mi.runMasterResolve(nil, true))
				require.Equal(t, []string{"Early"}, h.asked)
				pages, err := store.LoadDeferredLSP(ctx)
				require.NoError(t, err)
				require.Len(t, pages, 2)
				switch fault {
				case "corrupt page", "cleanup refused":
					pages[1] = pages[1][:len(pages[1])/2]
				case "older format":
					// Pre-versioning header, otherwise valid. The old row count alone
					// must not be enough to accept an incompatible page layout.
					pages[0] = []byte(`{"Rows":1}`)
				}
				require.NoError(t, store.SaveDeferredLSP(ctx, pages))
			})
			t.Setenv(resolver.LSPResolvePassBudgetEnv, "off")
			withStartupLSP(t, path, func(mi *MultiIndexer, store *store_sqlite.Store, h *startupLSPAnswers) {
				core, logs := observer.New(zap.WarnLevel)
				mi.logger = zap.New(core)
				switch fault {
				case "read error":
					mi.graph = &checkpointFaultStore{Store: store, loadErr: errors.New("missing page")}
				case "cleanup refused":
					mi.graph = &checkpointFaultStore{Store: store, saveErr: resolver.ErrReindexWriteRefused}
				}
				require.NoError(t, mi.runMasterResolve(nil, true))
				require.Equal(t, []string{"Late"}, h.asked)
				e := findEdge(store, graph.EdgeCalls, "repo/caller.ts::run", "repo/target.ts::RealLate")
				require.NotNil(t, e)
				assert.Equal(t, graph.OriginLSPResolved, e.Origin)
				require.NotEmpty(t, logs.FilterMessageSnippet("unreadable deferred LSP checkpoint").All())
				pending, err := store.HasDeferredLSP(ctx)
				require.NoError(t, err)
				require.Equal(t, fault == "cleanup refused", pending)
				if fault == "cleanup refused" {
					require.NotEmpty(t, logs.FilterMessageSnippet("clearing deferred LSP checkpoint failed").All())
				}
			})
		})
	}
}

func TestStartupLSPSaveFailureKeepsWorkingQueue(t *testing.T) {
	t.Setenv(resolver.LSPResolvePassBudgetEnv, "1ns")
	withStartupLSP(t, filepath.Join(t.TempDir(), "graph.sqlite"), func(mi *MultiIndexer, store *store_sqlite.Store, h *startupLSPAnswers) {
		core, logs := observer.New(zap.WarnLevel)
		mi.logger = zap.New(core)
		mi.graph = &checkpointFaultStore{Store: store, saveErr: resolver.ErrReindexWriteRefused}
		addStartupLSPCalls(store, "repo/caller.ts", "Early", "Bound")
		require.NoError(t, mi.runMasterResolve(nil, true))
		require.Equal(t, []string{"Early"}, h.asked)
		require.NotNil(t, findEdge(store, graph.EdgeCalls, "repo/caller.ts::run", "repo/target.ts::RealEarly"))
		require.NotNil(t, findEdge(store, graph.EdgeCalls, "repo/caller.ts::run", "repo/caller.ts::Wrong"))
		require.NotEmpty(t, logs.FilterMessageSnippet("saving deferred LSP checkpoint failed").All())
		// Only the in-process spool can supply this already-bound question.
		mi.graph = store
		require.NoError(t, mi.runMasterResolve(nil, true))
		require.Equal(t, []string{"Early", "Bound"}, h.asked)
		require.NotNil(t, findEdge(store, graph.EdgeCalls, "repo/caller.ts::run", "repo/target.ts::RealBound"))
	})
}

// Refuse the exact pass's incoming preflight without a 16k-edge fixture.
// Keep the real SQLite projection, reindex and checkpoint capabilities.
type startupLSPRefusalStore struct {
	*store_sqlite.Store
	refused bool
}

func (s *startupLSPRefusalStore) GetInEdgeIdentitiesByNodeIDs(ids []string) map[string][]graph.EdgeIdentity {
	if !s.refused && len(ids) > 0 {
		s.refused = true
		return map[string][]graph.EdgeIdentity{ids[0]: make([]graph.EdgeIdentity, graph.MaxIncomingSourceCandidateRows+1)}
	}
	return s.Store.GetInEdgeIdentitiesByNodeIDs(ids)
}

func TestStartupLSPExactFallbackUsesOneBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph.sqlite")
	t.Setenv(resolver.LSPResolvePassBudgetEnv, "1ns")
	withStartupLSP(t, path, func(mi *MultiIndexer, store *store_sqlite.Store, h *startupLSPAnswers) {
		addStartupLSPCalls(store, "repo/caller.ts", "Early", "Bound", "Late")
		require.NoError(t, mi.runMasterResolve(nil, true))
		require.Equal(t, []string{"Early"}, h.asked)
	})
	withStartupLSP(t, path, func(mi *MultiIndexer, store *store_sqlite.Store, h *startupLSPAnswers) {
		refusal := &startupLSPRefusalStore{Store: store}
		mi.graph = refusal
		require.NoError(t, mi.RunPreEnrichResolveFiles(t.Context(), []string{"repo/target.ts"}, nil))
		require.True(t, refusal.refused)
		require.Equal(t, []string{"Bound"}, h.asked)
		require.NotNil(t, findEdge(store, graph.EdgeCalls, "repo/caller.ts::run", "unresolved::Late"))
	})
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
