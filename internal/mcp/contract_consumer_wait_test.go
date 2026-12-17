package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/runtimeactivity"
	"github.com/zzet/gortex/internal/search"
)

type contractConsumerFixture struct {
	srv      *Server
	store    *store_sqlite.Store
	root     string
	states   map[string]graph.ContractInputState
	sequence int
}

func newContractConsumerFixture(t *testing.T) *contractConsumerFixture {
	t.Helper()
	root := t.TempDir()
	store, err := store_sqlite.Open(filepath.Join(root, "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	f := &contractConsumerFixture{store: store, root: root, states: make(map[string]graph.ContractInputState)}
	for _, repo := range []string{"repo", "b"} {
		path := filepath.Join(root, repo, "handler.go")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("package fixture\nfunc Handle() {}\n"), 0o644))
		file := repo + "/handler.go"
		store.AddBatch([]*graph.Node{
			{ID: file, Name: "handler.go", Kind: graph.KindFile, FilePath: file, RepoPrefix: repo},
			{ID: file + "::Handle", Name: "Handle", Kind: graph.KindFunction, FilePath: file, RepoPrefix: repo, WorkspaceID: "ws", ProjectID: "project", StartLine: 2, EndLine: 2},
		}, nil)
		state := graph.ContractInputState{RepoPrefix: repo, InputVersion: "boundary-v1", InputFingerprint: repo + "-new", Accepted: true}
		require.NoError(t, store.BeginContractInputMutationContext(t.Context(), nil, state, nil))
		require.NoError(t, store.AcceptContractInputMutationContext(t.Context(), state))
		f.states[repo] = state
	}
	store.AddBatch([]*graph.Node{{ID: "repo/caller.go::InvokeCaller", Name: "InvokeCaller", Kind: graph.KindFunction, FilePath: "repo/caller.go", RepoPrefix: "repo", WorkspaceID: "ws", ProjectID: "project"}}, []*graph.Edge{{From: "repo/caller.go::InvokeCaller", To: "repo/handler.go::Handle", Kind: graph.EdgeCalls, FilePath: "repo/caller.go"}})
	// Legacy core contract data is deliberately stale. Optional searches must
	// exclude it, and explicit consumers must read the isolated replacement.
	store.AddNode(&graph.Node{ID: "http::GET::/before", Name: "Handle stale route", Kind: graph.KindContract, RepoPrefix: "repo", FilePath: "repo/handler.go", Meta: map[string]any{"type": "http", "role": "provider", "contract_meta": map[string]any{"path": "/before", "method": "GET"}}})
	engine := query.NewEngine(store)
	engine.SetSearch(search.NewSymbolSearcherBackend(store))
	f.srv = NewServer(engine, store, nil, nil, zap.NewNop(), nil)
	f.srv.SetMaterializer(&graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: graphview.NewLeaseManager()})
	return f
}

func (f *contractConsumerFixture) request(ctx context.Context, name string, args map[string]any, handler mcpserver.ToolHandlerFunc) (*mcplib.CallToolResult, error) {
	req := mcplib.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	return f.srv.wrapToolHandler(handler)(ctx, req)
}

func (f *contractConsumerFixture) publish(t *testing.T, selected *graphview.RepoView, actor string, route string) {
	f.publishRows(t, selected, actor, route, nil, nil)
}

func (f *contractConsumerFixture) publishRows(t *testing.T, selected *graphview.RepoView, actor, route string, nodes []*graph.Node, edges []*graph.Edge) {
	f.publishRowsForTargets(t, selected, actor, route, nodes, edges, []string{"repo", "b"})
}

func (f *contractConsumerFixture) publishRowsForTargets(t *testing.T, selected *graphview.RepoView, actor, route string, nodes []*graph.Node, edges []*graph.Edge, targets []string) {
	t.Helper()
	var captures []*graphview.SelectedContractInputs
	for _, repo := range []string{"repo", "b"} {
		var input *graphview.SelectedContractInputs
		var err error
		if selected != nil && selected.ID.RepoPrefix != repo {
			input, err = f.srv.materializer.CaptureContractCompanionInputs(t.Context(), selected, repo, actor)
		} else {
			input, err = f.srv.materializer.CaptureContractInputs(t.Context(), selected, repo, actor)
		}
		require.NoError(t, err)
		captures = append(captures, input)
	}
	id := "http::GET::" + route
	meta := map[string]any{"path": route, "method": "GET", "framework": "test-framework", "response_type": "repo/types.go::Response", "response_envelope": []map[string]any{{"name": "fresh"}}}
	canonical := &graph.Node{ID: id, Name: "GET " + route, Kind: graph.KindContract, FilePath: "repo/handler.go", RepoPrefix: "repo", WorkspaceID: "ws", ProjectID: "project", Meta: map[string]any{"type": "http", "role": "provider", "symbol_id": "repo/handler.go::Handle", "workspace": "ws", "project": "project", "contract_owner_record": true, "contract_meta": meta}}
	bridge := &graph.Node{ID: "bridge::ws::project::" + id, Name: "GET " + route, Kind: graph.KindContractBridge, FilePath: indexer.ContractBridgeFilePath, RepoPrefix: "repo", WorkspaceID: "ws", ProjectID: "project", Meta: map[string]any{"contract_type": "http", "canonical_key": "GET " + route, "contract_id": id, "workspace": "ws", "project": "project", "repos": []string{"repo", "b"}, "provider_count": 1, "consumer_count": 1, "cross_repo": true}}
	for _, repo := range targets {
		input, err := graphview.ComposeSelectedContractInputs(repo, actor, captures...)
		require.NoError(t, err)
		f.sequence++
		generation, handle, err := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{OwnerKind: "ref_view", GraphID: "contract-test", LayerID: fmt.Sprintf("analysis-%d", f.sequence), GenerationKind: "commit", TreeOID: fmt.Sprintf("analysis-tree-%d", f.sequence), CreatedAt: 1})
		require.NoError(t, err)
		ownerMeta := make(map[string]any, len(meta))
		for key, value := range meta {
			ownerMeta[key] = value
		}
		kind := graph.EdgeProvides
		if repo == "b" {
			kind = graph.EdgeConsumes
			ownerMeta["response_type"] = "b/types.go::Response"
		}
		owner := &graph.Edge{From: repo + "/handler.go::Handle", To: id, Kind: kind, FilePath: repo + "/handler.go", Meta: map[string]any{"contract_owner_repo_prefix": repo, "contract_owner_workspace": "ws", "contract_owner_project": "project", "contract_owner_type": "http", "contract_owner_symbol_id": repo + "/handler.go::Handle", "contract_owner_meta": ownerMeta}}
		field := "fresh"
		if repo == "b" {
			field = "missing"
		}
		shape := &graph.Node{ID: repo + "/types.go::Response", Name: "Response", Kind: graph.KindType, FilePath: repo + "/types.go", RepoPrefix: repo, Meta: map[string]any{"shape": &contracts.Shape{Kind: "struct", Fields: []contracts.ShapeField{{Name: field, Type: "string"}}}}}
		handle.AddBatch(append([]*graph.Node{canonical, bridge, shape}, nodes...), append([]*graph.Edge{owner, {From: bridge.ID, To: id, Kind: graph.EdgeBridges, FilePath: indexer.ContractBridgeFilePath, Meta: map[string]any{"side": "both"}}}, edges...))
		require.NoError(t, handle.BatchUpsertSymbolFTS([]graph.SymbolFTSItem{
			{NodeID: canonical.ID, Tokens: strings.Join(search.Tokenize(canonical.Name), " ")},
			{NodeID: bridge.ID, Tokens: strings.Join(search.Tokenize(bridge.Name), " ")},
		}))
		require.NoError(t, handle.SetProducerState(store_sqlite.ProducerCompleteness{Producer: string(graphview.CapContracts), State: store_sqlite.ProducerStateComplete}))
		attachment := graph.ContractAttachment{RepoPrefix: repo, CheckoutID: actor, PayloadGeneration: generation, InputVersion: input.State.InputVersion, InputFingerprint: input.State.InputFingerprint}
		receiver := f.store
		if selected != nil {
			receiver = f.store.AtGeneration(selected.GenerationSources()[len(selected.GenerationSources())-1].Handle.ViewGeneration())
		}
		require.NoError(t, receiver.PublishContractAttachmentWithInputsContext(t.Context(), input.State, input.Witnesses, attachment, nil, 2))
	}
}

