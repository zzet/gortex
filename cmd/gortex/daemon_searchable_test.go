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

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

func repoStageRank(stage string) int {
	switch stage {
	case daemon.RepoStageRegistered:
		return 1
	case daemon.RepoStageSearchable:
		return 2
	case daemon.RepoStageResolved:
		return 3
	}
	return 0
}

// A repository's stage goes registered → searchable → resolved, beside a state
// that goes loading → ready at registration exactly as before. The stage is
// absent while the repository is loading. Probes run concurrently with every
// transition: the stage never moves backwards, and it is set exactly when the
// state is ready.
func TestRepoStageRegisteredSearchableResolved(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	require.NoError(t, writeFile(filepath.Join(repo, "r.go"), "package r\n\nfunc Staged() {}\n"))
	c := probeController(t, "repos:\n  - path: "+repo+"\n")
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), c.configManager, zap.NewNop())
	srv := gortexmcp.NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
	c.multiIndexer, c.maintenance = mi, srv
	state := &daemonState{multiIndexer: mi, mcpServer: srv}
	mi.ExpectRepos(c.configManager.Global().Repos)
	srv.PublishReadiness("parallel_parse", false, nil)
	mi.StartRepoLoad(repo)

	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		highest := 0
		for !stop.Load() {
			resp, err := c.Probe(context.Background())
			if err != nil {
				t.Errorf("probe: %v", err)
				return
			}
			for _, r := range resp.TrackedRepos {
				if r.Path != repo {
					continue
				}
				if (r.State == daemon.RepoStateReady) != (r.Stage != "") {
					t.Errorf("stage %q with state %q: a stage is set exactly when the state is ready", r.Stage, r.State)
				}
				rank := repoStageRank(r.Stage)
				if rank < highest {
					t.Errorf("stage moved backwards to %q", r.Stage)
				}
				highest = max(highest, rank)
			}
		}
	}()

	_, r := probeRepo(t, c, repo)
	assert.Equal(t, daemon.RepoStateLoading, r.State)
	assert.Empty(t, r.Stage, "a loading repository carries no stage")

	_, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: repo})
	require.NoError(t, err)
	mi.FinishRepoLoad(repo, nil)
	resp, r := probeRepo(t, c, repo)
	assert.Equal(t, daemon.RepoStateReady, r.State, "state still reads ready at registration")
	assert.Equal(t, daemon.RepoStageRegistered, r.Stage)
	assert.Zero(t, resp.SearchableSeconds)

	require.True(t, markWarmupSearchable(context.Background(), state, zap.NewNop(), 85*time.Second))
	srv.PublishReadiness("parallel_parse_done", false, nil)
	resp, r = probeRepo(t, c, repo)
	assert.Equal(t, daemon.RepoStateReady, r.State)
	assert.Equal(t, daemon.RepoStageSearchable, r.Stage)
	assert.Equal(t, 85.0, resp.SearchableSeconds)
	assert.False(t, resp.Ready, "searchable is not ready")

	c.MarkReady(180 * time.Second)
	srv.PublishReadiness("ready", true, nil)
	resp, r = probeRepo(t, c, repo)
	assert.Equal(t, daemon.RepoStateReady, r.State)
	assert.Equal(t, daemon.RepoStageResolved, r.Stage)
	assert.True(t, resp.Ready)

	c.MarkEnriched(380 * time.Second)
	srv.PublishReadiness("enrichment_complete", true, map[string]any{"enriched": true})
	_, r = probeRepo(t, c, repo)
	assert.Equal(t, daemon.RepoStageResolved, r.Stage)

	stop.Store(true)
	wg.Wait()

	// A repository tracked once the daemon is ready reads resolved from
	// registration on.
	late := filepath.Join(t.TempDir(), "late")
	require.NoError(t, os.MkdirAll(late, 0o755))
	require.NoError(t, writeFile(filepath.Join(late, "l.go"), "package l\n"))
	_, err = mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: late})
	require.NoError(t, err)
	rec, ok := mi.RepoLoadFor(late)
	require.True(t, ok)
	assert.Equal(t, daemon.RepoStageResolved, c.repoStage(rec))
}

// The searchable commit lands after the coordinated cold bulk load finalized,
// and only then: it is logged with searchable_s, recorded in the summary
// timings, and reported by the probe before ready.
func TestWarmupCommitsSearchableAfterBulkFinalize(t *testing.T) {
	f := runSearchableWarmup(t, nil)
	finalized := logIndex(f.logs, "daemon: coordinated cold bulk-load complete")
	require.GreaterOrEqual(t, finalized, 0, "the fixture must run a coordinated cold bulk load")
	searchable := logIndex(f.logs, "daemon: graph searchable")
	require.Greater(t, searchable, finalized, "searchable is committed after the bulk finalize")
	assert.Greater(t, f.warmup.searchable, time.Duration(0))
	assert.Greater(t, f.srv.SearchableSeconds(), 0.0)

	r := f.atParseDone
	assert.False(t, r.Ready)
	assert.Greater(t, r.SearchableSeconds, 0.0, "the probe reports searchable_seconds before ready")
	require.Len(t, r.TrackedRepos, 1)
	assert.Equal(t, daemon.RepoStateReady, r.TrackedRepos[0].State)
	assert.Equal(t, daemon.RepoStageSearchable, r.TrackedRepos[0].Stage)

	_, final := probeRepo(t, f.controller, f.repo)
	assert.Equal(t, daemon.RepoStageResolved, final.Stage)
}

// finalizeFailStore fails the coordinated bulk load's finalize, as a failed
// index seal would. The window is then aborted and its indexes are left to the
// store's repair.
type finalizeFailStore struct {
	*store_sqlite.Store
}

func (s *finalizeFailStore) EndCoordinatedBulkLoad() error {
	return errors.New("injected bulk finalize failure")
}

// A finalize that failed leaves the node indexes and the search index
// unproven, so the stage is never committed: no log line, no
// searchable_seconds, and no repository reads searchable. The daemon still
// reaches ready the way it always has.
func TestSearchableNeverPublishedWhenBulkFinalizeFails(t *testing.T) {
	f := runSearchableWarmup(t, func(s *store_sqlite.Store) graph.Store { return &finalizeFailStore{Store: s} })
	require.GreaterOrEqual(t, logIndex(f.logs, "daemon: coordinated cold bulk-load finalize failed"), 0,
		"the fixture must reach the failing finalize")
	assert.Equal(t, -1, logIndex(f.logs, "daemon: graph searchable"))
	assert.Zero(t, f.srv.SearchableSeconds())
	assert.Zero(t, f.warmup.searchable)
	assert.NotEqual(t, gortexmcp.ReadinessSearchable, f.srv.AdmissionStage())
	assert.Zero(t, f.atParseDone.SearchableSeconds)
	for _, r := range f.atParseDone.TrackedRepos {
		assert.NotEqual(t, daemon.RepoStageSearchable, r.Stage)
	}
}
