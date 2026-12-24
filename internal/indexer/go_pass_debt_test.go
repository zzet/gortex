//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/tstypes"
)

// scriptedGoProvider holds the Go language slot, as go-types does, and ends
// its passes with the scripted errors in order; a nil entry, and every pass
// after the script, finishes.
type scriptedGoProvider struct {
	*checkoutEnrichSpy
	script      []error
	unavailable bool
}

func (*scriptedGoProvider) Name() string      { return "scripted-go" }
func (p *scriptedGoProvider) Available() bool { return !p.unavailable }

func (p *scriptedGoProvider) EnrichRepoContext(_ context.Context, g graph.Store, _, root string, _ semantic.EnrichDeadlinePolicy) (*semantic.EnrichResult, error) {
	pass := len(p.enriched())
	result, err := p.Enrich(g, root)
	if pass < len(p.script) && p.script[pass] != nil {
		return nil, p.script[pass]
	}
	return result, err
}

// goPassManager serves Go with the tree-sitter provider the daemon always
// registers, next to provider when one is given.
func goPassManager(t *testing.T, config semantic.Config, provider semantic.Provider) *semantic.Manager {
	t.Helper()
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	config.Enabled = true
	mgr := semantic.NewManager(config, zap.NewNop())
	t.Cleanup(func() { _ = mgr.Close() })
	if provider != nil {
		mgr.RegisterProvider(provider)
	}
	mgr.RegisterProvider(tstypes.NewProvider(tstypes.GoSpec(), zap.NewNop()))
	return mgr
}

func semanticRow(t *testing.T, store *store_sqlite.Store, generation int64) store_sqlite.ProducerCompleteness {
	t.Helper()
	rows, err := store.AtGeneration(generation).ProducerStates()
	require.NoError(t, err)
	for _, row := range rows {
		if row.Producer == string(graphview.CapSemantic) {
			return row
		}
	}
	t.Fatalf("generation %d declares no graph.semantic row", generation)
	return store_sqlite.ProducerCompleteness{}
}

func semanticOwed(t *testing.T, c *CheckoutCoordinator) []string {
	t.Helper()
	pending, err := c.SemanticPending(t.Context())
	require.NoError(t, err)
	return pending.Paths
}

// With the default settings (edits enrich in their own build), a Go type
// checker that runs out of time leaves the edit without its types. The
// tree-sitter Go provider still reports Go as covered (beside a toolchain its
// pass is empty), which must not stand for the types: the layer owes the pass,
// the checkout's follow-up pays it without another edit, and later edits
// enrich in their own build again.
func TestATimedOutGoPassIsOwedAndRepairedByAFollowup(t *testing.T) {
	t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "")
	f := newCoordinatorFixture(t)
	provider := &scriptedGoProvider{checkoutEnrichSpy: &checkoutEnrichSpy{}, script: []error{context.DeadlineExceeded}}
	builder := builderNewBuilder(f.store)
	builder.Semantic = goPassManager(t, semantic.Config{}, provider)
	cycles := make(chan CheckoutCycle, 1)
	c := f.coordinator(t, CheckoutCoordinatorConfig{Builder: builder, Debounce: time.Hour, debounceDemand: true,
		cycleDone: func(out CheckoutCycle) { cycles <- out }})
	c.followup.quiet = -1

	enrichableWorktree(t, f.worktree, "timed-out")
	c.cycle(t.Context())
	out := <-cycles
	require.NoError(t, out.Err)
	require.True(t, out.DirtyBuilt)
	_, ran, err := f.store.AtGeneration(out.DirtyGenerationID).GetEnrichmentState(builderRepoPrefix, "go-ast-types@"+f.checkoutID)
	require.NoError(t, err)
	require.True(t, ran, "the tree-sitter Go provider finished on the published generation")
	row := semanticRow(t, f.store, out.DirtyGenerationID)
	require.Equal(t, store_sqlite.ProducerStateIncomplete, row.State)
	require.Equal(t, graphview.ReasonDeferredToFollowup, row.Reason)

	c.waitEnrichmentFollowups()
	require.Equal(t, 1, c.EnrichmentFollowupStats().Landed, "the timed-out pass scheduled its own follow-up")
	require.Len(t, provider.enriched(), 2)
	require.Empty(t, semanticOwed(t, c))
	repaired := f.route().DirtyGenerationID
	require.NotEqual(t, out.DirtyGenerationID, repaired)
	require.Equal(t, store_sqlite.ProducerStateComplete, semanticRow(t, f.store, repaired).State)
	view := chainMaterialize(t, f)
	defer view.Close()
	require.Equal(t, graphview.StateComplete, view.Completeness.State(graphview.CapSemantic))
	require.False(t, c.defersEnrichment(), "a paid debt ends the deferral")
}