func requireContractBody(t *testing.T, result *mcplib.CallToolResult, err error) string {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, result)
	text := viewResultText(t, result)
	require.False(t, result.IsError, text)
	return text
}

func TestContractConsumerHeldWorkerKeepsOrdinaryHandlersIndependent(t *testing.T) {
	f := newContractConsumerFixture(t)
	idx := indexer.New(graph.New(), testRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("repo")
	_, err := idx.Index(filepath.Join(f.root, "repo"))
	require.NoError(t, err)
	f.srv.indexer = idx
	held := make(chan struct{})
	queued := make(chan struct{}, 1)
	fake := &contractRuntimeFake{t: t}
	requests, waits := &fake.schedules, &fake.waits
	fake.schedule = func(ctx context.Context, req indexer.ContractScheduleRequest) (indexer.ContractScheduleResult, error) {
		if f.srv.ContractAnalysisShouldYield() {
			t.Error("waiting contract RPC must not park its own producer")
		}
		return scheduledAt(1)(ctx, req)
	}
	fake.waitActor = func(ctx context.Context, actor indexer.ContractActor, seq uint64) (indexer.ContractActorStatus, error) {
		select {
		case queued <- struct{}{}:
		default:
		}
		return waitUntilClosed(held)(ctx, actor, seq)
	}
	f.srv.SetContractAnalysisRuntime(fake.runtime())
	type answer struct {
		result *mcplib.CallToolResult
		err    error
	}
	done := make(chan answer, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f.srv.NoteSessionClient("contract-held-facade", "codex", "1")
	facadeCtx := WithSessionID(ctx, "contract-held-facade")
	go func() {
		result, err := f.request(facadeCtx, "analyze", map[string]any{"kind": "contracts", "options": map[string]any{"action": "list", "wait_deadline": time.Now().Add(8 * time.Second).Format(time.RFC3339Nano)}, "output": map[string]any{"format": "json"}}, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			return f.srv.handleFacade(ctx, "analyze", req)
		})
		done <- answer{result, err}
	}()
	select {
	case <-queued:
	case <-ctx.Done():
		t.Fatal("strict contract RPC did not enter the worker wait")
	}
	select {
	case result := <-done:
		t.Fatalf("contract RPC returned before worker release: %+v", result)
	default:
	}
	for _, test := range []struct {
		name     string
		args     map[string]any
		handler  mcpserver.ToolHandlerFunc
		contains string
	}{
		{"read_file", map[string]any{"path": filepath.Join(f.root, "repo", "handler.go")}, f.srv.handleReadFile, "func Handle"},
		{"get_symbol", map[string]any{"id": "repo/handler.go::Handle", "format": "json"}, f.srv.handleGetSymbol, "Handle"},
		{"get_callers", map[string]any{"id": "repo/handler.go::Handle", "format": "json"}, f.srv.handleGetCallers, "InvokeCaller"},
		{"search_text", map[string]any{"query": "func Handle", "format": "json"}, f.srv.handleSearchText, "func Handle"},
		{"search_symbols", map[string]any{"query": "Handle", "format": "json"}, f.srv.handleSearchSymbols, "Handle"},
	} {
		result, err := f.request(ctx, test.name, test.args, test.handler)
		body := requireContractBody(t, result, err)
		require.Contains(t, body, test.contains)
		if test.name == "search_symbols" {
			require.NotContains(t, body, "/before")
			require.NotContains(t, body, "contract_analysis", "core-only name search never consulted the optional component")
		}
		require.EqualValues(t, 1, requests.Load(), "ordinary %s queued contract analysis", test.name)
		require.EqualValues(t, 1, waits.Load(), "ordinary %s waited for contract analysis", test.name)
	}
	f.publish(t, nil, "", "/after")
	close(held)
	select {
	case result := <-done:
		body := requireContractBody(t, result.result, result.err)
		require.Contains(t, body, "/after")
		require.NotContains(t, body, "/before")
		require.Contains(t, body, `"state":"complete"`)
	case <-ctx.Done():
		t.Fatal("same contract RPC did not complete after publication")
	}
}

func TestContractConsumerOrdinaryNameSearchDoesNotRequireAnalysisStorage(t *testing.T) {
	f := newContractConsumerFixture(t)
	f.srv.SetMaterializer(nil)
	installForbiddenContractRuntime(t, f.srv) // An ordinary name search never schedules or waits.
	result, err := f.request(t.Context(), "search_symbols", map[string]any{"query": "Handle", "format": "json"}, f.srv.handleSearchSymbols)
	body := requireContractBody(t, result, err)
	require.Contains(t, body, "repo/handler.go::Handle")
	require.NotContains(t, body, "/before")
	require.NotContains(t, body, "contract_analysis", "core-only name search never consulted the optional component")
}

func TestContractConsumerRequiredMixedSearchAndRelationsPreserveCore(t *testing.T) {
	f := newContractConsumerFixture(t)
	core := &graph.Node{ID: "repo/handler.go::AfterHelper", Name: "AfterHelper", Kind: graph.KindFunction, FilePath: "repo/handler.go", RepoPrefix: "repo"}
	table := &graph.Node{ID: "repo/schema.sql::items", Name: "items", Kind: graph.KindType, FilePath: "repo/schema.sql", RepoPrefix: "repo"}
	f.store.AddBatch([]*graph.Node{core, table}, []*graph.Edge{{From: "repo/handler.go::Handle", To: table.ID, Kind: graph.EdgeProvides, FilePath: "repo/schema.sql"}})
	require.NoError(t, f.store.BatchUpsertSymbolFTS([]graph.SymbolFTSItem{{NodeID: core.ID, Tokens: "after helper"}}))
	f.publish(t, nil, "", "/after")
	installForbiddenContractRuntime(t, f.srv) // A current mixed request never schedules or waits.
	result, err := f.request(t.Context(), "search_symbols", map[string]any{"query": "after", "format": "json", requiredCapabilitiesArgName: string(graphview.CapContracts)}, f.srv.handleSearchSymbols)
	body := requireContractBody(t, result, err)
	require.Contains(t, body, core.ID)
	require.Contains(t, body, "http::GET::/after")
	require.NotContains(t, body, "/before")
	result, err = f.request(t.Context(), "graph_query", map[string]any{"query": "nodes name~Handle | traverse provides,calls both", "format": "json", requiredCapabilitiesArgName: string(graphview.CapContracts)}, f.srv.handleGraphQuery)
	body = requireContractBody(t, result, err)
	require.Contains(t, body, table.ID, "noncontract SQL Provides edge must survive")
	require.Contains(t, body, "InvokeCaller", "ordinary caller edge must survive")
	require.Contains(t, body, "http::GET::/after")
	require.NotContains(t, body, "/before")
}

func TestContractConsumerWaitHonorsOriginalDeadlineAndCancellation(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(fmt.Sprint(canceled), func(t *testing.T) {
			f := newContractConsumerFixture(t)
			entered := make(chan struct{}, 1)
			fake := &contractRuntimeFake{t: t, schedule: scheduledAt(1), waitActor: func(ctx context.Context, _ indexer.ContractActor, _ uint64) (indexer.ContractActorStatus, error) {
				entered <- struct{}{}
				<-ctx.Done()
				return indexer.ContractActorStatus{}, ctx.Err()
			}}
			f.srv.SetContractAnalysisRuntime(fake.runtime())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			args := map[string]any{"action": "list", "wait_deadline": time.Now().Add(time.Second).Format(time.RFC3339Nano)}
			type answer struct {
				result *mcplib.CallToolResult
				err    error
			}
			done := make(chan answer, 1)
			go func() {
				result, err := f.request(ctx, "contracts", args, f.srv.handleContracts)
				done <- answer{result, err}
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("contract wait did not start")
			}
			if canceled {
				cancel()
			}
			select {
			case result := <-done:
				if result.err != nil {
					require.True(t, canceled)
					require.ErrorIs(t, result.err, context.Canceled)
					require.Nil(t, result.result)
				} else {
					require.NotNil(t, result.result)
					require.True(t, result.result.IsError)
					require.Contains(t, viewResultText(t, result.result), "required_capability_incomplete")
					require.NotContains(t, viewResultText(t, result.result), "/before")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("contract wait ignored deadline/cancellation")
			}
		})
	}
}

func TestContractConsumerRecapturesSupersededInputsWithinSameRPC(t *testing.T) {
	f := newContractConsumerFixture(t)
	first := make(chan struct{})
	changed := make(chan struct{})
	current := make(chan *graphview.SelectedContractInputs, 1)
	held := make(chan struct{})
	fake := &contractRuntimeFake{t: t}
	fake.schedule = func(_ context.Context, req indexer.ContractScheduleRequest) (indexer.ContractScheduleResult, error) {
		req.Source.Release()
		n := fake.schedules.Load()
		if n == 1 {
			close(first)
		} else {
			current <- req.Inputs
		}
		return indexer.ContractScheduleResult{Result: indexer.ContractScheduled, Actor: req.Actor, ArrivalSeq: uint64(n)}, nil
	}
	fake.waitActor = func(ctx context.Context, actor indexer.ContractActor, seq uint64) (indexer.ContractActorStatus, error) {
		if seq == 1 {
			// The inputs move while the request waits: the promise for the
			// superseded vector resolves stale, and the request captures
			// again once the input epoch moved past its sample.
			select {
			case <-changed:
				return indexer.ContractActorStatus{Result: indexer.ContractActorInputsStale, Seq: seq}, nil
			case <-ctx.Done():
				return indexer.ContractActorStatus{}, ctx.Err()
			}
		}
		return waitUntilClosed(held)(ctx, actor, seq)
	}
	f.srv.SetContractAnalysisRuntime(fake.runtime())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan *mcplib.CallToolResult, 1)
	go func() {
		result, _ := f.request(ctx, "contracts", map[string]any{"action": "list", "format": "json", "wait_deadline": time.Now().Add(8 * time.Second).Format(time.RFC3339Nano)}, f.srv.handleContracts)
		done <- result
	}()
	select {
	case <-first:
	case <-ctx.Done():
		t.Fatal("first selected input request did not start")
	}
	old := f.states["repo"]
	next := old
	next.InputFingerprint = "repo-newer"
	require.NoError(t, f.store.BeginContractInputMutationContext(t.Context(), &old, next, nil))
	require.NoError(t, f.store.AcceptContractInputMutationContext(t.Context(), next))
	f.states["repo"] = next
	fake.epoch.Add(1) // The accept announces itself.
	close(changed)
	select {
	case capture := <-current:
		found := false
		for _, witness := range capture.Witnesses {
			if witness.State.RepoPrefix == "repo" && witness.Found {
				require.Equal(t, next.InputFingerprint, witness.State.InputFingerprint)
				found = true
			}
		}
		require.True(t, found)
	case <-ctx.Done():
		t.Fatal("same RPC did not recapture superseded contract inputs")
	}
	f.publish(t, nil, "", "/after-newer-input")
	close(held)
	select {
	case result := <-done:
		require.False(t, result.IsError, viewResultText(t, result))
		require.Contains(t, viewResultText(t, result), "/after-newer-input")
	case <-ctx.Done():
		t.Fatal("same RPC did not return the current attachment")
	}
}

