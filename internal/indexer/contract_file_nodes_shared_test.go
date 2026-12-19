package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

type contractFileNodesCore struct {
	graph.Reader
	calls int
	guard *contractReadGuard
	t     *testing.T
	err   error
}

func (r *contractFileNodesCore) Unwrap() graph.Reader { return r.Reader }
func (r *contractFileNodesCore) SemanticBindingTypes(sites []graph.SemanticBindingSite) (map[graph.SemanticBindingSite]string, error) {
	if reader, ok := r.Reader.(graph.SemanticBindingTypeReader); ok {
		return reader.SemanticBindingTypes(sites)
	}
	return nil, nil
}
func (r *contractFileNodesCore) LayerContractFileNodesContext(ctx context.Context, repo string, paths []string) (map[string][]*graph.Node, error) {
	r.calls++
	require.True(r.t, r.guard.recorded(), "selected node reads stay inside their ledger bracket")
	rows, err := graph.ContractFileNodesContext(ctx, r.Reader, repo, paths)
	if r.err != nil {
		return rows, r.err
	}
	return rows, err
}

func fileNodesEvidence(t *testing.T, nodes []*graph.Node, edges []*graph.Edge) (*contractFollowupEvidence, *contractFileNodesCore, *int) {
	t.Helper()
	core := graph.New()
	core.AddBatch(nodes, edges)
	guard := &contractReadGuard{open: true}
	counted := &contractFileNodesCore{Reader: core, guard: guard, t: t}
	scratch := newFTSStore(t)
	e := &contractFollowupEvidence{Store: scratch, scratch: scratch, core: counted, ctx: t.Context(), guard: guard, ledger: newContractUnitLedger(), files: map[string]ContractFollowupFile{"repo/handler.go": {Path: "repo/handler.go", RepoPrefix: "repo"}}, allowedRepos: map[string]bool{"repo": true}}
	fullCalls := new(int)
	e.readCore = func(context.Context, ContractFollowupFile) (ContractFollowupCoreFile, error) {
		require.True(t, guard.recorded())
		*fullCalls++
		return ContractFollowupCoreFile{Nodes: nodes, Edges: edges}, nil
	}
	return e, counted, fullCalls
}
func fileNodeInputs() []*graph.Node {
	return []*graph.Node{
		{ID: "repo/handler.go", Kind: graph.KindFile, FilePath: "repo/handler.go", RepoPrefix: "repo"},
		{ID: "repo/handler.go::Handler", Name: "Handler", Kind: graph.KindFunction, FilePath: "repo/handler.go", RepoPrefix: "repo", Meta: map[string]any{"signature": "func Handler()", "nested": map[string]any{"value": "core"}}},
	}
}
