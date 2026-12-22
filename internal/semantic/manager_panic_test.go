package semantic

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// panickingContextProvider models a provider whose in-process work panics,
// as a malformed SCIP index used to do inside the decoder.
type panickingContextProvider struct {
	*mockProvider
}

func (p *panickingContextProvider) EnrichRepoContext(ctx context.Context, _ graph.Store, _, _ string, _ EnrichDeadlinePolicy) (*EnrichResult, error) {
	panic("slice bounds out of range")
}

// TestRunEnrichOneRecoversProviderPanic: a panic in the provider goroutine
// must become this pass's error status, not a daemon crash, and the manager
// must still return instead of waiting forever on a result that never comes.
func TestRunEnrichOneRecoversProviderPanic(t *testing.T) {
	mgr := NewManager(Config{Enabled: true}, zap.NewNop())
	p := &panickingContextProvider{mockProvider: &mockProvider{
		name: "scip-like", languages: []string{"go"}, available: true,
	}}

	partial := map[string]bool{}
	results := mgr.runEnrichOne(graph.New(), "repo", "/tmp/repo", "go", p, 10, RepoEnrichState{}, nil, nil, partial)

	assert.Empty(t, results)
	assert.True(t, partial["repo"], "the failed pass must be reported as partial")

	statuses := mgr.EnrichmentStatuses()
	require.Len(t, statuses, 1)
	assert.Equal(t, EnrichStateFailed, statuses[0].State)
	assert.Contains(t, statuses[0].Detail, "panicked")
}