func TestContractConsumerNonemptySelectedHandlersUseOneCoherentCohort(t *testing.T) {
	f := newContractConsumerFixture(t)
	f.publish(t, nil, "", "/after")
	installForbiddenContractRuntime(t, f.srv) // A ready attachment schedules and waits on nothing.
	for _, test := range []struct {
		name     string
		args     map[string]any
		handler  mcpserver.ToolHandlerFunc
		contains string
	}{
		{"contracts", map[string]any{"action": "check", "format": "json"}, f.srv.handleContracts, `"matched_pairs":1`},
		{"contracts", map[string]any{"action": "validate", "format": "json"}, f.srv.handleContracts, "response_field_removed"},
		{"api_impact", map[string]any{"route": "/after", "format": "json"}, f.srv.handleAPIImpact, `"success":["fresh"]`},
		{"contracts", map[string]any{"action": "bridge", "query": "after", "format": "json"}, f.srv.handleContracts, "bridge::ws::project::http::GET::/after"},
		{"contracts", map[string]any{"action": "bridge", "mode": "impact", "symbol": "repo/handler.go::Handle", "format": "json"}, f.srv.handleContracts, "bridge::ws::project::http::GET::/after"},
		{"analyze", map[string]any{"kind": "route_frameworks", "format": "json"}, f.srv.handleAnalyze, `"test-framework":1`},
		{"get_symbol", map[string]any{"id": "http::GET::/after", "format": "json"}, f.srv.handleGetSymbol, "http::GET::/after"},
		{"analyze", map[string]any{"kind": "contracts", "options": map[string]any{"action": "check"}, "output": map[string]any{"format": "json"}}, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			return f.srv.handleFacade(ctx, "analyze", req)
		}, `"matched_pairs":1`},
		{"change", map[string]any{"operation": "api_impact", "options": map[string]any{"route": "/after"}, "output": map[string]any{"format": "json"}}, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			return f.srv.handleFacade(ctx, "change", req)
		}, `"success":["fresh"]`},
	} {
		t.Run(test.name+"/"+fmt.Sprint(test.args), func(t *testing.T) {
			ctx := t.Context()
			if test.args["output"] != nil {
				// Facade rows negotiate their surface even when the server is pinned to full.
				f.srv.NoteSessionToolPolicy("contract-current-facade", FacadeSurfaceVersion, "hide")
				f.srv.NoteSessionClient("contract-current-facade", "codex", "1")
				ctx = WithSessionID(ctx, "contract-current-facade")
			}
			result, err := f.request(ctx, test.name, test.args, test.handler)
			body := requireContractBody(t, result, err)
			require.Contains(t, body, test.contains)
			require.NotContains(t, body, "/before")
			var object map[string]any
			require.NoError(t, json.Unmarshal([]byte(body), &object))
			require.Equal(t, "complete", object["contract_analysis"].(map[string]any)["state"])
		})
	}
}