// goPassCoordinator is an inert coordinator over goPassManager: the tests run
// its cycles and follow-ups themselves.
func goPassCoordinator(t *testing.T, config semantic.Config, provider semantic.Provider) (*coordinatorFixture, *CheckoutCoordinator, *semantic.Manager) {
	t.Helper()
	t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "")
	f := newCoordinatorFixture(t)
	mgr := goPassManager(t, config, provider)
	c := f.enrichingCoordinator(t, mgr)
	c.followup.quiet = -1
	coordinatorReconcile(t, c)
	return f, c, mgr
}

// Without an available eager Go provider the tree-sitter provider is all the
// daemon has for Go, so its pass leaves graph.semantic complete and nothing
// owed, both in the edit's own build and in a follow-up.
func TestNoGoPassIsOwedWithoutAnEagerGoProvider(t *testing.T) {
	for _, tc := range []struct {
		name     string
		config   semantic.Config
		provider semantic.Provider
	}{
		{name: "only the tree-sitter provider"},
		{name: "no toolchain", provider: &scriptedGoProvider{checkoutEnrichSpy: &checkoutEnrichSpy{}, unavailable: true}},
		{name: "turned off", provider: &scriptedGoProvider{checkoutEnrichSpy: &checkoutEnrichSpy{}},
			config: semantic.Config{Providers: []semantic.ProviderConfig{{Name: "scripted-go", Languages: []string{"go"}, Enabled: false}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c, _ := goPassCoordinator(t, tc.config, tc.provider)
			enrichableWorktree(t, f.worktree, "inline")
			out := coordinatorReconcile(t, c)
			require.Equal(t, store_sqlite.ProducerStateComplete, semanticRow(t, f.store, out.DirtyGenerationID).State)
			require.Empty(t, semanticOwed(t, c))
			require.False(t, c.defersEnrichment())

			t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "on")
			enrichableWorktree(t, f.worktree, "deferred")
			coordinatorReconcile(t, c)
			require.NotEmpty(t, semanticOwed(t, c))
			require.Equal(t, followupLanded, c.runEnrichmentFollowup(t.Context()))
			require.Equal(t, store_sqlite.ProducerStateComplete, semanticRow(t, f.store, f.route().DirtyGenerationID).State)
			require.Empty(t, semanticOwed(t, c))
		})
	}
}

// A Go pass that fails on its own is recorded as failed and owes nothing: no
// follow-up is asked for, and the next edit enriches in its own build.
func TestAFailedGoPassIsNotOwed(t *testing.T) {
	provider := &scriptedGoProvider{checkoutEnrichSpy: &checkoutEnrichSpy{}, script: []error{errors.New("go.mod: unknown directive")}}
	f, c, _ := goPassCoordinator(t, semantic.Config{}, provider)
	enrichableWorktree(t, f.worktree, "failed")
	out := coordinatorReconcile(t, c)
	row := semanticRow(t, f.store, out.DirtyGenerationID)
	require.Equal(t, store_sqlite.ProducerStateIncomplete, row.State)
	require.Equal(t, graphview.ReasonGoTypecheckFailed, row.Reason)
	require.Empty(t, semanticOwed(t, c))
	require.False(t, c.defersEnrichment())

	enrichableWorktree(t, f.worktree, "fixed")
	out = coordinatorReconcile(t, c)
	require.Len(t, provider.enriched(), 2)
	require.Equal(t, store_sqlite.ProducerStateComplete, semanticRow(t, f.store, out.DirtyGenerationID).State)
	view := chainMaterialize(t, f)
	defer view.Close()
	require.Equal(t, graphview.StateComplete, view.Completeness.State(graphview.CapSemantic), "the next edit type-checked the failed layer's file")
}

