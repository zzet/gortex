package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
)

func linkedSchedulerInputs(repos []string, key string) *graphview.SelectedContractInputs {
	inputs := schedulerInputs(repos, key)
	inputs.State.CheckoutID = "wt"
	return inputs
}

func scheduleLinkedProbe(t *testing.T, p *schedulerProbe, key string, source *ContractCaptureSource) ContractScheduleResult {
	t.Helper()
	result, err := p.c.Schedule(t.Context(), ContractScheduleRequest{Actor: NewContractActor("wt", []string{"r"}), Key: graph.ContractAttachmentKey{RepoPrefix: "r", CheckoutID: "wt"}, Inputs: linkedSchedulerInputs([]string{"r"}, key), Source: source})
	require.NoError(t, err)
	return result
}
