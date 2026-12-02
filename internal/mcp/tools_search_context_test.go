package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/search/rerank"
)

type searchSymbolsContextBackend struct {
	block             bool
	started           chan struct{}
	startOnce         sync.Once
	bundles           []search.SymbolBundle
	contextCalls      atomic.Int32
	legacyBundleCalls atomic.Int32
	legacySearchCalls atomic.Int32
}

func (*searchSymbolsContextBackend) Add(string, ...string) {}
func (*searchSymbolsContextBackend) Remove(string)         {}
func (b *searchSymbolsContextBackend) Search(string, int) []search.SearchResult {
	b.legacySearchCalls.Add(1)
	return nil
}
func (*searchSymbolsContextBackend) Count() int { return 1 }
func (*searchSymbolsContextBackend) Close()     {}

func (b *searchSymbolsContextBackend) SearchSymbolBundles(_ string, _ int) []search.SymbolBundle {
	b.legacyBundleCalls.Add(1)
	return b.bundles
}

func (b *searchSymbolsContextBackend) SearchSymbolBundlesContext(ctx context.Context, _ string, _ int) []search.SymbolBundle {
	b.contextCalls.Add(1)
	b.startOnce.Do(func() {
		if b.started != nil {
			close(b.started)
		}
	})
	if b.block {
		<-ctx.Done()
		return nil
	}
	return b.bundles
}

func newSearchSymbolsContextServer(backend search.Backend) *Server {
	g := graph.New()
	eng := query.NewEngine(g)
	eng.SetSearch(backend)
	eng.SetRerank(nil)
	return NewServer(eng, g, nil, nil, zap.NewNop(), nil)
}

func searchSymbolsContextRequest(queryText string) mcpgo.CallToolRequest {
	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"query":  queryText,
		"limit":  5,
		"assist": "off",
	}
	return req
}

type searchSymbolsContextResponse struct {
	result *mcpgo.CallToolResult
	err    error
}

func callSearchSymbolsContext(srv *Server, ctx context.Context, req mcpgo.CallToolRequest) <-chan searchSymbolsContextResponse {
	done := make(chan searchSymbolsContextResponse, 1)
	go func() {
		result, err := srv.handleSearchSymbols(ctx, req)
		done <- searchSymbolsContextResponse{result: result, err: err}
	}()
	return done
}

func TestSearchSymbolsCancellationStopsAdmittedBackend(t *testing.T) {
	backend := &searchSymbolsContextBackend{
		block:   true,
		started: make(chan struct{}),
	}
	srv := newSearchSymbolsContextServer(backend)
	ctx, cancel := context.WithCancel(context.Background())
	done := callSearchSymbolsContext(srv, ctx, searchSymbolsContextRequest("blockingLookup"))

	select {
	case <-backend.started:
	case <-time.After(5 * time.Second):
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
		t.Fatal("search_symbols never entered the context-aware backend")
	}
	cancel()

	var got searchSymbolsContextResponse
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("search_symbols worker did not exit after cancellation")
	}
	if !errors.Is(got.err, context.Canceled) {
		t.Fatalf("handleSearchSymbols error = %v, want context.Canceled (result=%#v)", got.err, got.result)
	}
	if got.result != nil {
		t.Fatalf("canceled search_symbols returned authoritative result: %#v", got.result)
	}
	if calls := backend.contextCalls.Load(); calls != 1 {
		t.Fatalf("context calls = %d, want one admitted primary call and no fallback", calls)
	}
	if calls := backend.legacyBundleCalls.Load() + backend.legacySearchCalls.Load(); calls != 0 {
		t.Fatalf("canceled search_symbols used legacy backend %d times", calls)
	}
}

