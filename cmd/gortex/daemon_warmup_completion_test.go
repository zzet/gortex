package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/semantic"
)

// warmupResolveFailureStore fails one resolver scan on demand without closing
// the store underneath cleanup, watchers or other background work.
type warmupResolveFailureStore struct {
	*store_sqlite.Store
	failScan    atomic.Bool
	failAlways  atomic.Bool
	resolveErr  error
	forceImpact atomic.Bool
}

func (s *warmupResolveFailureStore) BeginUnresolvedEdgeScan(ctx context.Context) (graph.UnresolvedEdgeScan, error) {
	if s.failScan.Swap(false) || s.failAlways.Load() {
		return graph.UnresolvedEdgeScan{}, s.resolveErr
	}
	return s.Store.BeginUnresolvedEdgeScan(ctx)
}

// BackfillWorkspaceSlugsWithImpact reports a resolution-affecting stamp once
// when asked, which makes warmup select its full cross-repository catch-up.
func (s *warmupResolveFailureStore) BackfillWorkspaceSlugsWithImpact(slugs []graph.WorkspaceSlug) graph.WorkspaceSlugBackfillResult {
	result := s.Store.BackfillWorkspaceSlugsWithImpact(slugs)
	if s.forceImpact.Swap(false) {
		result.Changed++
		result.ResolutionAffected++
	}
	return result
}

