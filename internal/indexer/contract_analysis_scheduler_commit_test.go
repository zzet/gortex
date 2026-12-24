//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// TestContractSchedulerAsksForACommitAgain: a view of a commit shares the
// actor of the main checkout, and its first job takes the view. A second try
// has none left, so the caller is told to ask again with a new one, instead of
// waiting for the next save of the main checkout.
func TestContractSchedulerAsksForACommitAgain(t *testing.T) {
	p := newSchedulerProbe(t, func(options *ContractAnalysisCoordinatorOptions) {
		options.Inputs = func(_ context.Context, repos []string, _ string) (*graphview.SelectedContractInputs, error) {
			return schedulerInputs(repos, "main"), nil
		}
	})
	p.c.options.Capture = func(ctx context.Context, source *ContractCaptureSource, inputs *graphview.SelectedContractInputs, repo, checkout string) (ContractFollowupSnapshot, []ContractFollowupTarget, error) {
		if source == nil && inputs.State.InputFingerprint == "commit" {
			return ContractFollowupSnapshot{}, nil, graph.ErrContractProjectionStale
		}
		return p.capture(ctx, source, inputs, repo, checkout)
	}
	p.outcome = func(label string, n int) string {
		if label == "r/@commit" && n == 1 {
			return viewmetrics.ContractJobSupersededReadUnsettled
		}
		return viewmetrics.ContractJobPublished
	}
	var released atomic.Int64
	ask := func() ContractScheduleResult {
		result, err := p.c.Schedule(t.Context(), ContractScheduleRequest{Actor: NewContractActor("", []string{"r"}), Key: graph.ContractAttachmentKey{RepoPrefix: "r"},
			Inputs: schedulerInputs([]string{"r"}, "commit"), Source: &ContractCaptureSource{onRelease: func() { released.Add(1) }}})
		require.NoError(t, err)
		return result
	}
	first := ask()
	require.Equal(t, ContractActorInputsStale, p.wait(first).Result)
	second := ask()
	require.Equal(t, ContractActorPublished, p.wait(second).Result)
	require.Equal(t, []string{"r/@commit", "r/@commit"}, p.started())
	require.EqualValues(t, 2, released.Load())
	main := p.schedule("", []string{"r"}, "r", "main")
	require.Equal(t, ContractActorPublished, p.wait(main).Result, "the main checkout's question needs no view")
}