func TestContractConsumerLinkedCompanionBindingUsesActualMaterializedAncestry(t *testing.T) {
	f := newContractConsumerFixture(t)
	graphID := indexer.GraphIDFor("repo")
	worktreeRoot := filepath.Join(f.root, "worktree")
	require.NoError(t, os.MkdirAll(worktreeRoot, 0o755))
	seedViewCatalog(t, f.store, graphID, filepath.Join(f.root, "repo"), worktreeRoot)
	generation, handle, err := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: graphID, CheckoutID: viewTestWorktree, LayerID: "selected-contract-core", GenerationKind: "commit", TreeOID: "selected-contract-tree", CreatedAt: 1000})
	require.NoError(t, err)
	state := graph.ContractInputState{RepoPrefix: "repo", CheckoutID: viewTestWorktree, InputVersion: "boundary-v1", InputFingerprint: "selected-linked", Accepted: true}
	require.NoError(t, handle.SetContractInputStateWithWorkContext(t.Context(), nil, state, nil))
	handle.AddBatch([]*graph.Node{{ID: "repo/handler.go", Name: "handler.go", Kind: graph.KindFile, FilePath: "repo/handler.go", RepoPrefix: "repo"}, {ID: "repo/handler.go::Handle", Name: "SelectedLinkedHandler", Kind: graph.KindFunction, FilePath: "repo/handler.go", RepoPrefix: "repo", WorkspaceID: "ws", ProjectID: "project"}}, nil)
	require.NoError(t, handle.SetFileMasks([]store_sqlite.FileMask{{RepoPrefix: "repo", FilePath: "repo/handler.go", Mode: store_sqlite.OwnershipReplace}}))
	require.NoError(t, f.store.PublishPayloadGeneration(t.Context(), generation, 2000))
	dirty, dirtyHandle, err := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: graphID, CheckoutID: viewTestWorktree, LayerID: "selected-contract-dirty", GenerationKind: "dirty", BaseGenerationID: generation, TreeOID: "selected-contract-tree", CreatedAt: 3000})
	require.NoError(t, err)
	require.NoError(t, dirtyHandle.SetContractInputStateWithWorkContext(t.Context(), &state, state, nil))
	require.NoError(t, f.store.PublishPayloadGeneration(t.Context(), dirty, 4000))
	routeViewCheckout(t, f.store, graphID, generation, dirty, store_sqlite.RouteActive)
	selected, err := f.srv.materializer.MaterializeCheckout(t.Context(), viewTestWorktree)
	require.NoError(t, err)
	defer selected.Close()
	require.True(t, selected.ComposesBaseCorpus())
	f.publish(t, nil, "", "/primary-only")
	f.publish(t, selected, viewTestWorktree, "/linked-only")
	installForbiddenContractRuntime(t, f.srv) // The selected attachments bind without a schedule or a wait.
	ctx := WithSessionCWD(WithSessionID(t.Context(), "contract-linked"), worktreeRoot)
	result, err := f.request(ctx, "contracts", map[string]any{"action": "check", "format": "json", "view": map[string]any{"kind": "worktree", "checkout_id": viewTestWorktree}}, f.srv.handleContracts)
	body := requireContractBody(t, result, err)
	require.Contains(t, body, "/linked-only")
	require.Contains(t, body, `"matched_pairs":1`)
	require.NotContains(t, body, "/primary-only")
	// The companion attachment is selected under the linked cohort actor, not
	// the companion's latest primary actor. Core source fallback also uses the
	// selected linked source for repo, preserving its current declaration.
	binding, pending, err := f.srv.openContractConsumerBinding(t.Context(), selected, viewTestWorktree, []string{"repo", "b"})
	require.NoError(t, err)
	require.Nil(t, pending)
	defer binding.close()
	require.Equal(t, viewTestWorktree, binding.views["b"].Attachment.CheckoutID)
	reader, err := binding.analysisReader(t.Context())
	require.NoError(t, err)
	require.Equal(t, "SelectedLinkedHandler", reader.GetNode("repo/handler.go::Handle").Name)
}

func TestContractConsumerAdmissionExcludesOtherWorkspaces(t *testing.T) {
	stack := newViewStack(t)
	req := mcplib.CallToolRequest{}
	req.Params.Name = "contracts"
	req.Params.Arguments = map[string]any{"action": "check"}
	ctx := WithSessionCWD(WithSessionID(t.Context(), "contract-workspace"), stack.repoRoot)
	repos, err := stack.srv.contractConsumerRepos(ctx, req)
	require.NoError(t, err)
	require.Equal(t, []string{"repo"}, repos)
	// An explicitly unbound caller retains all-repo semantics, rather than
	// quietly receiving the first repo merely to make the census cheaper.
	repos, err = stack.srv.contractConsumerRepos(t.Context(), req)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"repo", "other"}, repos)
}

func TestContractConsumerIndependentDependencyAndConfigEdgesKeepCoreDeclarations(t *testing.T) {
	f := newContractConsumerFixture(t)
	ctor := &graph.Node{ID: "repo/beans.java::Ctor", Name: "CurrentCoreCtor", Kind: graph.KindFunction, FilePath: "repo/beans.java", RepoPrefix: "repo", WorkspaceID: "ws", ProjectID: "project"}
	bean := &graph.Node{ID: "repo/beans.java::Bean", Name: "CurrentBean", Kind: graph.KindFunction, FilePath: ctor.FilePath, RepoPrefix: "repo", WorkspaceID: "ws", ProjectID: "project"}
	oldBean := &graph.Node{ID: "repo/beans.java::OldBean", Name: "OldBean", Kind: graph.KindFunction, FilePath: ctor.FilePath, RepoPrefix: "repo"}
	removed := &graph.Node{ID: "config::REMOVED", Name: "REMOVED", Kind: graph.KindConfigKey, RepoPrefix: "repo"}
	current := &graph.Node{ID: "config::DATABASE_URL", Name: "DATABASE_URL", Kind: graph.KindConfigKey, RepoPrefix: "repo", WorkspaceID: "ws", ProjectID: "project"}
	f.store.AddBatch([]*graph.Node{ctor, bean, oldBean, removed}, []*graph.Edge{
		{From: ctor.ID, To: oldBean.ID, Kind: graph.EdgeCalls, FilePath: ctor.FilePath, Meta: map[string]any{"via": "spring.Bean"}},
		{From: ctor.ID, To: removed.ID, Kind: graph.EdgeReadsConfig, FilePath: ctor.FilePath},
	})
	analysisCtor := *ctor
	analysisCtor.Name = "AnalysisSnapshotCtor"
	f.publishRows(t, nil, "", "/after", []*graph.Node{&analysisCtor, bean, current}, []*graph.Edge{
		{From: ctor.ID, To: bean.ID, Kind: graph.EdgeCalls, FilePath: ctor.FilePath, Meta: map[string]any{"via": "spring.Bean", "confidence": 1.0}},
		{From: ctor.ID, To: current.ID, Kind: graph.EdgeReadsConfig, FilePath: ctor.FilePath, Meta: map[string]any{"source": "configuration"}},
	})
	installForbiddenContractRuntime(t, f.srv) // A complete dependency payload schedules and waits on nothing.
	result, err := f.request(t.Context(), "get_symbol", map[string]any{"id": ctor.ID, "format": "json", requiredCapabilitiesArgName: string(graphview.CapContracts)}, f.srv.handleGetSymbol)
	body := requireContractBody(t, result, err)
	require.Contains(t, body, "CurrentCoreCtor")
	require.NotContains(t, body, "AnalysisSnapshotCtor")
	for _, traversal := range []string{"calls", "reads_config"} {
		result, err := f.request(t.Context(), "graph_query", map[string]any{"query": "nodes name~CurrentCoreCtor | traverse " + traversal + " out", "format": "json", requiredCapabilitiesArgName: string(graphview.CapContracts)}, f.srv.handleGraphQuery)
		body := requireContractBody(t, result, err)
		require.NotContains(t, body, "AnalysisSnapshotCtor")
		require.NotContains(t, body, "OldBean")
		require.NotContains(t, body, "REMOVED")
		if traversal == "calls" {
			require.Contains(t, body, bean.ID)
		} else {
			require.Contains(t, body, current.ID)
		}
	}
	result, err = f.request(t.Context(), "get_symbol", map[string]any{"id": current.ID, "format": "json"}, f.srv.handleGetSymbol)
	require.Contains(t, requireContractBody(t, result, err), current.ID)
	result, err = f.request(t.Context(), "get_symbol", map[string]any{"id": removed.ID, "format": "json"}, f.srv.handleGetSymbol)
	require.NotContains(t, requireContractBody(t, result, err), `"kind":"config_key"`)
	binding, pending, err := f.srv.openContractConsumerBinding(t.Context(), nil, "", []string{"repo", "b"})
	require.NoError(t, err)
	require.Nil(t, pending)
	defer binding.close()
	reader, err := binding.analysisReader(t.Context())
	require.NoError(t, err)
	var spring *graph.Edge
	for _, edge := range reader.GetOutEdges(ctor.ID) {
		if edge.Kind == graph.EdgeCalls {
			spring = edge
		}
	}
	require.NotNil(t, spring)
	require.Equal(t, "spring.Bean", spring.Meta["via"])
}

