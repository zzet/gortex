package store_sqlite_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/viewmetrics"
)

func TestViewsHealthExportsObservedReaderPoolGauges(t *testing.T) {
	const interactiveKey = "store_reader_inuse{pool=interactive}"
	const backgroundKey = "store_reader_inuse{pool=background}"
	const catalogKey = "store_reader_inuse{pool=catalog}"
	for _, mode := range []string{"disk", "memory"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "status.sqlite")
			if mode == "memory" {
				path = ":memory:"
			}
			store, err := store_sqlite.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			require.NoError(t, store.AddBatchChecked([]*graph.Node{{
				ID: "repo/status.go::Sentinel", Kind: graph.KindFunction, RepoPrefix: "repo",
			}}, nil))

			cm, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
			require.NoError(t, err)
			logger := zap.NewNop()
			mi := indexer.NewMultiIndexer(store, parser.NewRegistry(), search.NewNull(), cm, logger)
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			lifecycle, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
				MultiIndexer: mi, ConfigManager: cm, Graph: store, Logger: logger,
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, lifecycle.Close()) })

			interactive, background, awaitCensus, release := store_sqlite.HoldReadersForViewsHealthTest(t, store)
			require.Positive(t, interactive)
			if mode == "disk" {
				require.Positive(t, background)
			} else {
				require.Zero(t, background)
			}

			type result struct {
				health indexer.ViewsHealth
				err    error
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			done := make(chan result, 1)
			go func() {
				health, err := lifecycle.ViewsHealth(ctx)
				done <- result{health: health, err: err}
				close(done)
			}()
			defer func() {
				cancel()
				release()
				for range done {
				}
			}()
			awaitCensus()
			release()
			occupied := <-done
			require.NoError(t, occupied.err)
			require.Equal(t, int64(interactive), occupied.health.Counters[interactiveKey])
			if mode == "disk" {
				require.Equal(t, int64(background), occupied.health.Counters[backgroundKey])
			} else {
				require.NotContains(t, occupied.health.Counters, backgroundKey)
			}

			idle, err := lifecycle.ViewsHealth(t.Context())
			require.NoError(t, err)
			body, err := json.Marshal(idle)
			require.NoError(t, err)
			var exported struct {
				Counters map[string]int64 `json:"counters"`
			}
			require.NoError(t, json.Unmarshal(body, &exported))
			assert.Contains(t, exported.Counters, interactiveKey)
			assert.Zero(t, exported.Counters[interactiveKey])
			if mode == "disk" {
				assert.Contains(t, exported.Counters, backgroundKey)
				assert.Zero(t, exported.Counters[backgroundKey])
				assert.Contains(t, exported.Counters, catalogKey)
				assert.Zero(t, exported.Counters[catalogKey])
			} else {
				assert.NotContains(t, exported.Counters, backgroundKey)
				assert.NotContains(t, exported.Counters, catalogKey)
			}
			registry := viewmetrics.Read()
			assert.NotContains(t, registry.Gauges, interactiveKey)
			assert.NotContains(t, registry.Gauges, backgroundKey)
		})
	}
}