func TestSearchSymbolsPreCanceledAndLiveControls(t *testing.T) {
	req := searchSymbolsContextRequest("blockingLookup")

	preCanceled := &searchSymbolsContextBackend{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := newSearchSymbolsContextServer(preCanceled).handleSearchSymbols(ctx, req)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled error = %v, want context.Canceled (result=%#v)", err, result)
	}
	if result != nil || preCanceled.contextCalls.Load() != 0 || preCanceled.legacyBundleCalls.Load() != 0 || preCanceled.legacySearchCalls.Load() != 0 {
		t.Fatalf("pre-canceled request did work: result=%#v context=%d bundle=%d search=%d",
			result, preCanceled.contextCalls.Load(), preCanceled.legacyBundleCalls.Load(), preCanceled.legacySearchCalls.Load())
	}

	for _, tc := range []struct {
		name    string
		bundles []search.SymbolBundle
	}{
		{name: "empty", bundles: []search.SymbolBundle{}},
		{name: "nonempty", bundles: []search.SymbolBundle{{Node: &graph.Node{ID: "node-1", Name: "blockingLookup", Kind: graph.KindFunction}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &searchSymbolsContextBackend{bundles: tc.bundles}
			liveCtx, liveCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer liveCancel()
			got := <-callSearchSymbolsContext(newSearchSymbolsContextServer(backend), liveCtx, req)
			if got.err != nil {
				t.Fatal(got.err)
			}
			if got.result == nil || got.result.IsError || len(got.result.Content) == 0 {
				t.Fatalf("uncanceled %s control lost result contract: %#v", tc.name, got.result)
			}
			if calls := backend.contextCalls.Load(); calls == 0 {
				t.Fatal("live control did not exercise the context-aware backend")
			}
			if calls := backend.legacyBundleCalls.Load() + backend.legacySearchCalls.Load(); calls != 0 {
				t.Fatalf("live context-aware control used legacy backend %d times", calls)
			}
		})
	}
}

func TestSearchSymbolsScopedContextMatchesLegacyHelper(t *testing.T) {
	nodes := []*graph.Node{
		{ID: "a", Name: "Alpha", Kind: graph.KindFunction, WorkspaceID: "workspace"},
		{ID: "b", Name: "Beta", Kind: graph.KindMethod, WorkspaceID: "workspace"},
	}
	backend := &searchSymbolsContextBackend{bundles: []search.SymbolBundle{{Node: nodes[0]}, {Node: nodes[1]}}}
	eng := query.NewEngine(graph.New())
	eng.SetSearch(backend)
	eng.SetRerank(nil)
	scope := query.QueryOptions{WorkspaceID: "workspace", RerankContext: &rerank.Context{}}

	legacy, legacyPrimary := fetchAndMergeBM25Timed(eng, "alpha", []string{"beta"}, 5, scope, nil)
	legacyContextCalls := backend.contextCalls.Load()
	contextual, contextualPrimary := fetchAndMergeBM25TimedContext(context.Background(), eng, "alpha", []string{"beta"}, 5, scope, nil)
	ids := func(in []*graph.Node) []string {
		out := make([]string, 0, len(in))
		for _, node := range in {
			out = append(out, node.ID)
		}
		return out
	}
	if !reflect.DeepEqual(ids(contextual), ids(legacy)) || contextualPrimary != legacyPrimary {
		t.Fatalf("context helper ids/primary = %v/%d, legacy = %v/%d", ids(contextual), contextualPrimary, ids(legacy), legacyPrimary)
	}
	if legacyContextCalls == 0 || backend.contextCalls.Load() <= legacyContextCalls {
		t.Fatalf("parity test missed a helper path: after legacy=%d after context=%d", legacyContextCalls, backend.contextCalls.Load())
	}
	if calls := backend.legacyBundleCalls.Load() + backend.legacySearchCalls.Load(); calls != 0 {
		t.Fatalf("scoped helpers fell back to contextless backend %d times", calls)
	}
}

type injectedSymbolStoreFault struct {
	code int
}

func (e injectedSymbolStoreFault) Error() string { return "injected SQLite read failure" }
func (e injectedSymbolStoreFault) Code() int     { return e.code }

type failingContextSymbolStore struct {
	graph.SymbolSearcher
	target string
	err    error
	calls  []string
}

func (*failingContextSymbolStore) SymbolFTSCount() (int, error) { return 1, nil }

func (s *failingContextSymbolStore) SearchSymbols(query string, limit int) ([]graph.SymbolHit, error) {
	return s.SearchSymbolsContext(context.Background(), query, limit)
}

func (s *failingContextSymbolStore) SearchSymbolsContext(context.Context, string, int) ([]graph.SymbolHit, error) {
	s.calls = append(s.calls, "plain")
	return nil, nil
}

func (s *failingContextSymbolStore) bundles(lane string) ([]graph.SymbolBundle, error) {
	s.calls = append(s.calls, lane)
	if lane == s.target {
		return nil, s.err
	}
	return nil, nil
}

func (s *failingContextSymbolStore) SearchSymbolBundlesContext(context.Context, string, int) ([]graph.SymbolBundle, error) {
	return s.bundles("unscoped")
}

func (s *failingContextSymbolStore) SearchSymbolBundlesRepoScopedContext(context.Context, string, []string, int) ([]graph.SymbolBundle, error) {
	return s.bundles("repo")
}

func (s *failingContextSymbolStore) SearchSymbolBundlesPathScopedContext(context.Context, string, []string, []string, int) ([]graph.SymbolBundle, error) {
	return s.bundles("path")
}

func TestSearchSymbolsContextBusyAndLockedErrorsStayAuthoritative(t *testing.T) {
	for _, fault := range []struct {
		name string
		code int
	}{
		{name: "busy", code: sqlite3.SQLITE_BUSY},
		{name: "locked", code: sqlite3.SQLITE_LOCKED},
	} {
		for _, scope := range []string{"unscoped", "repo", "path"} {
			t.Run(fault.name+"/"+scope, func(t *testing.T) {
				store := &failingContextSymbolStore{target: scope, err: injectedSymbolStoreFault{code: fault.code}}
				backend := search.NewSwappable(search.NewHybrid(search.NewSymbolSearcherBackend(store), nil, nil))
				ctx := t.Context()
				req := searchSymbolsContextRequest("absent worker")
				server := newSearchSymbolsContextServer(backend)
				if scope != "unscoped" {
					fixture := newSharedWorkspaceServer(t, true)
					server = fixture.srv
					server.engine.SetSearch(backend)
					server.engine.SetRerank(nil)
					ctx = sessionCtx("symbol-store-fault", fixture.repoA)
				}
				if scope == "path" {
					req = searchSymbolsContextRequest("path:internal absent worker")
				}
				var result *mcpgo.CallToolResult
				var err error
				if scope == "path" {
					result, err = server.handleFacade(ctx, "search", makeReq("search", map[string]any{
						"operation": "symbols", "query": "path:internal absent worker",
					}))
				} else {
					result, err = server.handleSearchSymbols(ctx, req)
				}
				require.NoError(t, err)
				require.NotNil(t, result)
				require.True(t, result.IsError, "must surface store error without a successful response, lanes: %v, contents: %v", store.calls, result.Content)
				require.Equal(t, []string{scope}, store.calls, "must not try a wider search after a failed read")
				require.Len(t, result.Content, 1)
				text, ok := result.Content[0].(mcpgo.TextContent)
				require.True(t, ok)
				var body map[string]any
				require.NoError(t, json.Unmarshal([]byte(text.Text), &body))
				require.Equal(t, "store_busy", body["error_code"])
				require.Equal(t, true, body["retriable"])
				require.NotContains(t, body, "total")
			})
		}
	}
}

func TestSearchSymbolsContextHealthyScopedMiss(t *testing.T) {
	store := openContractCoreCapStore(t)
	addSearchRowsRepo(t, store, "a")
	counter := newScopedReadCounter(store)
	engine := query.NewEngine(counter)
	engine.SetSearch(search.NewSwappable(search.NewHybrid(search.NewSymbolSearcherBackend(counter), nil, nil)))
	engine.SetRerank(nil)
	server := NewServer(engine, counter, nil, nil, zap.NewNop(), nil)
	installContractCoreKindTestRuntime(t, server)
	payload := scopedRowCall(t, server, server.handleSearchSymbols, t.Context(), "search_symbols", map[string]any{
		"query": "MissingWorker", "repo": "a", "limit": 5, "expand": "none", "assist": "never", "format": "json",
	})
	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(payload), &result))
	require.Equal(t, float64(0), result["total"])
	require.Contains(t, counter.rows(), "SearchSymbolBundlesRepoScopedContext")
	require.NotContains(t, counter.rows(), "SearchSymbolBundlesContext")
}

