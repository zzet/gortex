package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

type contractWorkerFixture struct {
	store    *store_sqlite.Store
	registry *parser.Registry
	cfg      config.IndexConfig
	sources  map[string][]byte
	files    []ContractFollowupFile
	inputs   []graph.ContractInputWitness
	work     map[string]graph.ContractWork
	leases   *graphview.LeaseManager
	releases int
}

func newContractWorkerFixture(t *testing.T) *contractWorkerFixture {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "worker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := parser.NewRegistry()
	languages.RegisterAll(registry)
	cfg := config.Default().Index
	f := &contractWorkerFixture{store: store, registry: registry, cfg: cfg, sources: map[string][]byte{
		"repo-a/server.go": []byte(`package server
import "net/http"
type Reply struct { Name string ` + "`json:\"name\"`" + ` }
func register(mux *http.ServeMux) { mux.HandleFunc("GET /v1/items", handle) }
func handle(w http.ResponseWriter, r *http.Request) { response := Reply{Name:"ok"}; WriteJSON(w,200,response) }
func WriteJSON(w http.ResponseWriter, code int, body any) {}
`),
		"repo-b/client.go": []byte(`package client
import "net/http"
func call() { http.Get("http://example.test/v1/items") }
`),
	}, work: make(map[string]graph.ContractWork), leases: graphview.NewLeaseManager()}
	extractor, ok := registry.GetByLanguage("go")
	if !ok {
		t.Fatal("missing go extractor")
	}
	for _, repo := range []string{"repo-a", "repo-b"} {
		path := repo + "/server.go"
		if repo == "repo-b" {
			path = repo + "/client.go"
		}
		idx := New(graph.New(), registry, cfg, zap.NewNop())
		idx.repoPrefix = repo
		idx.workspaceID = "workspace"
		idx.projectID = "project"
		result, err := extractor.Extract(filepath.Base(path), f.sources[path])
		if err != nil {
			t.Fatal(err)
		}
		stripTypeShape(result)
		idx.applyRepoPrefix(result.Nodes, result.Edges)
		for _, node := range result.Nodes {
			node.WorkspaceID = "workspace"
			node.ProjectID = "project"
		}
		if err := store.AddBatchChecked(result.Nodes, result.Edges); err != nil {
			t.Fatal(err)
		}
		if result.Tree != nil {
			result.Tree.Release()
		}
		policy, err := contractFollowupPolicy(idx, "go")
		if err != nil {
			t.Fatal(err)
		}
		f.files = append(f.files, ContractFollowupFile{RepoPrefix: repo, WorkspaceID: "workspace", ProjectID: "project", Path: path, Language: "go", SourceFingerprint: contractInputHash(f.sources[path]), Policy: policy})
		state := graph.ContractInputState{RepoPrefix: repo, InputVersion: "worker-boundary-v1", InputFingerprint: repo + "-accepted"}
		work := graph.ContractWork{Token: repo + "-token", RepoPrefix: repo, FilePath: path, InputVersion: state.InputVersion, InputFingerprint: state.InputFingerprint, State: graph.ContractWorkPending, Scope: graph.ContractWorkScope{Groups: []graph.ContractWorkGroup{{WorkspaceID: "workspace", ProjectID: "project", ContractID: "http::GET::/v1/items"}}}}
		if err := store.BeginContractInputMutationContext(context.Background(), nil, state, []graph.ContractWork{work}); err != nil {
			t.Fatal(err)
		}
		if err := store.AcceptContractInputMutationContext(context.Background(), state); err != nil {
			t.Fatal(err)
		}
		state.Accepted = true
		f.inputs = append(f.inputs, graph.ContractInputWitness{GenerationID: 0, State: state, Found: true})
		f.work[repo] = work
	}
	return f
}
func (f *contractWorkerFixture) request(t *testing.T, repo, layer string) ContractFollowupRequest {
	t.Helper()
	state, err := graph.ComposeContractInputState(repo, "", f.inputs)
	if err != nil {
		t.Fatal(err)
	}
	_, payload, err := f.store.BeginPayloadGeneration(context.Background(), store_sqlite.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: "worker", LayerID: layer, GenerationKind: "contract_analysis", ConfigHash: "worker-config", ExtractorVersions: `{"go":"1"}`, ResolverVersion: "contract-only", CreatedAt: 1})
	if err != nil {
		t.Fatal(err)
	}
	req := ContractFollowupRequest{RebuildReason: ContractFollowupColdBaseline, Payload: payload, Catalog: f.store, Registry: f.registry, Config: f.cfg, Leases: f.leases, Yield: func(ctx context.Context) error { return ctx.Err() }}
	req.Snapshot = ContractFollowupSnapshot{Key: graph.ContractAttachmentKey{RepoPrefix: repo, InputVersion: state.InputVersion, InputFingerprint: state.InputFingerprint}, Core: f.store, Inputs: append([]graph.ContractInputWitness(nil), f.inputs...), Work: []graph.ContractWork{f.work[repo]}, Files: append([]ContractFollowupFile(nil), f.files...), Release: func() { f.releases++ }}
	req.Snapshot.ReadAccepted = func(ctx context.Context, file ContractFollowupFile) (ContractAcceptedSource, error) {
		if err := ctx.Err(); err != nil {
			return ContractAcceptedSource{}, err
		}
		if !f.leases.InUse(payload.ViewGeneration()) {
			return ContractAcceptedSource{}, fmt.Errorf("analysis payload was not independently leased")
		}
		return ContractAcceptedSource{Bytes: append([]byte(nil), f.sources[file.Path]...), SourceFingerprint: file.SourceFingerprint, Policy: file.Policy}, nil
	}
	req.Snapshot.ReadCoreFile = func(ctx context.Context, file ContractFollowupFile) (ContractFollowupCoreFile, error) {
		p, err := f.store.LayerContractFileProjectionContext(ctx, file.RepoPrefix, []string{file.Path})
		if err != nil {
			return ContractFollowupCoreFile{}, err
		}
		nodes := p.FileNodes[file.Path]
		var ids []string
		for _, node := range nodes {
			ids = append(ids, node.ID)
		}
		bySource, truncated, err := f.store.GetOutEdgesByNodeIDsWithMetadataContext(ctx, ids, graph.ContractProjectionRowLimit)
		if err != nil {
			return ContractFollowupCoreFile{}, err
		}
		if truncated {
			return ContractFollowupCoreFile{}, graph.ErrContractProjectionLimit
		}
		var edges []*graph.Edge
		for _, rows := range bySource {
			edges = append(edges, rows...)
		}
		return ContractFollowupCoreFile{Nodes: nodes, Edges: edges}, nil
	}
	return req
}