func TestContractConsumerRepoSelectorUsesFullAdmittedCohortAndSharedOwner(t *testing.T) {
	f := newContractConsumerFixture(t)
	f.publish(t, nil, "", "/after")
	installForbiddenContractRuntime(t, f.srv) // A coherent ready cohort schedules and waits on nothing.
	result, err := f.request(t.Context(), "search_symbols", map[string]any{"repo": "b", "query": "after", "kind": "contract", "format": "json"}, f.srv.handleSearchSymbols)
	require.Contains(t, requireContractBody(t, result, err), "http::GET::/after", "B's consumer owns the global canonical scalar stored under repo")
	result, err = f.request(t.Context(), "get_symbol", map[string]any{"repo": "b", "id": "http::GET::/after", "format": "json"}, f.srv.handleGetSymbol)
	require.Contains(t, requireContractBody(t, result, err), `"kind":"contract"`)
	result, err = f.request(t.Context(), "graph_query", map[string]any{"repo": "b", "query": "nodes kind=contract", "format": "json"}, f.srv.handleGraphQuery)
	require.Contains(t, requireContractBody(t, result, err), "http::GET::/after")
}

func TestContractConsumerOrdinaryCallersAndTraversalExcludeLegacyDerivedLinks(t *testing.T) {
	f := newContractConsumerFixture(t)
	legacy := &graph.Node{ID: "repo/beans.java::LegacyInjection", Name: "LegacyInjection", Kind: graph.KindFunction, FilePath: "repo/beans.java", RepoPrefix: "repo"}
	table := &graph.Node{ID: "repo/schema.sql::items", Name: "items", Kind: graph.KindTable, FilePath: "repo/schema.sql", RepoPrefix: "repo"}
	f.store.AddBatch([]*graph.Node{legacy, table}, []*graph.Edge{
		{From: legacy.ID, To: "repo/handler.go::Handle", Kind: graph.EdgeCalls, FilePath: legacy.FilePath, Meta: map[string]any{"via": "spring.Bean"}},
		{From: legacy.ID, To: "repo/handler.go::Handle", Kind: graph.EdgeMatches, FilePath: legacy.FilePath},
		{From: "repo/handler.go::Handle", To: table.ID, Kind: graph.EdgeProvides, FilePath: table.FilePath},
	})
	installForbiddenContractRuntime(t, f.srv) // An ordinary traversal schedules and waits on nothing.
	// No input or attachment reader is available. Existing core endpoint rows
	// are the only evidence the adjacency filter needs.
	f.srv.materializer = nil
	ordinary := f.srv.readerFor(t.Context())
	var sqlRows int
	for edge := range ordinary.EdgesByKind(graph.EdgeProvides) {
		require.NotEqual(t, "http::GET::/before", edge.To)
		if edge.To == table.ID {
			sqlRows++
		}
	}
	require.Equal(t, 1, sqlRows, "iterator preserves actual SQL ownership")
	for edge := range ordinary.EdgesByKind(graph.EdgeCalls) {
		require.NotEqual(t, legacy.ID, edge.From)
	}
	result, err := f.request(t.Context(), "get_callers", map[string]any{"id": "repo/handler.go::Handle", "format": "json"}, f.srv.handleGetCallers)
	body := requireContractBody(t, result, err)
	require.Contains(t, body, "InvokeCaller")
	require.NotContains(t, body, "LegacyInjection")
	result, err = f.request(t.Context(), "graph_query", map[string]any{"query": "nodes name~Handle | traverse provides,calls,matches both", "format": "json"}, f.srv.handleGraphQuery)
	// Explicit matches selects strict contract readiness; use a core-only
	// generic traversal to prove callers and ordinary SQL are independent.
	require.NoError(t, err)
	require.True(t, result.IsError)
	result, err = f.request(t.Context(), "graph_query", map[string]any{"query": "nodes name~Handle | traverse provides,calls both", "format": "json"}, f.srv.handleGraphQuery)
	body = requireContractBody(t, result, err)
	require.Contains(t, body, table.ID)
	require.Contains(t, body, "InvokeCaller")
	require.NotContains(t, body, "LegacyInjection")
	require.NotContains(t, body, "http::GET::/before")
}

func TestContractConsumerYieldCountsOrdinaryWorkAndBalancesFailure(t *testing.T) {
	f := newContractConsumerFixture(t)
	// The contract call's own dispatch grant and two others: at the pressure
	// threshold once the waiting call is left out, past it otherwise.
	for range 3 {
		runtimeactivity.BeginDispatch()
	}
	defer func() {
		for range 3 {
			runtimeactivity.EndDispatch()
		}
	}()
	fake := &contractRuntimeFake{t: t, waitActor: func(context.Context, indexer.ContractActor, uint64) (indexer.ContractActorStatus, error) {
		return indexer.ContractActorStatus{}, context.Canceled
	}}
	fake.schedule = func(ctx context.Context, req indexer.ContractScheduleRequest) (indexer.ContractScheduleResult, error) {
		if f.srv.ContractAnalysisShouldYield() {
			t.Error("contract waiter self-starved")
		}
		runtimeactivity.BeginDispatch()
		if !f.srv.ContractAnalysisShouldYield() {
			t.Error("ordinary concurrent tool did not retain priority")
		}
		runtimeactivity.EndDispatch()
		return scheduledAt(1)(ctx, req)
	}
	f.srv.SetContractAnalysisRuntime(fake.runtime())
	_, _, err := f.srv.scheduleAndWaitContractAnalysis(t.Context(), indexer.NewContractActor("", []string{"repo"}), nil, &pendingContractBinding{}, 0, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, f.srv.contractAnalysisWaiters.Load())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, f.srv.waitContractInputs(ctx, 0), context.Canceled)
	require.Zero(t, f.srv.contractAnalysisWaiters.Load(), "every producer wait balances the waiter count")
	require.True(t, f.srv.ContractAnalysisShouldYield())
}