type symbolNameBatchFaultReader struct {
	*graph.Graph
	fault       error
	legacyReads int
	checked     [][]string
}

func (r *symbolNameBatchFaultReader) FindNodesByNames([]string) map[string][]*graph.Node {
	r.legacyReads++
	return nil
}

func (r *symbolNameBatchFaultReader) FindNodesByNamesContext(_ context.Context, names []string) (map[string][]*graph.Node, error) {
	r.checked = append(r.checked, append([]string(nil), names...))
	return nil, r.fault
}

func TestSearchSymbolsContextLateAssistNameFaultWithholdsCandidates(t *testing.T) {
	fault := injectedSymbolStoreFault{code: sqlite3.SQLITE_BUSY}
	reader := &symbolNameBatchFaultReader{Graph: graph.New(), fault: fault}
	engine := query.NewEngine(reader)
	engine.SetRerank(nil)
	engine.SetSearch(&searchSymbolsContextBackend{
		bundles: []search.SymbolBundle{{Node: &graph.Node{
			ID: "repo/worker.go::SearchWorker", Name: "SearchWorker", Kind: graph.KindFunction,
		}}},
	})
	nodes, _, err := fetchAndMergeBM25TimedContextErr(t.Context(), engine, "search worker", []string{"Worker"}, 5, query.QueryOptions{}, nil)
	require.ErrorIs(t, err, fault)
	require.Empty(t, nodes, "a late fault discards the successful primary candidates")
	require.Equal(t, [][]string{{"Worker"}}, reader.checked)
	require.Zero(t, reader.legacyReads)

	result, err := symbolSearchRetrievalFailure(t.Context(), err)
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(mcpgo.TextContent).Text, "store_busy")
}

