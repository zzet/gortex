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
)

// warmupResolveFailureStore fails one resolver scan on demand without closing
// the store underneath cleanup, watchers or other background work.
type warmupResolveFailureStore struct {
	*store_sqlite.Store
	failScan    atomic.Bool
	resolveErr  error
	forceImpact atomic.Bool
}

func (s *warmupResolveFailureStore) BeginUnresolvedEdgeScan(ctx context.Context) (graph.UnresolvedEdgeScan, error) {
	if s.failScan.Swap(false) {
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

// A warmup whose resolve failed must not report enrichment complete: the
// daemon stays queryable, but publishes warmup_incomplete with enriched=false
// instead of enrichment_complete.
func TestWarmupCompletionAfterResolveFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		// failBeforeReady fails the first resolver scan, before compute-ready.
		failBeforeReady bool
		// failAfterReady fails the next scan after compute-ready fired.
		failAfterReady bool
		// lateStep fails the full cross-repo catch-up forced after this step.
		lateStep string
		wantLog  string
	}{
		{name: "success"},
		{name: "before_ready", failBeforeReady: true, wantLog: "daemon: warmup resolve failed"},
		{name: "after_ready", failAfterReady: true, wantLog: "daemon: warmup resolve failed"},
		{name: "global_resolve", lateStep: "workspace_backfill_before_derived", wantLog: "daemon: warmup global resolve incomplete"},
		{name: "post_batch_resolve", lateStep: "workspace_backfill_after_derived", wantLog: "daemon: warmup post-batch resolve incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := tc.wantLog != ""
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
			if failed {
				require.Len(t, logs.FilterMessage(tc.wantLog).All(), 1, "the injected failure must reach the selected resolve pass")
			}
			viewBuilds := indexer.NewViewBuildGate()
			publishWarmupCompletion(context.Background(), state, controller, logger, viewBuilds, warmup, time.Millisecond, time.Second)

			assert.True(t, controller.IsReady(), "the daemon must stay queryable, even when compute-ready was skipped")
			assert.True(t, viewBuilds.IsOpen(), "the warmup tail joined; waiting view builds are released either way")
			assert.Len(t, logs.FilterMessage("daemon: warmup summary").All(), 1)
			phase, ready := srv.ReadinessPhase()
			assert.True(t, ready)
			health := buildDaemonHealthSnapshot(time.Now(), controller, state, nil)
			if failed {
				assert.Equal(t, "warmup_incomplete", phase)
				assert.False(t, controller.IsEnriched(), "a failed resolve must not be reported as enrichment complete")
				assert.Equal(t, false, health["enriched"])
				assert.Empty(t, logs.FilterMessage("daemon: enrichment complete").All())
				entries := logs.FilterMessage("daemon: warmup incomplete").All()
				require.Len(t, entries, 1)
				assert.Contains(t, entries[0].ContextMap()["error"], resolveErr.Error())
				assert.True(t, mi.RelationsPending(), "a failed resolve must not certify startup relations")
				return
			}
			assert.Equal(t, "enrichment_complete", phase)
			assert.True(t, controller.IsEnriched())
			assert.Equal(t, true, health["enriched"])
			assert.Len(t, logs.FilterMessage("daemon: enrichment complete").All(), 1)
			assert.Empty(t, logs.FilterMessage("daemon: warmup incomplete").All())
		})
	}
}