// TestContractAnalysisDemandSeesCallsBetweenSamples: a pressure pulse (here
// an edit receipt) that rises and falls between two samples is busy at
// neither, but it moves the demand sequence the contract scheduler's idle
// window watches.
func TestContractAnalysisDemandSeesCallsBetweenSamples(t *testing.T) {
	f := newContractConsumerFixture(t)
	_, before := f.srv.ContractAnalysisDemand()
	runtimeactivity.BeginEditReceipt()
	busy, during := f.srv.ContractAnalysisDemand()
	runtimeactivity.EndEditReceipt()
	_, after := f.srv.ContractAnalysisDemand()
	require.True(t, busy)
	require.Greater(t, during, before, "the rise moves the sequence")
	require.Greater(t, after, during, "so does the fall")
}

func (f *contractConsumerFixture) strictList(ctx context.Context, wait time.Duration) (*mcplib.CallToolResult, error) {
	return f.request(ctx, "contracts", map[string]any{"action": "list", "format": "json", "wait_deadline": time.Now().Add(wait).Format(time.RFC3339Nano)}, f.srv.handleContracts)
}

// TestContractConsumerWaitsOnTheActorPromiseNotByRecapture: unrelated core
// acceptances move the input epoch while the strict call waits; it waits on
// the actor's promise alone and schedules its inputs once.
func TestContractConsumerWaitsOnTheActorPromiseNotByRecapture(t *testing.T) {
	f := newContractConsumerFixture(t)
	release := make(chan struct{})
	fake := &contractRuntimeFake{t: t, waitActor: waitUntilClosed(release)}
	var strict, targeted atomic.Bool
	fake.schedule = func(ctx context.Context, req indexer.ContractScheduleRequest) (indexer.ContractScheduleResult, error) {
		strict.Store(req.Strict)
		targeted.Store(req.PriorityTarget)
		return scheduledAt(1)(ctx, req)
	}
	f.srv.SetContractAnalysisRuntime(fake.runtime())
	done := make(chan *mcplib.CallToolResult, 1)
	go func() {
		result, _ := f.strictList(t.Context(), 20*time.Second)
		done <- result
	}()
	require.Eventually(t, func() bool { return fake.waits.Load() == 1 }, 10*time.Second, time.Millisecond)
	for range 20 {
		fake.epoch.Add(1)
		time.Sleep(10 * time.Millisecond)
	}
	f.publish(t, nil, "", "/after")
	close(release)
	select {
	case result := <-done:
		require.False(t, result.IsError, viewResultText(t, result))
		require.Contains(t, viewResultText(t, result), "/after")
	case <-time.After(20 * time.Second):
		t.Fatal("the strict call did not complete")
	}
	require.EqualValues(t, 1, fake.schedules.Load(), "one schedule for one key")
	require.True(t, strict.Load(), "a waiting caller marks its request strict")
	require.False(t, targeted.Load(), "an untargeted strict request carries no priority target, only the strict marker")
}

// TestContractConsumerStaleInputsWaitForTheInputEpoch: inputs whose capture
// went stale are captured again once the input epoch moves, and at most
// once a second while it does not.
func TestContractConsumerStaleInputsWaitForTheInputEpoch(t *testing.T) {
	f := newContractConsumerFixture(t)
	fake := &contractRuntimeFake{t: t, schedule: scheduledAt(1), waitActor: func(_ context.Context, _ indexer.ContractActor, seq uint64) (indexer.ContractActorStatus, error) {
		return indexer.ContractActorStatus{Result: indexer.ContractActorInputsStale, Seq: seq}, nil
	}}
	f.srv.SetContractAnalysisRuntime(fake.runtime())
	start := time.Now()
	result, err := f.strictList(t.Context(), 2500*time.Millisecond)
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, viewResultText(t, result), "required_capability_incomplete")
	elapsed := time.Since(start)
	require.LessOrEqual(t, fake.captures.Load(), int64(elapsed/time.Second)+2, "one capture per second with no epoch move, %d in %s", fake.captures.Load(), elapsed)
}

// TestContractConsumerQueueFullIsRetryableNeverUnavailable: a full
// scheduler is waited out until capacity frees; at the deadline the call is
// refused as incomplete with a retry hint, never as unavailable.
func TestContractConsumerQueueFullIsRetryableNeverUnavailable(t *testing.T) {
	full := func(_ context.Context, req indexer.ContractScheduleRequest) (indexer.ContractScheduleResult, error) {
		req.Source.Release()
		return indexer.ContractScheduleResult{}, &indexer.ContractQueueFullError{RetryAfter: 3 * time.Second}
	}
	t.Run("deadline", func(t *testing.T) {
		f := newContractConsumerFixture(t)
		fake := &contractRuntimeFake{t: t, schedule: full}
		f.srv.SetContractAnalysisRuntime(fake.runtime())
		result, err := f.strictList(t.Context(), time.Second)
		require.NoError(t, err)
		text := viewResultText(t, result)
		require.True(t, result.IsError)
		require.Contains(t, text, "required_capability_incomplete")
		require.Contains(t, text, "retry after 3s")
		require.NotContains(t, text, "capability_unavailable")
	})
	t.Run("capacity", func(t *testing.T) {
		f := newContractConsumerFixture(t)
		release := make(chan struct{})
		var refused atomic.Bool
		fake := &contractRuntimeFake{t: t, waitActor: waitUntilClosed(release)}
		fake.schedule = func(ctx context.Context, req indexer.ContractScheduleRequest) (indexer.ContractScheduleResult, error) {
			if refused.CompareAndSwap(false, true) {
				go func() {
					time.Sleep(50 * time.Millisecond)
					fake.capacity.Add(1)
				}()
				return full(ctx, req)
			}
			return scheduledAt(2)(ctx, req)
		}
		f.srv.SetContractAnalysisRuntime(fake.runtime())
		go func() {
			for fake.waits.Load() == 0 {
				time.Sleep(time.Millisecond)
			}
			f.publish(t, nil, "", "/after")
			close(release)
		}()
		result, err := f.strictList(t.Context(), 10*time.Second)
		require.NoError(t, err)
		require.False(t, result.IsError, viewResultText(t, result))
		require.EqualValues(t, 2, fake.schedules.Load(), "asked again once capacity freed")
	})
}

