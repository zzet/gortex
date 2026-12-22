package mcp

import (
	"context"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

func capturedConsumerProof(t *testing.T, f *contractConsumerFixture, seq uint64) *indexer.ContractPublishedCohort {
	t.Helper()
	var captures []*graphview.SelectedContractInputs
	for _, repo := range []string{"b", "repo"} {
		input, err := f.srv.materializer.CaptureContractInputs(t.Context(), nil, repo, "")
		require.NoError(t, err)
		captures = append(captures, input)
	}
	proof := &indexer.ContractPublishedCohort{Seq: seq}
	for _, input := range captures {
		proof.Witnesses = append(proof.Witnesses, input.Witnesses...)
	}
	for _, repo := range []string{"b", "repo"} {
		input, err := graphview.ComposeSelectedContractInputs(repo, "", captures...)
		require.NoError(t, err)
		key := graph.ContractAttachmentKey{RepoPrefix: repo, InputVersion: input.State.InputVersion, InputFingerprint: input.State.InputFingerprint}
		header, err := f.store.GetContractAttachmentContext(t.Context(), key)
		require.NoError(t, err)
		require.NotNil(t, header)
		proof.ExpectedTargets = append(proof.ExpectedTargets, key)
		proof.Targets = append(proof.Targets, indexer.ContractPublishedTarget{Key: key, PayloadGeneration: header.PayloadGeneration})
	}
	return proof
}

func moveConsumerInput(t *testing.T, f *contractConsumerFixture, fingerprint string) {
	t.Helper()
	old := f.states["repo"]
	next := old
	next.InputFingerprint = fingerprint
	require.NoError(t, f.store.BeginContractInputMutationContext(t.Context(), &old, next, nil))
	require.NoError(t, f.store.AcceptContractInputMutationContext(t.Context(), next))
	f.states["repo"] = next
}

func prepareConsumerForTest(ctx context.Context, f *contractConsumerFixture, freshness requestFreshness, want capabilityRequest) (context.Context, *mcplib.CallToolResult) {
	req := mcplib.CallToolRequest{}
	req.Params.Name = "contracts"
	req.Params.Arguments = map[string]any{"action": "list"}
	return f.srv.prepareContractConsumer(ctx, req, freshness, want)
}
