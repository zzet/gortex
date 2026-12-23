package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func extractionFileEvidence(t *testing.T, edges []*graph.Edge, meta map[string]any) *contractFollowupEvidence {
	t.Helper()
	scratch := newFTSStore(t)
	guard := &contractReadGuard{open: true}
	e := &contractFollowupEvidence{Store: scratch, scratch: scratch, ctx: t.Context(), ledger: newContractUnitLedger(), guard: guard,
		files: map[string]ContractFollowupFile{"repo/dashboard.go": {Path: "repo/dashboard.go", RepoPrefix: "repo"}}, allowedRepos: map[string]bool{"repo": true}}
	e.readCore = func(context.Context, ContractFollowupFile) (ContractFollowupCoreFile, error) {
		require.True(t, guard.recorded(), "selected file projection stays inside its recorded-read bracket")
		return ContractFollowupCoreFile{Nodes: []*graph.Node{
			{ID: "repo/dashboard.go", Kind: graph.KindFile, FilePath: "repo/dashboard.go", RepoPrefix: "repo"},
			{ID: "repo/dashboard.go::render", Kind: graph.KindFunction, Name: "render", FilePath: "repo/dashboard.go", RepoPrefix: "repo", Meta: meta},
		}, Edges: edges}, nil
	}
	return e
}
