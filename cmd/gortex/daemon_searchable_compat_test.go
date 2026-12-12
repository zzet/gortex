package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
)

// This file uses only what predates the searchable stage, so the guard below
// also runs, and passes, against a tree without it.

func probeRepo(t *testing.T, c *realController, path string) (daemon.ProbeResponse, daemon.ProbeRepo) {
	t.Helper()
	resp, err := c.Probe(context.Background())
	require.NoError(t, err)
	for _, repo := range resp.TrackedRepos {
		if repo.Path == path {
			return resp, repo
		}
	}
	t.Fatalf("probe does not list %s", path)
	return resp, daemon.ProbeRepo{}
}

// searchableWarmup is one real daemon warmup over a one-file repository on the
// disk store, with the controller, server and load table wired as the daemon
// wires them.
type searchableWarmup struct {
	repo       string
	srv        *gortexmcp.Server
	controller *realController
	logs       *observer.ObservedLogs
	warmup     *warmupTimings
	// atParseDone is the probe taken when warmup starts its first step after
	// parallel_parse_done; atReady the probe taken as markReady fires, before
	// MarkReady runs.
	atParseDone, atReady daemon.ProbeResponse
}

func runSearchableWarmup(t *testing.T, wrap func(*store_sqlite.Store) graph.Store) *searchableWarmup {
	t.Helper()
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	require.NoError(t, os.Mkdir(repo, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { helper() }\n\nfunc helper() {}\n"), 0o644))
	backend, err := store_sqlite.Open(filepath.Join(dir, "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	var g graph.Store = backend
	if wrap != nil {
		g = wrap(backend)
	}
	cm, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	require.NoError(t, cm.Global().AddRepo(config.RepoEntry{Path: repo}))
	f := &searchableWarmup{repo: repo}
	core, logs := observer.New(zap.InfoLevel)
	f.logs = logs
	logger := zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
		if entry.Message != "daemon: warmup step start" {
			return nil
		}
		steps := logs.FilterMessage(entry.Message).All()
		if steps[len(steps)-1].ContextMap()["step"] == "test_projection_resume" && f.controller != nil {
			f.atParseDone, _ = f.controller.Probe(context.Background())
		}
		return nil
	}))
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	idx := indexer.New(g, reg, config.Default().Index, logger)
	mi := indexer.NewMultiIndexer(g, reg, idx.Search(), cm, logger)
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	f.srv = gortexmcp.NewServer(query.NewEngine(g), g, idx, nil, logger, nil)
	state := &daemonState{graph: g, indexer: idx, multiIndexer: mi, configManager: cm, mcpServer: f.srv}
	f.controller = &realController{graph: g, multiIndexer: mi, configManager: cm, maintenance: f.srv}
	announceConfiguredRepos(state)
	_, loading := probeRepo(t, f.controller, repo)
	require.Equal(t, daemon.RepoStateLoading, loading.State)
	markReady := sync.OnceFunc(func() {
		f.atReady, _ = f.controller.Probe(context.Background())
		f.controller.MarkReady(time.Millisecond)
		f.srv.PublishReadiness("ready", true, nil)
	})
	mw, warmup := warmupDaemonState(state, logger, markReady)
	if mw != nil {
		t.Cleanup(func() { _ = mw.Stop() })
	}
	require.NotNil(t, warmup)
	f.warmup = warmup
	return f
}

func logIndex(logs *observer.ObservedLogs, message string) int {
	for i, entry := range logs.All() {
		if entry.Message == message {
			return i
		}
	}
	return -1
}

// The compatibility guard: the probe's Ready and Enriched flip exactly where
// they always did — Ready at markReady, Enriched at MarkEnriched — and the
// per-repository state reads loading, then ready from registration on, with
// nothing in between moving them.
func TestReadyEnrichedUnchangedBySearchableStage(t *testing.T) {
	f := runSearchableWarmup(t, nil)

	require.Len(t, f.atParseDone.TrackedRepos, 1, "the probe ran after parallel_parse_done")
	assert.False(t, f.atParseDone.Ready)
	assert.False(t, f.atParseDone.Enriched)
	assert.Equal(t, daemon.RepoStateReady, f.atParseDone.TrackedRepos[0].State, "registered means ready, as before")

	require.Len(t, f.atReady.TrackedRepos, 1, "markReady fired")
	assert.False(t, f.atReady.Ready, "Ready is still false the instant before MarkReady")
	assert.False(t, f.atReady.Enriched)
	assert.Equal(t, daemon.RepoStateReady, f.atReady.TrackedRepos[0].State)

	after, r := probeRepo(t, f.controller, f.repo)
	assert.True(t, after.Ready, "Ready flips at MarkReady")
	assert.False(t, after.Enriched, "Enriched waits for MarkEnriched")
	assert.Equal(t, daemon.RepoStateReady, r.State)

	f.controller.MarkEnriched(time.Second)
	enriched, r := probeRepo(t, f.controller, f.repo)
	assert.True(t, enriched.Ready)
	assert.True(t, enriched.Enriched, "Enriched flips at MarkEnriched")
	assert.Equal(t, daemon.RepoStateReady, r.State)
}