// TestContractConsumerPendingInputsWithACurrentBaselineWait: inputs not yet
// accepted are scheduled and waited on; the call completes once they are
// accepted and published, never refused as unavailable.
func TestContractConsumerPendingInputsWithACurrentBaselineWait(t *testing.T) {
	f := newContractConsumerFixture(t)
	old := f.states["repo"]
	pending := old
	pending.InputFingerprint = "repo-pending"
	pending.Accepted = false
	require.NoError(t, f.store.BeginContractInputMutationContext(t.Context(), &old, pending, nil))
	var seen atomic.Bool
	fake := &contractRuntimeFake{t: t}
	fake.schedule = func(_ context.Context, req indexer.ContractScheduleRequest) (indexer.ContractScheduleResult, error) {
		req.Source.Release()
		result := indexer.ContractScheduleResult{Result: indexer.ContractScheduled, Actor: req.Actor, ArrivalSeq: 1}
		if req.Inputs != nil && !req.Inputs.State.Accepted {
			seen.Store(true)
			result.Result = indexer.ContractDeferred
		}
		return result, nil
	}
	fake.waitActor = func(ctx context.Context, _ indexer.ContractActor, seq uint64) (indexer.ContractActorStatus, error) {
		if seq == 1 && seen.Load() {
			// The inputs are accepted and published meanwhile.
			accepted := pending
			accepted.Accepted = true
			if err := f.store.AcceptContractInputMutationContext(ctx, accepted); err != nil {
				return indexer.ContractActorStatus{}, err
			}
			f.states["repo"] = accepted
			f.publish(t, nil, "", "/accepted")
			fake.epoch.Add(1)
			return indexer.ContractActorStatus{Result: indexer.ContractActorKeyMoved, Seq: seq}, nil
		}
		return indexer.ContractActorStatus{Result: indexer.ContractActorPublished, Seq: seq}, nil
	}
	f.srv.SetContractAnalysisRuntime(fake.runtime())
	result, err := f.strictList(t.Context(), 10*time.Second)
	require.NoError(t, err)
	require.False(t, result.IsError, viewResultText(t, result))
	require.True(t, seen.Load(), "the pending inputs were scheduled")
	require.Contains(t, viewResultText(t, result), "/accepted")
}

// TestContractConsumerArrivalAtAPublishedKeyCompletesWithoutARerun: inputs
// published before the call complete it with no schedule; inputs published
// between the open and the schedule, or between the schedule and the wait,
// complete it at the next open.
func TestContractConsumerArrivalAtAPublishedKeyCompletesWithoutARerun(t *testing.T) {
	t.Run("before", func(t *testing.T) {
		f := newContractConsumerFixture(t)
		f.publish(t, nil, "", "/after")
		fake := installForbiddenContractRuntime(t, f.srv)
		result, err := f.strictList(t.Context(), 5*time.Second)
		require.NoError(t, err)
		require.False(t, result.IsError, viewResultText(t, result))
		require.Zero(t, fake.schedules.Load())
	})
	for _, race := range []string{"schedule", "wait"} {
		t.Run(race, func(t *testing.T) {
			f := newContractConsumerFixture(t)
			fake := &contractRuntimeFake{t: t}
			fake.schedule = func(_ context.Context, req indexer.ContractScheduleRequest) (indexer.ContractScheduleResult, error) {
				req.Source.Release()
				result := indexer.ContractScheduleResult{Result: indexer.ContractScheduled, Actor: req.Actor, ArrivalSeq: 1}
				if race == "schedule" {
					f.publish(t, nil, "", "/after")
					result.Result = indexer.ContractNoop
				}
				return result, nil
			}
			fake.waitActor = func(_ context.Context, _ indexer.ContractActor, seq uint64) (indexer.ContractActorStatus, error) {
				if race == "wait" {
					f.publish(t, nil, "", "/after")
				}
				return indexer.ContractActorStatus{Result: indexer.ContractActorPublished, Seq: seq}, nil
			}
			f.srv.SetContractAnalysisRuntime(fake.runtime())
			result, err := f.strictList(t.Context(), 5*time.Second)
			require.NoError(t, err)
			require.False(t, result.IsError, viewResultText(t, result))
			require.Contains(t, viewResultText(t, result), "/after")
			require.EqualValues(t, 1, fake.schedules.Load(), "no rerun at a published key")
		})
	}
}

// TestContractConsumerWorktreeStaleCaptureWakesTheWaiter: a linked
// worktree's capture that went stale resolves the request's promise; the
// request captures its view again, schedules it with a fresh source and
// completes once the selected attachments are published.
func TestContractConsumerWorktreeStaleCaptureWakesTheWaiter(t *testing.T) {
	f := newContractConsumerFixture(t)
	graphID := indexer.GraphIDFor("repo")
	worktreeRoot := filepath.Join(f.root, "worktree")
	require.NoError(t, os.MkdirAll(worktreeRoot, 0o755))
	seedViewCatalog(t, f.store, graphID, filepath.Join(f.root, "repo"), worktreeRoot)
	generation, handle, err := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: graphID, CheckoutID: viewTestWorktree, LayerID: "stale-contract-core", GenerationKind: "commit", TreeOID: "stale-contract-tree", CreatedAt: 1000})
	require.NoError(t, err)
	state := graph.ContractInputState{RepoPrefix: "repo", CheckoutID: viewTestWorktree, InputVersion: "boundary-v1", InputFingerprint: "selected-linked", Accepted: true}
	require.NoError(t, handle.SetContractInputStateWithWorkContext(t.Context(), nil, state, nil))
	handle.AddBatch([]*graph.Node{{ID: "repo/handler.go", Name: "handler.go", Kind: graph.KindFile, FilePath: "repo/handler.go", RepoPrefix: "repo"}, {ID: "repo/handler.go::Handle", Name: "Handle", Kind: graph.KindFunction, FilePath: "repo/handler.go", RepoPrefix: "repo", WorkspaceID: "ws", ProjectID: "project"}}, nil)
	require.NoError(t, handle.SetFileMasks([]store_sqlite.FileMask{{RepoPrefix: "repo", FilePath: "repo/handler.go", Mode: store_sqlite.OwnershipReplace}}))
	require.NoError(t, f.store.PublishPayloadGeneration(t.Context(), generation, 2000))
	dirty, dirtyHandle, err := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: graphID, CheckoutID: viewTestWorktree, LayerID: "stale-contract-dirty", GenerationKind: "dirty", BaseGenerationID: generation, TreeOID: "stale-contract-tree", CreatedAt: 3000})
	require.NoError(t, err)
	require.NoError(t, dirtyHandle.SetContractInputStateWithWorkContext(t.Context(), &state, state, nil))
	require.NoError(t, f.store.PublishPayloadGeneration(t.Context(), dirty, 4000))
	routeViewCheckout(t, f.store, graphID, generation, dirty, store_sqlite.RouteActive)
	selected, err := f.srv.materializer.MaterializeCheckout(t.Context(), viewTestWorktree)
	require.NoError(t, err)
	defer selected.Close()
	f.publish(t, nil, "", "/primary-only")
	var sources atomic.Int64
	fake := &contractRuntimeFake{t: t}
	fake.schedule = func(_ context.Context, req indexer.ContractScheduleRequest) (indexer.ContractScheduleResult, error) {
		if req.Source != nil {
			sources.Add(1)
		}
		req.Source.Release()
		return indexer.ContractScheduleResult{Result: indexer.ContractScheduled, Actor: req.Actor, ArrivalSeq: uint64(fake.schedules.Load())}, nil
	}
	fake.waitActor = func(_ context.Context, _ indexer.ContractActor, seq uint64) (indexer.ContractActorStatus, error) {
		if seq == 1 {
			fake.epoch.Add(1)
			return indexer.ContractActorStatus{Result: indexer.ContractActorInputsStale, Seq: seq}, nil
		}
		f.publish(t, selected, viewTestWorktree, "/linked-only")
		return indexer.ContractActorStatus{Result: indexer.ContractActorPublished, Seq: seq}, nil
	}
	f.srv.SetContractAnalysisRuntime(fake.runtime())
	ctx := WithSessionCWD(WithSessionID(t.Context(), "contract-linked-stale"), worktreeRoot)
	result, err := f.request(ctx, "contracts", map[string]any{"action": "check", "format": "json", "view": map[string]any{"kind": "worktree", "checkout_id": viewTestWorktree}, "wait_deadline": time.Now().Add(10 * time.Second).Format(time.RFC3339Nano)}, f.srv.handleContracts)
	body := requireContractBody(t, result, err)
	require.Contains(t, body, "/linked-only")
	require.EqualValues(t, 2, fake.schedules.Load(), "the stale promise asked for the view's inputs again")
	require.EqualValues(t, 2, sources.Load(), "each request carried its view's own source")
}