type readyBaseSearchStore struct {
	*store_sqlite.Store
	exactFault       error
	idFault          error
	substringFault   error
	scanFault        error
	exactChecked     int
	idsChecked       int
	substringChecked int
	scanChecked      int
}

func (s *readyBaseSearchStore) FindNodesByNameContext(ctx context.Context, name string) ([]*graph.Node, error) {
	s.exactChecked++
	if s.exactFault != nil {
		return nil, s.exactFault
	}
	return s.Store.FindNodesByNameContext(ctx, name)
}

func (s *readyBaseSearchStore) GetNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	s.idsChecked++
	if s.idFault != nil {
		return nil, s.idFault
	}
	return s.Store.GetNodesByIDsContext(ctx, ids)
}

func (s *readyBaseSearchStore) FindNodesByNameContainingFilteredContext(ctx context.Context, needle string, limit int, filter graph.NameSearchFilter) ([]*graph.Node, error) {
	s.substringChecked++
	if s.substringFault != nil {
		return nil, s.substringFault
	}
	return s.Store.FindNodesByNameContainingFilteredContext(ctx, needle, limit, filter)
}

func (s *readyBaseSearchStore) ScanNodeSearchKeys(ctx context.Context, pageSize int, yield func([]graph.NodeSearchKey) bool) error {
	s.scanChecked++
	if s.scanFault != nil {
		return s.scanFault
	}
	return s.Store.ScanNodeSearchKeys(ctx, pageSize, yield)
}

type readyBaseSearchBackend struct {
	search.Backend
	hits []search.SearchResult
}

func (*readyBaseSearchBackend) Count() int { return 1 }

func (b *readyBaseSearchBackend) Search(string, int) []search.SearchResult { return b.hits }