// A follow-up whose own Go pass cannot finish ends the debt, or every later
// edit would defer its enrichment behind follow-ups that never pay. One that
// was only canceled leaves the debt for the next follow-up.
func TestAFollowupsUnfinishedGoPass(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second error
		owed   bool
	}{
		{name: "timed out again", second: context.DeadlineExceeded},
		{name: "failed", second: errors.New("go.mod: unknown directive")},
		{name: "canceled", second: context.Canceled, owed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &scriptedGoProvider{checkoutEnrichSpy: &checkoutEnrichSpy{}, script: []error{context.DeadlineExceeded, tc.second}}
			f, c, _ := goPassCoordinator(t, semantic.Config{}, provider)
			enrichableWorktree(t, f.worktree, "timed-out")
			coordinatorReconcile(t, c)
			owed := semanticOwed(t, c)
			require.Contains(t, owed, builderRepoPrefix+"/island.go")
			require.True(t, c.defersEnrichment())

			require.Equal(t, followupLanded, c.runEnrichmentFollowup(t.Context()))
			row := semanticRow(t, f.store, f.route().DirtyGenerationID)
			require.Equal(t, store_sqlite.ProducerStateIncomplete, row.State)
			require.Equal(t, tc.owed, c.defersEnrichment())
			if !tc.owed {
				require.Equal(t, graphview.ReasonGoTypecheckFailed, row.Reason)
				require.Empty(t, semanticOwed(t, c))
				require.Equal(t, followupNotNeeded, c.runEnrichmentFollowup(t.Context()))
				return
			}
			require.Equal(t, graphview.ReasonDeferredToFollowup, row.Reason)
			require.Equal(t, owed, semanticOwed(t, c))
			require.Equal(t, followupLanded, c.runEnrichmentFollowup(t.Context()))
			require.Empty(t, semanticOwed(t, c))
			require.False(t, c.defersEnrichment())
		})
	}
}

// A follow-up the workspace cap refused ran no Go pass, so the debt stands
// until one is admitted. It adds a generation to the chain only when it paid
// something else: the clone rows of a changed function body.
func TestARefusedFollowupPaysNothing(t *testing.T) {
	const changedBody = `package fixture

func Island() {
	total, seen := 0, map[int]bool{}
	for i := 0; i < 40; i++ {
		if i%3 == 0 && !seen[i] {
			seen[i] = true
			total += i * 7
		} else if total > 100 {
			total -= i + 5
		}
	}
	for k := range seen {
		total ^= k
	}
	println(total, len(seen))
}
`
	for _, tc := range []struct {
		name, source string
		clones       bool
		refused      EnrichmentFollowupOutcome
	}{
		{name: "only the Go pass is owed", source: "package fixture\n\ntype Harbor struct{}\n\nfunc Island() {\n}\n", refused: followupRefused},
		{name: "clone rows are owed too", source: changedBody, clones: true, refused: followupLanded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &scriptedGoProvider{checkoutEnrichSpy: &checkoutEnrichSpy{}, script: []error{context.DeadlineExceeded}}
			f, c, mgr := goPassCoordinator(t, semantic.Config{CheckoutLSPMaxWorkspaces: 1}, provider)
			worktreeWrite(t, f.worktree, "island.go", tc.source)
			out := coordinatorReconcile(t, c)
			owed := semanticOwed(t, c)
			require.NotEmpty(t, owed)
			debt, _, err := c.PendingDerived(t.Context())
			require.NoError(t, err)
			require.Equal(t, tc.clones, len(debt[graphview.CapSimilarity].Paths) > 0)

			release, ok := mgr.CheckoutWorkspaces().Acquire("go", filepath.Join(f.primary, "..", "elsewhere"))
			require.True(t, ok)
			require.Equal(t, tc.refused, c.runEnrichmentFollowup(t.Context()))
			require.Len(t, provider.enriched(), 1)
			require.Equal(t, owed, semanticOwed(t, c))
			require.True(t, c.defersEnrichment())
			require.Equal(t, tc.clones, f.route().DirtyGenerationID != out.DirtyGenerationID)

			// Nothing but the Go pass is owed now.
			top := f.route().DirtyGenerationID
			require.Equal(t, followupRefused, c.runEnrichmentFollowup(t.Context()))
			require.Equal(t, top, f.route().DirtyGenerationID)

			release()
			require.Equal(t, followupLanded, c.runEnrichmentFollowup(t.Context()))
			require.Len(t, provider.enriched(), 2)
			require.Empty(t, semanticOwed(t, c))
			require.False(t, c.defersEnrichment())
		})
	}
}

