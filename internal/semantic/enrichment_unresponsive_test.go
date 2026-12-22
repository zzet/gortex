package semantic

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
)

// A pass whose language server answered no request completes without error
// but produced nothing. It must be logged as a warning, carry the flag into
// its status, and persist no completion marker: a marker would make a
// restart at the same sha skip the pass even after the server is fixed.
func TestEnrichAll_UnresponsivePassWarnsAndWritesNoMarker(t *testing.T) {
	cfg := Config{
		Enabled: true,
		Providers: []ProviderConfig{
			{Name: "test-py", Languages: []string{"python"}, Priority: 1, Enabled: true},
		},
	}
	core, logs := observer.New(zapcore.InfoLevel)
	mgr := NewManager(cfg, zap.New(core))
	const reason = "language server answered none of the 2 requests sent for this workspace (every one timed out or failed)"
	mgr.RegisterProvider(&mockProvider{
		name:      "test-py",
		languages: []string{"python"},
		available: true,
		enrichFunc: func(g graph.Store, root string) (*EnrichResult, error) {
			return &EnrichResult{
				Provider: "test-py", Language: "python",
				Degraded: true, Unresponsive: true, DegradedReason: reason,
			}, nil
		},
	})
	g := newMarkerStore(t)

	opts := EnrichOptions{RepoState: map[string]RepoEnrichState{
		markerRepo: {SHA: "sha-xyz"},
	}}
	_, partial, err := mgr.EnrichAll(g, markerRoots(t), opts)
	require.NoError(t, err)
	assert.True(t, partial[markerRepo],
		"an unresponsive pass leaves the repo incomplete, so no whole-repo marker skips the next pass")

	_, found, err := g.GetEnrichmentState(markerRepo, "test-py")
	require.NoError(t, err)
	assert.False(t, found, "an unresponsive pass must NOT persist a completion marker")

	done := logs.FilterMessage("semantic enrichment complete").All()
	require.Len(t, done, 1)
	assert.Equal(t, zapcore.WarnLevel, done[0].Level, "an unresponsive pass must be logged as a warning")
	assert.Equal(t, reason, done[0].ContextMap()["degraded_reason"])

	var st *EnrichmentStatus
	for _, s := range mgr.EnrichmentStatuses() {
		if s.Provider == "test-py" {
			st = &s
		}
	}
	require.NotNil(t, st)
	assert.True(t, st.Degraded)
	assert.True(t, st.Unresponsive, "the status must carry the unresponsive flag to index_health")
	assert.Equal(t, reason, st.DegradedReason)
}

// A clean pass keeps its info-level completion line and completes the repo.
func TestEnrichAll_CleanPassLogsInfo(t *testing.T) {
	cfg := Config{
		Enabled: true,
		Providers: []ProviderConfig{
			{Name: "test-py", Languages: []string{"python"}, Priority: 1, Enabled: true},
		},
	}
	core, logs := observer.New(zapcore.InfoLevel)
	mgr := NewManager(cfg, zap.New(core))
	mgr.RegisterProvider(&mockProvider{
		name:      "test-py",
		languages: []string{"python"},
		available: true,
		enrichFunc: func(g graph.Store, root string) (*EnrichResult, error) {
			return &EnrichResult{Provider: "test-py", Language: "python", EdgesConfirmed: 3}, nil
		},
	})
	_, partial, err := mgr.EnrichAll(newMarkerStore(t), markerRoots(t), EnrichOptions{})
	require.NoError(t, err)
	assert.False(t, partial[markerRepo])

	done := logs.FilterMessage("semantic enrichment complete").All()
	require.Len(t, done, 1)
	assert.Equal(t, zapcore.InfoLevel, done[0].Level)
}
