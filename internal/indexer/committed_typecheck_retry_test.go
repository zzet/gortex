//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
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
		scope.Preempt()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &semantic.EnrichResult{Provider: p.Name(), Language: "go"}, nil
}
func TestCommittedTypecheckRetryClearsEarlierOutcome(t *testing.T) {
	builderIsolateGit(t)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "10000")
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	repo := builderTempDir(t, "retry-review")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, map[string]string{"go.mod": "module example.com/retryreview\n\ngo 1.22\n", "core.go": "package fixture\nfunc Pivot() int { return 1 }\n"})
	builderGit(t, repo, "add", "-A")
	builderGit(t, repo, "commit", "-m", "base")
	base := builderGit(t, repo, "rev-parse", "HEAD^{tree}")
	store := builderOpenStore(t, "retry-review")
	builderIndex(t, store, repo)
	builderWriteFile(t, repo, "core.go", "package fixture\nfunc Pivot() int { return 2 }\n")
	builderGit(t, repo, "add", "-A")
	builderGit(t, repo, "commit", "-m", "target")
	target := builderGit(t, repo, "rev-parse", "HEAD^{tree}")
	provider := &preemptOnceCommittedProvider{}
	manager := semantic.NewManager(semantic.Config{Enabled: true, Providers: []semantic.ProviderConfig{{Name: provider.Name(), Languages: []string{"go"}, Priority: 1, Enabled: true}}}, zap.NewNop())
	defer manager.Close()
	manager.RegisterProvider(provider)
	b := builderNewBuilder(store)
	b.Semantic = manager
	_, report, e := b.BuildCommitLayer(context.Background(), CommitLayerRequest{Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "graph-fixture", LayerID: "retry-target", CheckoutID: "retry-checkout"}, Base: store, RepoDir: repo, RootPath: repo, BaseTreeOID: base, TargetTreeOID: target, RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix})
	require.NoError(t, e)
	require.Equal(t, 2, provider.calls)
	require.True(t, report.CommittedTypecheck.Ran)
	require.False(t, report.CommittedTypecheck.Preempted)
	require.Empty(t, report.CommittedTypecheck.Reason)
	t.Logf("calls=%d final-outcome=%+v", provider.calls, report.CommittedTypecheck)
}

// Change workspace availability after the shadow has drained, just before
// the builder could run a post-drain compiler pass. A permanently full cap
// alone can't distinguish one refusal from two.
func buildAcrossSlotChange(t *testing.T, b *SparseGenerationBuilder, req CommitLayerRequest, change func()) BuildReport {
	t.Helper()
	record := NewPublicationPhaseRecorder(1, 1).Begin(req.Identity.CheckoutID, "slot-change", "test", time.Now())
	req.checkNeeded = func(context.Context) error {
		for _, mark := range record.Snapshot().Phases {
			if mark.Phase == PublicationExtracted && change != nil {
				change()
				change = nil
			}
		}
		return nil
	}
	req.Identity.LayerID = "slot-change"
	_, report, err := b.BuildCommitLayer(withPhaseRecord(t.Context(), record), req)
	require.NoError(t, err)
	require.Nil(t, change, "the slot must change before post-drain enrichment")
	return report
}

func TestCommittedTypecheckRefusalDoesNotRetryWhenSlotFrees(t *testing.T) {
	b, req := committedAdmissionFixture(t, 4)
	r := buildAcrossSlotChange(t, b, req, holdCommittedSlots(t, b))
	require.True(t, r.ContextHeldInMemory)
	require.True(t, r.CommittedTypecheck.Starved)
	require.False(t, r.CommittedTypecheck.Disabled)
	require.False(t, r.CommittedTypecheck.Ran)
	assertProducerState(t, r, string(graphview.CapSemantic), store_sqlite.ProducerStateIncomplete, "global cap")
}

// Model preemption after an atomic binding write. A subsequent preemption
// happens before any replacement, so the first projection must survive.
type partialCommittedProvider struct{ preemptOnceCommittedProvider }