// The graph.semantic row of a working-tree build, for every end of its Go
// pass. Ran always lists Go: the supplemental provider finished.
func TestSemanticProducerRowFollowsTheGoPass(t *testing.T) {
	b := &SparseGenerationBuilder{Semantic: semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())}
	t.Cleanup(func() { _ = b.Semantic.Close() })
	const complete = ""
	for _, tc := range []struct {
		pass             semantic.GoPassState
		inline, followup string
	}{
		{semantic.GoPassNotRequired, complete, complete},
		{semantic.GoPassFinished, complete, complete},
		{semantic.GoPassCanceled, graphview.ReasonDeferredToFollowup, graphview.ReasonDeferredToFollowup},
		{semantic.GoPassTimedOut, graphview.ReasonDeferredToFollowup, graphview.ReasonGoTypecheckFailed},
		{semantic.GoPassRefused, "the workspace cap refused the Go type checker's pass", graphview.ReasonDeferredToFollowup},
		{semantic.GoPassFailed, graphview.ReasonGoTypecheckFailed, graphview.ReasonGoTypecheckFailed},
	} {
		for followup, want := range map[bool]string{false: tc.inline, true: tc.followup} {
			row, declared := b.semanticProducerRow(
				BuildRequest{Identity: GenerationIdentity{OwnerKind: checkoutLayerOwnerKind}, followup: followup},
				&BuildReport{Enrichment: EnrichmentOutcome{Requested: true, Ran: []string{"go"}, GoPass: tc.pass}})
			require.True(t, declared)
			state := store_sqlite.ProducerStateIncomplete
			if want == complete {
				state = store_sqlite.ProducerStateComplete
			}
			require.Equal(t, state, row.State, "%q, follow-up %v", tc.pass, followup)
			require.Equal(t, want, row.Reason, "%q, follow-up %v", tc.pass, followup)
		}
	}
}

// A failed Go pass ends what was owed for the paths it covers and adds
// nothing; any other lasting reason leaves the debt as it was.
func TestAFailedGoPassEndsTheDebtBelowIt(t *testing.T) {
	layer := func(g int64, reason string, paths ...string) derivedDebtLayer {
		return derivedDebtLayer{generation: g, createdAt: time.Unix(g, 0), covered: paths, rows: map[string]store_sqlite.ProducerCompleteness{
			string(graphview.CapSemantic): {Producer: string(graphview.CapSemantic), State: store_sqlite.ProducerStateIncomplete, Reason: reason},
		}}
	}
	debt := derivedDebt([]derivedDebtLayer{
		layer(1, graphview.ReasonDeferredToFollowup, "r/a.go", "r/b.go", "r/c.go"),
		layer(2, graphview.ReasonGoTypecheckFailed, "r/a.go", "r/d.go"),
		layer(3, "the build ran no type checker's stage", "r/b.go"),
	})
	require.Equal(t, []string{"r/b.go", "r/c.go"}, debt[graphview.CapSemantic].Paths)
}
