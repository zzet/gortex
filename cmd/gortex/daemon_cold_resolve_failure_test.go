package main

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// Observe synchronous phase boundaries without replacing any resolver or
// completion implementation. All injected writes target a disposable store.
type coldResolvePhaseCore struct {
	zapcore.Core
	observe func(zapcore.Entry, []zapcore.Field)
}

func (c coldResolvePhaseCore) With(fields []zapcore.Field) zapcore.Core {
	c.Core = c.Core.With(fields)
	return c
}
func (c coldResolvePhaseCore) Check(e zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(e.Level) {
		return ce.AddCore(e, c)
	}
	return ce
}
func (c coldResolvePhaseCore) Write(e zapcore.Entry, fields []zapcore.Field) error {
	c.observe(e, fields)
	return c.Core.Write(e, fields)
}

func TestDaemonColdRequiredGlobalResolveFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "resolved_control"
		if fail {
			name = "noncontext_failure"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
			t.Setenv("GORTEX_STREAMING_FLUSH", "0")
			base := startupPublicationEnv(t)
			root := startupPublicationRepo(t, base, "tracked")
			core, logs := observer.New(zap.InfoLevel)
			var state *daemonState
			var db *sql.DB
			var indexSQL string
			var mu sync.Mutex
			mutations, fullPasses, faults := 0, 0, 0
			var injectionErr error
			logger := zap.New(coldResolvePhaseCore{Core: core, observe: func(e zapcore.Entry, fields []zapcore.Field) {
				mu.Lock()
				defer mu.Unlock()
				if state == nil || db == nil {
					return
				}
				values := zapcore.NewMapObjectEncoder()
				for _, f := range fields {
					f.AddTo(values)
				}
				if e.Message == "daemon: warmup phase done" && values.Fields["phase"] == "deferred_passes_all" {
					// The tail has captured its revision. This real writer invalidates it;
					// the normal selector must choose a full pass rather than contracts-only.
					before, known := state.multiIndexer.GraphMutationRevision()
					state.graph.AddEdge(&graph.Edge{From: "tracked/main.go::A", To: "unresolved::A", Kind: graph.EdgeCalls, FilePath: "tracked/main.go", Line: 3})
					after, afterKnown := state.multiIndexer.GraphMutationRevision()
					if !known || !afterKnown || before == after {
						t.Error("intervening edge did not change known revision")
					}
					mutations++
				}
				if e.Message == "daemon: warmup phase start" && values.Fields["phase"] == "global_resolve" {
					if values.Fields["full_cross_repo"] != true {
						t.Error("required resolver was not selected")
					}
					fullPasses++
					if fail {
						// The pager uses INDEXED BY: removing only that index yields a real,
						// non-context SQLite error, without damaging graph/source rows.
						_, injectionErr = db.Exec("DROP INDEX edges_by_unresolved")
						faults++
					}
				}
				if e.Message == "daemon: warmup global resolve incomplete" && fail {
					_, err := db.Exec(indexSQL)
					if err != nil {
						injectionErr = err
					}
				}
			}})
			var err error
			state, err = buildDaemonState(logger)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, state.shared.Close()) })
			db, err = sql.Open("sqlite", state.backendPath)
			require.NoError(t, err)
			defer db.Close()
			require.NoError(t, db.QueryRow("SELECT sql FROM sqlite_master WHERE type='index' AND name='edges_by_unresolved'").Scan(&indexSQL))
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			state.configManager.Global().ReplaceRepos([]config.RepoEntry{{Name: "tracked", Path: root}})
			require.NoError(t, state.lifecycle.Seed(ctx))
			store := state.graph.(*store_sqlite.Store)
			require.Empty(t, store.LoadFileMtimes("tracked"), "Seed must not pre-index the cold fixture")
			mw, _ := warmupDaemonStateContext(ctx, state, logger, func() {}, func(context.Context, *indexer.MultiWatcher) error { return nil })
			if mw != nil {
				defer func() { require.NoError(t, mw.Stop()) }()
			}
			require.NoError(t, state.basePublisher.Wait(ctx))
			require.NoError(t, ctx.Err())
			mu.Lock()
			observedErr, observedMutations, observedPasses := injectionErr, mutations, fullPasses
			mu.Unlock()
			require.NoError(t, observedErr)
			require.Equal(t, 1, observedMutations)
			require.Equal(t, 1, observedPasses)
			require.Zero(t, logs.FilterMessage("daemon: warmup resolve failed").Len())
			require.Zero(t, logs.FilterMessage("daemon: post-batch workspace eligibility change forced full cross-repo catch-up").Len())
			require.Zero(t, logs.FilterMessage("daemon: cold completion remains pending").Len(), "no unrelated acceptance refusal")
			_, found, err := store.GetRepoIndexState("tracked")
			require.NoError(t, err)
			unresolved, resolved := false, false
			for _, edge := range state.graph.GetOutEdges("tracked/main.go::A") {
				if edge.Kind != graph.EdgeCalls {
					continue
				}
				unresolved = unresolved || edge.To == "unresolved::A"
				resolved = resolved || edge.To == "tracked/main.go::A"
			}
			if fail {
				require.Equal(t, 1, faults)
				require.Equal(t, 1, logs.FilterMessage("daemon: warmup global resolve incomplete").Len())
				require.False(t, found)
				require.Equal(t, []string{"tracked"}, state.multiIndexer.PendingColdIndexes())
				require.Empty(t, state.basePublisher.Outcomes(), "must not even schedule a base")
				require.True(t, unresolved)
				require.False(t, resolved)
			} else {
				require.Zero(t, faults)
				require.Zero(t, logs.FilterMessage("daemon: warmup global resolve incomplete").Len())
				require.True(t, found)
				require.Empty(t, state.multiIndexer.PendingColdIndexes())
				require.NotEmpty(t, state.basePublisher.Outcomes(), "control must schedule; no dependent checkout is required")
				require.False(t, unresolved)
				require.True(t, resolved, "positive control must perform meaningful resolution")
			}
		})
	}
}
