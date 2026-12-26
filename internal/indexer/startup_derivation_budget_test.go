//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/search"
)

type rebindHooks struct {
	mu          sync.Mutex
	save, retry func()
	retried     int
	external    map[string]string
}

type hookedRebindStore struct {
	*store_sqlite.Store
	*rebindHooks
	limited bool
}

func (s *hookedRebindStore) WithRebindWaitBudget(budget time.Duration) graph.Store {
	return &hookedRebindStore{s.Store.WithRebindWaitBudget(budget).(*store_sqlite.Store), s.rebindHooks, true}
}

func (s *hookedRebindStore) before(size int) {
	if size == 0 {
		return
	}
	s.mu.Lock()
	hook := s.save
	if s.limited {
		hook = s.retry
		s.retried++
	} else {
		s.save = nil
	}
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func (s *hookedRebindStore) ReindexEdges(batch []graph.EdgeReindex) { s.ReindexEdgesApplied(batch) }

func (s *hookedRebindStore) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	s.mu.Lock()
	for _, move := range batch {
		if strings.HasPrefix(move.Edge.To, "external-call::") {
			s.external[move.Edge.FilePath] = move.OldTo
		}
	}
	s.mu.Unlock()
	s.before(len(batch))
	return s.Store.ReindexEdgesApplied(batch)
}

func (s *hookedRebindStore) ReindexEdgesTryApplied(batch []graph.EdgeReindex, maxWait time.Duration) bool {
	s.before(len(batch))
	return s.Store.ReindexEdgesTryApplied(batch, maxWait)
}

func (s *hookedRebindStore) ReindexUnresolvedEdgeTargets(batch []graph.UnresolvedEdgeTargetReindex) {
	s.ReindexUnresolvedEdgeTargetsApplied(batch)
}

func (s *hookedRebindStore) ReindexUnresolvedEdgeTargetsApplied(batch []graph.UnresolvedEdgeTargetReindex) bool {
	s.before(len(batch))
	return s.Store.ReindexUnresolvedEdgeTargetsApplied(batch)
}

func TestSaveKeepsItsRebindWaitDuringAStartupCatchup(t *testing.T) {
	for name, fail := range map[string]bool{"catch-up succeeds": false, "catch-up fails": true} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			save := filepath.Join(root, "save.go")
			writeFileMk(t, filepath.Join(root, "go.mod"), "module example.com/shop\n\ngo 1.22\n\nrequire example.org/label v1.0.0\n")
			writeFileMk(t, filepath.Join(root, "lost.go"), "package shop\n\nimport \"example.org/label\"\n\nfunc lost() { label.Print() }\n")
			writeFileMk(t, filepath.Join(root, "total.go"), "package shop\n\nfunc total() int { return 1 }\n")
			writeFileMk(t, save, "package shop\n\nimport \"example.org/label\"\n\nfunc first() int { label.Print(); return total() }\n")

			_, backend := newSQLiteIndexer(t)
			store := &hookedRebindStore{Store: backend, rebindHooks: &rebindHooks{external: map[string]string{}}}
			cfg := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: "repo", Path: root}}}
			cfg.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
			require.NoError(t, cfg.Save())
			manager, err := config.NewConfigManager(cfg.ConfigPath())
			require.NoError(t, err)
			mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), manager, zap.NewNop())
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			_, err = mi.IndexAll()
			require.NoError(t, err)
			mi.runGlobalGraphPasses(t.Context(), mi.graph, nil, false)

			externalCall := func() *graph.Edge {
				for _, e := range backend.AllEdges() {
					if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.FilePath, "lost.go") {
						return e
					}
				}
				require.Fail(t, "the call into the other module is missing")
				return nil
			}
			lost := externalCall()
			require.True(t, strings.HasPrefix(lost.To, "external-call::"), lost.To)
			unresolved := store.external[lost.FilePath]
			require.NotEmpty(t, unresolved)

			holdWriter := func() func() {
				release, err := store.HoldWriteGate(t.Context())
				if err != nil {
					t.Error(err)
					return func() {}
				}
				return release
			}
			const budget = time.Millisecond
			mi.SetDerivationRetryBudgetForTest(budget)
			done := make(chan error, 1)
			store.save = func() {
				old := lost.To
				lost.To = unresolved
				if !backend.ReindexEdgesApplied([]graph.EdgeReindex{{Edge: lost, OldTo: old}}) {
					t.Error("the lost link was not set up")
				}
				go func() { done <- mi.RetryStartupDerivation(t.Context()) }()
				waitForIncrementalDerivedBatchWriter(t, mi)
				time.AfterFunc(50*budget, holdWriter())
			}
			if fail {
				store.retry = func() { time.AfterFunc(200*budget, holdWriter()) }
			}
			writeFileMk(t, save, "package shop\n\nimport \"example.org/label\"\n\nfunc first() int { label.Print(); return total() + total() }\n")
			_, err = mi.IncrementalReindexRepo("repo", []string{save})
			require.NoError(t, err)
			require.Nil(t, store.save, "the save must rebind references")
			err = <-done
			require.NotZero(t, store.retried, "the catch-up must rebind the lost link")
			refused := backend.RefusedRebinds()
			if fail {
				require.ErrorIs(t, err, resolver.ErrReindexWriteRefused)
				require.EqualValues(t, store.retried, refused, "only the catch-up may lose a write")
			} else {
				require.NoError(t, err)
				require.Zero(t, refused)
				require.True(t, strings.HasPrefix(externalCall().To, "external-call::"))
			}

			store.mu.Lock()
			store.save = func() { time.AfterFunc(50*budget, holdWriter()) }
			store.mu.Unlock()
			writeFileMk(t, save, "package shop\n\nimport \"example.org/label\"\n\nfunc first() int { label.Print(); return total() + 1 }\n")
			_, err = mi.IncrementalReindexRepo("repo", []string{save})
			require.NoError(t, err)
			require.Nil(t, store.save)
			require.Equal(t, refused, backend.RefusedRebinds(), "a later save must have its full wait")
		})
	}
}