// A warmup whose startup resolve failed must not report enrichment complete:
// the daemon stays queryable and publishes warmup_incomplete. The state is not
// permanent: a later successful full catch-up in the same warmup clears it,
// and so does a successful retry of the failed catch-up. Only a failure that
// outlasts every retry stays warmup_incomplete, with relations still pending.
func TestWarmupCompletionAfterResolveFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		// failBeforeReady fails the first resolver scan, before compute-ready.
		failBeforeReady bool
		// failAfterReady fails the next scan after compute-ready fired.
		failAfterReady bool
		// lateStep fails the full cross-repo catch-up forced after this step.
		lateStep string
		// persistent fails every scan from lateStep on, retries included.
		persistent bool
		wantLog    string
		// caughtUp: a later full catch-up in the warmup itself cleared it.
		caughtUp bool
	}{
		{name: "success"},
		{name: "before_ready", failBeforeReady: true, wantLog: "daemon: warmup resolve failed", caughtUp: true},
		{name: "after_ready", failAfterReady: true, wantLog: "daemon: warmup resolve failed", caughtUp: true},
		{name: "global_resolve", lateStep: "workspace_backfill_before_derived", wantLog: "daemon: warmup global resolve incomplete"},
		{name: "post_batch_resolve", lateStep: "workspace_backfill_after_derived", wantLog: "daemon: warmup post-batch resolve incomplete"},
		{name: "persistent", lateStep: "workspace_backfill_after_derived", persistent: true, wantLog: "daemon: warmup post-batch resolve incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			repo := filepath.Join(dir, "repo")
			require.NoError(t, os.Mkdir(repo, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main() { missing() }\n"), 0o644))
			backend, err := store_sqlite.Open(filepath.Join(dir, "store.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, backend.Close()) })
			resolveErr := errors.New("injected resolve failure")
			g := &warmupResolveFailureStore{Store: backend, resolveErr: resolveErr}
			g.failScan.Store(tc.failBeforeReady)
			cm, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
			require.NoError(t, err)
			require.NoError(t, cm.Global().AddRepo(config.RepoEntry{Path: repo}))
			core, logs := observer.New(zap.InfoLevel)
			logger := zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
				if tc.lateStep == "" || entry.Message != "daemon: warmup step start" {
					return nil
				}
				steps := logs.FilterMessage(entry.Message).All()
				if steps[len(steps)-1].ContextMap()["step"] == tc.lateStep {
					g.forceImpact.Store(true)
					g.failScan.Store(true)
					g.failAlways.Store(tc.persistent)
				}
				return nil
			}))
			reg := parser.NewRegistry()
			reg.Register(languages.NewGoExtractor())
			idx := indexer.New(g, reg, config.Default().Index, logger)
			mi := indexer.NewMultiIndexer(g, reg, idx.Search(), cm, logger)
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			srv := gortexmcp.NewServer(query.NewEngine(g), g, idx, nil, logger, nil)
			state := &daemonState{graph: g, indexer: idx, multiIndexer: mi, configManager: cm, mcpServer: srv}
			controller := &realController{graph: g}
			markReady := sync.OnceFunc(func() {
				controller.MarkReady(time.Millisecond)
				g.failScan.Store(tc.failAfterReady)
			})

			mw, warmup := warmupDaemonState(state, logger, markReady)
			if mw != nil {
				t.Cleanup(func() { require.NoError(t, mw.Stop()) })
			}
			require.NotNil(t, warmup)
			if tc.wantLog != "" {
				require.Len(t, logs.FilterMessage(tc.wantLog).All(), 1, "the injected failure must reach the selected resolve pass")
			}
			if tc.caughtUp {
				require.Len(t, logs.FilterMessage("daemon: full catch-up succeeded after an earlier startup resolve failure").All(), 1)
			}
			viewBuilds := indexer.NewViewBuildGate()
			publishWarmupCompletion(context.Background(), state, controller, logger, viewBuilds, warmup, time.Millisecond, time.Second)

			assert.True(t, controller.IsReady(), "the daemon must stay queryable, even when compute-ready was skipped")
			assert.True(t, viewBuilds.IsOpen(), "the warmup tail joined; waiting view builds are released either way")
			assert.Len(t, logs.FilterMessage("daemon: warmup summary").All(), 1)
			phase, ready := srv.ReadinessPhase()
			assert.True(t, ready)
			if tc.wantLog != "" && !tc.caughtUp {
				assert.Equal(t, "warmup_incomplete", phase)
				assert.False(t, controller.IsEnriched(), "a failed resolve must not be reported as enrichment complete")
				assert.Equal(t, false, buildDaemonHealthSnapshot(time.Now(), controller, state, nil)["enriched"])
				assert.Empty(t, logs.FilterMessage("daemon: enrichment complete").All())
				entries := logs.FilterMessage("daemon: warmup incomplete").All()
				require.Len(t, entries, 1)
				assert.Contains(t, entries[0].ContextMap()["error"], resolveErr.Error())
				assert.True(t, mi.RelationsPending(), "a failed resolve must not certify startup relations")
				probe, err := controller.Probe(t.Context())
				require.NoError(t, err)
				assert.Equal(t, warmupIncompleteRetrying, probe.WarmupIncompleteReason)

				retryWarmupCatchup(context.Background(), state, controller, logger, warmup, time.Now(), []time.Duration{0, 0})
				phase, _ = srv.ReadinessPhase()
				probe, err = controller.Probe(t.Context())
				require.NoError(t, err)
				if tc.persistent {
					assert.Equal(t, "warmup_incomplete", phase)
					assert.Len(t, logs.FilterMessage("daemon: warmup catch-up retry failed").All(), 2)
					assert.False(t, controller.IsEnriched())
					assert.True(t, probe.WarmupIncomplete)
					assert.Equal(t, warmupIncompleteExhausted, probe.WarmupIncompleteReason)
					assert.True(t, mi.RelationsPending())
					return
				}
				// A transient failure clears on the first retry.
				assert.Empty(t, logs.FilterMessage("daemon: warmup catch-up retry failed").All())
				assert.Len(t, logs.FilterMessage("daemon: warmup catch-up retry succeeded; enrichment complete").All(), 1)
			} else {
				assert.Empty(t, logs.FilterMessage("daemon: warmup incomplete").All())
				assert.Len(t, logs.FilterMessage("daemon: enrichment complete").All(), 1)
			}
			phase, _ = srv.ReadinessPhase()
			assert.Equal(t, "enrichment_complete", phase)
			assert.True(t, controller.IsEnriched())
			assert.False(t, controller.WarmupIncomplete())
			assert.Equal(t, true, buildDaemonHealthSnapshot(time.Now(), controller, state, nil)["enriched"])
			assert.False(t, mi.RelationsPending(), "a successful catch-up certifies startup relations")
			probe, err := controller.Probe(t.Context())
			require.NoError(t, err)
			assert.Empty(t, probe.WarmupIncompleteReason)
		})
	}
}

// partialEnrichProvider is a semantic provider whose every pass stops partial,
// as one that hit its deadline does.
type partialEnrichProvider struct{ calls atomic.Int64 }

func (*partialEnrichProvider) Name() string        { return "partial" }
func (*partialEnrichProvider) Languages() []string { return []string{"go"} }
func (*partialEnrichProvider) Available() bool     { return true }
func (*partialEnrichProvider) Close() error        { return nil }
func (p *partialEnrichProvider) Enrich(graph.Store, string) (*semantic.EnrichResult, error) {
	p.calls.Add(1)
	return &semantic.EnrichResult{Provider: "partial", Language: "go", Partial: true, AbortReason: "deadline"}, nil
}
func (p *partialEnrichProvider) EnrichFile(g graph.Store, root, _ string) (*semantic.EnrichResult, error) {
	return p.Enrich(g, root)
}

