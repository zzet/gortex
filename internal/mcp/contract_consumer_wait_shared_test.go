package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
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

func (f *contractConsumerFixture) strictList(ctx context.Context, wait time.Duration) (*mcplib.CallToolResult, error) {
	return f.request(ctx, "contracts", map[string]any{"action": "list", "format": "json", "wait_deadline": time.Now().Add(wait).Format(time.RFC3339Nano)}, f.srv.handleContracts)
}