func (p *partialCommittedProvider) EnrichRepoContext(ctx context.Context, g graph.Store, repo, _ string, _ semantic.EnrichDeadlinePolicy) (*semantic.EnrichResult, error) {
	p.calls++
	scope, ok := semantic.CheckoutCompilerScopeFrom(ctx)
	if !ok || scope.Preempt == nil {
		return nil, fmt.Errorf("missing preempt scope")
	}
	if p.calls == 1 {
		writer := g.(graph.SemanticBindingTypeWriter)
		if err := writer.ReplaceSemanticBindingTypes(repo, []graph.SemanticBindingType{{Site: admissionBindingSite(), TypeName: "Second"}}); err != nil {
			return nil, err
		}
	} else if g.GetNode(repo+"/helper.go::Helper") == nil {
		return nil, fmt.Errorf("retry lost the read-only helper before type checking")
	}
	scope.Preempt()
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestCommittedTypecheckPreemptionKeepsPartialBindings(t *testing.T) {
	b, req := committedAdmissionFixture(t, 4)
	require.Equal(t, "go-types", b.Store.GetNode(builderRepoPrefix + "/caller0.go::Caller0").Meta["semantic_source"])
	for _, tc := range []struct {
		name   string
		calls  int
		reason string
	}{
		{"preempted-again", 2, semantic.ErrCommittedPassPreempted.Error()},
		{"retry-refused", 1, "global cap"},
		{"direct", 1, semantic.ErrCommittedPassPreempted.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &partialCommittedProvider{}
			manager := semantic.NewManager(semantic.Config{Enabled: true, Providers: []semantic.ProviderConfig{{Name: provider.Name(), Languages: provider.Languages(), Priority: 1, Enabled: true}}}, zap.NewNop())
			defer manager.Close()
			manager.RegisterProvider(provider)
			b.Semantic = manager
			var r BuildReport
			switch tc.name {
			case "retry-refused":
				r = buildAcrossSlotChange(t, b, req, func() { t.Cleanup(holdCommittedSlots(t, b)) })
			case "direct":
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
				fallthrough
			default:
				r = buildAdmissionLayer(t, b, req, tc.name)
			}
			require.Equal(t, tc.calls, provider.calls)
			require.False(t, r.ContextHeldInMemory)
			require.Equal(t, tc.name == "retry-refused", r.CommittedTypecheck.Starved)
			require.Equal(t, tc.name != "retry-refused", r.CommittedTypecheck.Preempted)
			assertProducerState(t, r, string(graphview.CapSemantic), store_sqlite.ProducerStateIncomplete, tc.reason)
			view := builderComposed(t, b.Store, r.GenerationID)
			site := admissionBindingSite()
			rows, err := view.(graph.SemanticBindingTypeReader).SemanticBindingTypes([]graph.SemanticBindingSite{site})
			require.NoError(t, err)
			require.Equal(t, "Second", rows[site])
			require.NotEqual(t, "go-types", view.GetNode(builderRepoPrefix + "/caller0.go::Caller0").Meta["semantic_source"], "a refused retry must not restore the old provider's annotations")
			require.Contains(t, r.ContextPaths, builderRepoPrefix+"/helper.go")
			require.Contains(t, builderCallTargets(view, builderRepoPrefix+"/core.go::Changed"), builderRepoPrefix+"/helper.go::Helper")
		})
	}
}

func TestCommittedTypecheckDisabledIsNotStarvation(t *testing.T) {
	b, req := committedAdmissionFixture(t, 4)
	b.Semantic = semantic.NewManager(semantic.Config{Enabled: false}, zap.NewNop())
	defer b.Semantic.Close()
	shadow := buildAdmissionLayer(t, b, req, "disabled-shadow")
	require.True(t, shadow.CommittedTypecheck.Disabled)
	require.False(t, shadow.CommittedTypecheck.Starved)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	direct := buildAdmissionLayer(t, b, req, "disabled-direct")
	checkIncompleteAdmission(t, b, shadow, direct, "switched off")
}