// A semantic enrichment pass that stopped partial (a provider that hit its
// time budget, routine on large repositories) must not hold the warmup back:
// references are complete, so the warmup ends enrichment_complete, startup
// relations are certified, and the partial pass rides along as detail.
func TestWarmupCompletionAfterPartialEnrichment(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	require.NoError(t, os.Mkdir(repo, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644))
	g := graph.New()
	cm, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	require.NoError(t, cm.Global().AddRepo(config.RepoEntry{Path: repo}))
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	idx := indexer.New(g, reg, config.Default().Index, logger)
	mi := indexer.NewMultiIndexer(g, reg, idx.Search(), cm, logger)
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	provider := &partialEnrichProvider{}
	manager := semantic.NewManager(semantic.Config{Enabled: true}, logger)
	manager.RegisterProvider(provider)
	mi.SetSemanticManager(manager)
	srv := gortexmcp.NewServer(query.NewEngine(g), g, idx, nil, logger, nil)
	state := &daemonState{graph: g, indexer: idx, multiIndexer: mi, configManager: cm, mcpServer: srv}
	controller := &realController{graph: g}

	mw, warmup := warmupDaemonState(state, logger, func() { controller.MarkReady(time.Millisecond) })
	if mw != nil {
		t.Cleanup(func() { require.NoError(t, mw.Stop()) })
	}
	require.NotNil(t, warmup)
	require.Positive(t, provider.calls.Load(), "the warmup must run the semantic enrichment pass")
	require.Error(t, warmup.enrichErr, "the partial pass must be reported to the warmup")
	publishWarmupCompletion(context.Background(), state, controller, logger, indexer.NewViewBuildGate(), warmup, time.Millisecond, time.Second)

	phase, ready := srv.ReadinessPhase()
	assert.True(t, ready)
	assert.Equal(t, "enrichment_complete", phase)
	assert.True(t, controller.IsEnriched(), "a partial enrichment pass must not hold the warmup incomplete")
	assert.False(t, controller.WarmupIncomplete())
	assert.False(t, mi.RelationsPending(), "a partial enrichment pass must not leave relations pending")
	assert.Len(t, logs.FilterMessage("daemon: enrichment complete").All(), 1)
	assert.Len(t, logs.FilterMessage("daemon: semantic enrichment partial").All(), 1)
	assert.Empty(t, logs.FilterMessage("daemon: warmup incomplete").All())
	probe, err := controller.Probe(t.Context())
	require.NoError(t, err)
	assert.Equal(t, enrichmentPartialDetail, probe.EnrichmentPartial)
	payload := enrichmentCompletePayload(controller, time.Second)
	assert.Equal(t, true, payload["enrichment_partial"])
	assert.Equal(t, enrichmentPartialDetail, payload["enrichment_detail"])
}

// The outcome table: success, a partial enrichment pass, a failed resolve,
// and a canceled startup, which publishes no outcome at all.
func TestPublishWarmupCompletionOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		warmup   *warmupTimings
		canceled bool
		phase    string
		partial  bool
	}{
		{name: "success", warmup: &warmupTimings{}, phase: "enrichment_complete"},
		{name: "enrichment_partial", warmup: &warmupTimings{enrichErr: errors.New("repo: go (3 files): partial enrichment")}, phase: "enrichment_complete", partial: true},
		{name: "resolve_failed", warmup: &warmupTimings{resolveErr: errors.New("injected")}, phase: "warmup_incomplete"},
		{name: "canceled_success", warmup: &warmupTimings{}, canceled: true},
		{name: "canceled_failure", warmup: &warmupTimings{resolveErr: errors.New("injected")}, canceled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			if tc.canceled {
				cancel()
			} else {
				defer cancel()
			}
			core, logs := observer.New(zap.InfoLevel)
			logger := zap.New(core)
			srv := gortexmcp.NewServer(query.NewEngine(graph.New()), graph.New(), nil, nil, logger, nil)
			controller := &realController{}
			viewBuilds := indexer.NewViewBuildGate()

			publishWarmupCompletion(ctx, &daemonState{mcpServer: srv}, controller, logger, viewBuilds, tc.warmup, time.Millisecond, time.Second)

			phase, _ := srv.ReadinessPhase()
			if tc.canceled {
				assert.False(t, viewBuilds.IsOpen(), "a canceled startup must not admit view builds")
				assert.Zero(t, logs.Len(), "a canceled startup must not log a warmup outcome")
				assert.Empty(t, phase)
				return
			}
			assert.Equal(t, tc.phase, phase)
			assert.True(t, controller.IsReady())
			assert.Equal(t, tc.phase == "enrichment_complete", controller.IsEnriched())
			assert.Equal(t, tc.phase == "warmup_incomplete", controller.WarmupIncomplete())
			probe, err := controller.Probe(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tc.partial, probe.EnrichmentPartial != "")
		})
	}
}
