package indexer

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

type preemptOnceCommittedProvider struct{ calls int }

func (p *preemptOnceCommittedProvider) Name() string             { return "preempt-once-go" }
func (p *preemptOnceCommittedProvider) Languages() []string      { return []string{"go"} }
func (p *preemptOnceCommittedProvider) Available() bool          { return true }
func (p *preemptOnceCommittedProvider) Close() error             { return nil }
func (p *preemptOnceCommittedProvider) ReadsCommittedTree() bool { return true }
func (p *preemptOnceCommittedProvider) Enrich(graph.Store, string) (*semantic.EnrichResult, error) {
	return nil, fmt.Errorf("unexpected legacy pass")
}
func (p *preemptOnceCommittedProvider) EnrichFile(graph.Store, string, string) (*semantic.EnrichResult, error) {
	return nil, nil
}
func (p *preemptOnceCommittedProvider) EnrichRepoContext(ctx context.Context, g graph.Store, _, _ string, _ semantic.EnrichDeadlinePolicy) (*semantic.EnrichResult, error) {
	p.calls++
	if p.calls == 1 {
		scope, ok := semantic.CheckoutCompilerScopeFrom(ctx)
		if !ok || scope.Preempt == nil {
			return nil, fmt.Errorf("missing preempt scope")
		}
		// Leave one result in the private projection before an edit takes the slot.
		writer, ok := g.(graph.SemanticBindingTypeWriter)
		if !ok {
			return nil, fmt.Errorf("missing binding writer")
		}
		if err := writer.ReplaceSemanticBindingTypes(builderRepoPrefix, []graph.SemanticBindingType{{Site: admissionBindingSite(), TypeName: "Second"}}); err != nil {
			return nil, err
		}
		scope.Preempt()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &semantic.EnrichResult{Provider: p.Name(), Language: "go"}, nil
}

func TestCommittedTypecheckPreemptionKeepsPartialBindingsWithoutRetry(t *testing.T) {
	b, req := committedAdmissionFixture(t, 12, false)
	build := func(layer string) BuildReport {
		provider := &preemptOnceCommittedProvider{}
		manager := semantic.NewManager(semantic.Config{Enabled: true, Providers: []semantic.ProviderConfig{{Name: provider.Name(), Languages: provider.Languages(), Priority: 1, Enabled: true}}}, zap.NewNop())
		defer manager.Close()
		manager.RegisterProvider(provider)
		b.Semantic = manager
		r := buildAdmissionLayer(t, b, req, layer)
		require.Equal(t, 1, provider.calls)
		require.True(t, r.CommittedTypecheck.Preempted)
		require.False(t, r.CommittedTypecheck.Starved)
		site := admissionBindingSite()
		rows, err := builderComposed(t, b.Store, r.GenerationID).(graph.SemanticBindingTypeReader).SemanticBindingTypes([]graph.SemanticBindingSite{site})
		require.NoError(t, err)
		require.Equal(t, "Second", rows[site], "a preempted compiler may already have written bindings")
		return r
	}
	shadow := build("preempted-shadow")
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	direct := build("preempted-direct")
	checkIncompleteAdmission(t, b, shadow, direct, semantic.ErrCommittedPassPreempted.Error())
}

func TestCommittedTypecheckDisabledIsNotStarvation(t *testing.T) {
	b, req := committedAdmissionFixture(t, 4, true)
	release := holdCommittedSlots(t, b)
	denied := buildAdmissionLayer(t, b, req, "no-slot")
	release()
	require.True(t, denied.CommittedTypecheck.Starved)
	require.False(t, denied.CommittedTypecheck.Disabled)

	b.Semantic = semantic.NewManager(semantic.Config{Enabled: false}, zap.NewNop())
	defer b.Semantic.Close()
	shadow := buildAdmissionLayer(t, b, req, "disabled-shadow")
	require.True(t, shadow.CommittedTypecheck.Disabled)
	require.False(t, shadow.CommittedTypecheck.Starved)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	direct := buildAdmissionLayer(t, b, req, "disabled-direct")
	checkIncompleteAdmission(t, b, shadow, direct, "switched off")
}
