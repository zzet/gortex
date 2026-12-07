package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type warmupBindingRefusalStore struct {
	*store_sqlite.Store
	mu      sync.Mutex
	refused int
}

func (s *warmupBindingRefusalStore) ReindexEdges(batch []graph.EdgeReindex) {
	s.ReindexEdgesTryApplied(batch, 0)
}
func (s *warmupBindingRefusalStore) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	return s.ReindexEdgesTryApplied(batch, 0)
}
func (s *warmupBindingRefusalStore) ReindexEdgesTryApplied(batch []graph.EdgeReindex, wait time.Duration) bool {
	s.mu.Lock()
	refuse := false
	for _, change := range batch {
		if change.Edge != nil && change.Edge.Kind == graph.EdgeCalls && s.refused == 0 {
			s.refused++
			refuse = true
			break
		}
	}
	s.mu.Unlock()
	if refuse {
		return false
	}
	return s.Store.ReindexEdgesTryApplied(batch, wait)
}

func TestDaemonColdTransientBindingRefusalPublishesRepairedGraph(t *testing.T) {
	base := startupPublicationEnv(t)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	root := filepath.Join(base, "repo")
	require.NoError(t, os.MkdirAll(root, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc A(){ B() }\nfunc B(){}\n"), 0644))
	disk, err := store_sqlite.Open(filepath.Join(base, "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, disk.Close()) })
	store := &warmupBindingRefusalStore{Store: disk}
	cm, err := config.NewConfigManager(filepath.Join(base, "config.yaml"))
	require.NoError(t, err)
	require.NoError(t, cm.Global().AddRepo(config.RepoEntry{Name: "tracked", Path: root}))
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	idx := indexer.New(store, reg, config.Default().Index, logger)
	mi := indexer.NewMultiIndexer(store, reg, idx.Search(), cm, logger)
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	state := &daemonState{graph: store, indexer: idx, multiIndexer: mi, configManager: cm}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	mw, _ := warmupDaemonStateContext(ctx, state, logger, func() {}, func(context.Context, *indexer.MultiWatcher) error { return nil })
	if mw != nil {
		defer func() { require.NoError(t, mw.Stop()) }()
	}
	require.NoError(t, ctx.Err())
	store.mu.Lock()
	refused := store.refused
	store.mu.Unlock()
	require.Equal(t, 1, refused, "fixture must refuse one actual binding batch")
	_, found, err := disk.GetRepoIndexState("tracked")
	require.NoError(t, err)
	require.True(t, found, "transient refusal must not strand the cold index until restart")
	require.Empty(t, mi.PendingColdIndexes())
	bound := false
	for _, edge := range disk.GetOutEdges("tracked/main.go::A") {
		if edge.Kind == graph.EdgeCalls && edge.To == "tracked/main.go::B" {
			bound = true
		}
	}
	require.True(t, bound, "publication requires repaired binding, not merely a nil retry error")
	require.NotEmpty(t, logs.FilterMessage("daemon: warmup resolve failed").All(), "retain original refusal evidence")
}

func TestWarmupBindingRetrySafety(t *testing.T) {
	permanent := errors.New("permanent storage error")
	for _, tc := range []struct {
		name          string
		first, second error
		canceled      bool
		calls         int
	}{
		{name: "repaired", first: fmt.Errorf("stage: %w", resolver.ErrReindexWriteRefused), calls: 1},
		{name: "repeated_refusal", first: resolver.ErrReindexWriteRefused, second: resolver.ErrReindexWriteRefused, calls: 1},
		{name: "permanent", first: permanent},
		{name: "joined_permanent", first: errors.Join(resolver.ErrReindexWriteRefused, permanent)},
		{name: "canceled", first: resolver.ErrReindexWriteRefused, canceled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			calls := 0
			err := retryWarmupBindingWrite(ctx, tc.first, func() error { calls++; return tc.second })
			require.Equal(t, tc.calls, calls)
			if tc.name == "repaired" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.first)
			}
			if tc.canceled {
				require.ErrorIs(t, err, context.Canceled)
			}
		})
	}
}