func TestNamedReadyBaseSearchRetainsCheckedReadsAndScope(t *testing.T) {
	for _, lane := range []string{"exact", "ids", "substring", "compact_scan"} {
		t.Run(lane, func(t *testing.T) {
			stack := newViewStack(t)
			store := &readyBaseSearchStore{Store: stack.store}
			stack.srv.graph = store
			backend := &readyBaseSearchBackend{Backend: search.NewNull()}
			const sameNameSibling = "other/other.go::Old"
			stack.store.AddNode(&graph.Node{ID: sameNameSibling, Name: "Old", Kind: graph.KindFunction, FilePath: baseSelectorForeignFile, RepoPrefix: baseSelectorForeignRepo})
			switch lane {
			case "exact":
				store.exactFault = store_sqlite.ErrSymbolSearchBusy
			case "ids":
				store.idFault = store_sqlite.ErrSymbolSearchBusy
				backend.hits = []search.SearchResult{{ID: baseSelectorOwnNode, Score: 5}, {ID: baseSelectorForeignNode, Score: 4}}
			case "substring":
				store.substringFault = store_sqlite.ErrSymbolSearchBusy
			case "compact_scan":
				store.scanFault = store_sqlite.ErrSymbolSearchBusy
			}
			if lane == "compact_scan" {
				stack.srv.engine.SetSearch(search.NewNull())
			} else {
				stack.srv.engine.SetSearch(backend)
			}
			stack.srv.engine.SetRerank(nil)
			searchNamed := func() *mcpgo.CallToolResult {
				var sawNamed bool
				result, err := stack.callWithView(t, stack.repoRoot, "search_symbols", baseSelectorArgs(stack.graphID, nil), func(ctx context.Context) (*mcpgo.CallToolResult, error) {
					view := requestViewFromContext(ctx)
					sawNamed = view != nil && view.baseNarrowed
					engine := stack.srv.engineFor(ctx)
					opts := query.QueryOptions{SkipVectorChannel: true, SkipExactNameSplice: lane != "exact"}
					ranked, err := engine.SearchSymbolsRankedContextErr(ctx, "Old", 5, opts, nil)
					if err != nil {
						return symbolSearchRetrievalFailure(ctx, err)
					}
					var ids []string
					for _, candidate := range ranked {
						ids = append(ids, candidate.Node.ID)
					}
					body, err := json.Marshal(ids)
					return mcpgo.NewToolResultText(string(body)), err
				})
				require.NoError(t, err)
				require.True(t, sawNamed, "fixture did not serve a narrowed named base view")
				require.NotNil(t, result)
				return result
			}
			failed := searchNamed()
			require.True(t, failed.IsError, "named base reader discarded the checked %s fault", lane)
			require.Contains(t, viewResultText(t, failed), "store_busy")
			switch lane {
			case "exact":
				require.Equal(t, 1, store.exactChecked)
			case "ids":
				require.Equal(t, 1, store.idsChecked)
			case "substring":
				require.Equal(t, 1, store.substringChecked)
			case "compact_scan":
				require.Equal(t, 1, store.scanChecked)
			}
			store.exactFault = nil
			store.idFault = nil
			store.substringFault = nil
			store.scanFault = nil
			healthy := searchNamed()
			require.False(t, healthy.IsError)
			require.Contains(t, viewResultText(t, healthy), baseSelectorOwnNode)
			require.NotContains(t, viewResultText(t, healthy), baseSelectorForeignNode)
			require.NotContains(t, viewResultText(t, healthy), sameNameSibling)
		})
	}
}

type symbolDocFetchFaultBackend struct {
	searchSymbolsContextBackend
	checkedReads int
}

func (b *symbolDocFetchFaultBackend) SearchSymbolBundlesContextErr(context.Context, string, int) ([]search.SymbolBundle, error) {
	b.checkedReads++
	if b.checkedReads == 2 {
		return nil, store_sqlite.ErrSymbolSearchBusy
	}
	return []search.SymbolBundle{{Node: &graph.Node{
		ID: "repo/notes.md::zurnet", Name: "Zurnet Quivtal", Kind: graph.KindDoc,
	}}}, nil
}

func (*symbolDocFetchFaultBackend) SearchSymbolBundlesScopedContextErr(context.Context, string, []string, int) ([]search.SymbolBundle, error) {
	return nil, nil
}

func (*symbolDocFetchFaultBackend) SearchSymbolBundlesPathScopedContextErr(context.Context, string, []string, []string, int) ([]search.SymbolBundle, bool, error) {
	return nil, false, nil
}

func TestSearchSymbolsDocsRetrievalFaultDiscardsPrimaryPage(t *testing.T) {
	backend := &symbolDocFetchFaultBackend{}
	server := newSearchSymbolsContextServer(backend)
	req := makeReq("search_symbols", map[string]any{
		"query": "zurnet quivtal", "corpus": "docs", "assist": "off", "expand": "none",
	})
	result, err := server.handleSearchSymbols(t.Context(), req)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 2, backend.checkedReads, "fault must come from the second ranked docs read")
	require.True(t, result.IsError, "a failed docs read published a partial page")
	require.Contains(t, viewResultText(t, result), "store_busy")
	require.NotContains(t, viewResultText(t, result), "total")
}
