package indexer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Source capture owns its checked readers until execute consumes the snapshot.
// The fixture's ordinary eager worker helper is deliberately not used here.
func captureContractCoordinatorJob(t *testing.T, f *contractJobFixture, c *ContractAnalysisCoordinator, cache *contractDeltaCache) *contractAnalysisJob {
	t.Helper()
	inputs, err := f.options.Materializer.CaptureContractInputs(t.Context(), nil, "fixture", "")
	require.NoError(t, err)
	snapshot, targets, err := c.options.Capture(t.Context(), nil, inputs, "fixture", "")
	require.NoError(t, err)
	require.Len(t, targets, 1)
	t.Cleanup(snapshot.Release)
	snapshot.Key, snapshot.Work = targets[0].Key, targets[0].Work
	delta, err := newContractDeltaSession(cache, snapshot, f.options.Config)
	require.NoError(t, err)
	id, err := contractAnalysisCohortID(snapshot, f.options.Config)
	require.NoError(t, err)
	return &contractAnalysisJob{id: id, snapshot: snapshot, targets: targets, delta: delta, queuedAt: time.Now()}
}
