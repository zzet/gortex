package indexer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
)

// scheduleAndWait schedules inputs for the actor of repos and waits on the
// promise of the seq it answered.
func scheduleAndWait(t *testing.T, ctx context.Context, c *ContractAnalysisCoordinator, repos []string, repo string, inputs *graphview.SelectedContractInputs) (ContractScheduleResult, ContractActorStatus) {
	t.Helper()
	key := graph.ContractAttachmentKey{RepoPrefix: repo}
	if inputs != nil {
		key.InputVersion, key.InputFingerprint = inputs.State.InputVersion, inputs.State.InputFingerprint
	}
	scheduled, err := c.Schedule(ctx, ContractScheduleRequest{Actor: NewContractActor("", repos), Key: key, Inputs: inputs, Epoch: c.InputEpoch()})
	require.NoError(t, err)
	status, err := c.WaitActor(ctx, scheduled.Actor, scheduled.ArrivalSeq)
	if err != nil {
		t.Fatalf("WaitActor seq=%d: %v; returned status: %+v; current status: %+v", scheduled.ArrivalSeq, err, status, c.Status(scheduled.Actor))
	}
	return scheduled, status
}

// scheduleUntilAttached waits for the attachment of a primary cohort's
// current inputs the way the strict consumer does: it captures the inputs,
// schedules them and waits on the actor's promise, capturing again only once
// the promise resolved. It returns the inputs whose attachment opened.
func scheduleUntilAttached(t *testing.T, ctx context.Context, c *ContractAnalysisCoordinator, m *graphview.Materializer, repos []string, repo string) *graphview.SelectedContractInputs {
	t.Helper()
	actor := NewContractActor("", repos)
	for {
		require.NoError(t, ctx.Err(), "the attachment never opened")
		epoch := c.InputEpoch()
		inputs, err := NewContractPrimaryInputCapture(m)(ctx, repos, repo)
		key := graph.ContractAttachmentKey{RepoPrefix: repo}
		if err != nil {
			require.Equal(t, graphview.CodeRequiredCapabilityIncomplete, graphview.CodeOf(err), "%v", err)
			inputs = nil
		} else {
			analysis, err := m.OpenContractAnalysisForInputs(ctx, nil, inputs)
			if err == nil {
				analysis.Close()
				return inputs
			}
			if errors.Is(err, graph.ErrContractProjectionStale) {
				require.NoError(t, waitInputsFor(ctx, c, epoch, time.Second))
				continue
			}
			require.Equal(t, graphview.CodeRequiredCapabilityIncomplete, graphview.CodeOf(err), "%v", err)
			key.InputVersion, key.InputFingerprint = inputs.State.InputVersion, inputs.State.InputFingerprint
		}
		scheduled, err := c.Schedule(ctx, ContractScheduleRequest{Actor: actor, Key: key, Inputs: inputs, Epoch: epoch})
		require.NoError(t, err)
		status, err := c.WaitActor(ctx, actor, scheduled.ArrivalSeq)
		require.NoError(t, err)
		switch status.Result {
		case ContractActorFailed, ContractActorPanic, ContractActorStalled:
			t.Fatalf("the actor's job ended %s", status.Result)
		case ContractActorInputsStale:
			require.NoError(t, waitInputsFor(ctx, c, epoch, time.Second))
		}
	}
}

// waitInputsFor waits for the input epoch to pass since, at most limit.
func waitInputsFor(ctx context.Context, c *ContractAnalysisCoordinator, since uint64, limit time.Duration) error {
	wait, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if err := c.WaitInputs(wait, since); err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}