// TestRequiredContractListWaitsForAPendingEdit: with the default local ACK an
// edit returns before the watcher patch moves the contract inputs, so a
// required contracts list issued right after it finds an analysis current for
// the pre-edit inputs. It must not answer complete from them: it waits, within
// its deadline, for the edit to report. Out of time it serves them marked
// building, reason source_edit_pending. A pending edit in another repository
// or on another checkout does not hold it.
func TestRequiredContractListWaitsForAPendingEdit(t *testing.T) {
	setup := func(t *testing.T) (*contractConsumerFixture, *mutationReceipt) {
		t.Helper()
		f := newContractConsumerFixture(t)
		f.publish(t, nil, "", "/current")
		installForbiddenContractRuntime(t, f.srv)
		edit := &mutationReceipt{id: "mutation-pending-edit", repo: "repo", path: filepath.Join(f.root, "repo", "handler.go"), done: make(chan struct{})}
		f.srv.mutationReceipts.Store(edit.id, edit)
		other := &mutationReceipt{id: "mutation-other-repo", repo: "elsewhere", done: make(chan struct{})}
		f.srv.mutationReceipts.Store(other.id, other)
		checkout := &mutationReceipt{id: "mutation-checkout", repo: "repo", checkoutScoped: true, checkoutID: "wt", done: make(chan struct{})}
		f.srv.mutationReceipts.Store(checkout.id, checkout)
		return f, edit
	}
	within := func(d time.Duration) requestFreshness {
		return requestFreshness{hasDeadline: true, deadline: time.Now().Add(d)}
	}

	t.Run("deadline", func(t *testing.T) {
		f, _ := setup(t)
		ctx, refusal := prepareConsumerForTest(t.Context(), f, within(150*time.Millisecond), capabilityRequest{})
		require.Nil(t, refusal)
		binding := contractAnalysisFromContext(ctx)
		require.NotNil(t, binding, "the pre-edit analysis is still served")
		t.Cleanup(binding.close)
		status := contractConsumerStatusFromContext(ctx)
		require.False(t, status.fresh, "an edit pending in scope makes the list not fresh")
		require.Equal(t, graphview.StateBuilding, status.state)
		require.Equal(t, "source_edit_pending", status.reason)
		require.Zero(t, f.srv.contractAnalysisWaiters.Load())
	})

	t.Run("edit reports", func(t *testing.T) {
		f, edit := setup(t)
		type answer struct {
			ctx     context.Context
			refusal *mcplib.CallToolResult
		}
		done := make(chan answer, 1)
		go func() {
			ctx, refusal := prepareConsumerForTest(t.Context(), f, within(20*time.Second), capabilityRequest{})
			done <- answer{ctx, refusal}
		}()
		require.Eventually(t, func() bool { return f.srv.contractAnalysisWaiters.Load() == 1 }, 10*time.Second, time.Millisecond,
			"the list waits for the pending edit instead of answering")
		select {
		case <-done:
			t.Fatal("the list answered while the edit was pending")
		default:
		}
		edit.mu.Lock()
		edit.completed = true
		edit.mu.Unlock()
		close(edit.done)
		select {
		case got := <-done:
			require.Nil(t, got.refusal)
			binding := contractAnalysisFromContext(got.ctx)
			require.NotNil(t, binding)
			t.Cleanup(binding.close)
			status := contractConsumerStatusFromContext(got.ctx)
			require.True(t, status.fresh, "the reported edit, another repository's and another checkout's pending edits leave it fresh")
			require.Equal(t, graphview.StateComplete, status.state)
		case <-time.After(10 * time.Second):
			t.Fatal("the list did not answer after the edit reported")
		}
		require.Zero(t, f.srv.contractAnalysisWaiters.Load())
	})
}

// TestContractReadsWaitOnlyForTheirOwnSessionsEdit: freshness after an edit is
// read-your-writes. Session x's pending edit neither holds nor flags session
// y's contract reads, required or optional: y gets the analysis as it stands.
// x's own required read still waits for the edit and then answers fresh.
func TestContractReadsWaitOnlyForTheirOwnSessionsEdit(t *testing.T) {
	f := newContractConsumerFixture(t)
	f.publish(t, nil, "", "/current")
	installForbiddenContractRuntime(t, f.srv)
	edit := &mutationReceipt{id: "mutation-session-x", repo: "repo", session: "x", path: filepath.Join(f.root, "repo", "handler.go"), done: make(chan struct{})}
	f.srv.mutationReceipts.Store(edit.id, edit)
	within := func(d time.Duration) requestFreshness {
		return requestFreshness{hasDeadline: true, deadline: time.Now().Add(d)}
	}

	other := WithSessionID(t.Context(), "y")
	started := time.Now()
	ctx, refusal := prepareConsumerForTest(other, f, within(5*time.Second), capabilityRequest{})
	require.Nil(t, refusal)
	require.Less(t, time.Since(started), 2*time.Second, "another session's pending edit must not hold the read")
	binding := contractAnalysisFromContext(ctx)
	require.NotNil(t, binding)
	t.Cleanup(binding.close)
	status := contractConsumerStatusFromContext(ctx)
	require.True(t, status.fresh, "another session's pending edit leaves a required read fresh")
	require.Equal(t, graphview.StateComplete, status.state)
	require.Zero(t, f.srv.contractAnalysisWaiters.Load())

	optional := prepareOptionalForTest(t, other, f, false)
	t.Cleanup(contractAnalysisFromContext(optional).close)
	require.NotNil(t, f.srv.optionalContractRegistryForContext(optional))
	require.True(t, contractConsumerStatusFromContext(optional).fresh, "another session's pending edit leaves an optional read fresh")

	own := WithSessionID(t.Context(), "x")
	type answer struct {
		ctx     context.Context
		refusal *mcplib.CallToolResult
	}
	done := make(chan answer, 1)
	go func() {
		ctx, refusal := prepareConsumerForTest(own, f, within(20*time.Second), capabilityRequest{})
		done <- answer{ctx, refusal}
	}()
	require.Eventually(t, func() bool { return f.srv.contractAnalysisWaiters.Load() == 1 }, 10*time.Second, time.Millisecond,
		"the editing session's own read waits for its edit")
	edit.mu.Lock()
	edit.completed = true
	edit.mu.Unlock()
	close(edit.done)
	select {
	case got := <-done:
		require.Nil(t, got.refusal)
		binding := contractAnalysisFromContext(got.ctx)
		require.NotNil(t, binding)
		t.Cleanup(binding.close)
		status := contractConsumerStatusFromContext(got.ctx)
		require.True(t, status.fresh)
		require.Equal(t, graphview.StateComplete, status.state)
	case <-time.After(10 * time.Second):
		t.Fatal("the editing session's read did not answer after its edit reported")
	}
}
