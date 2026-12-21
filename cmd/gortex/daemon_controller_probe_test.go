package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

type probeClosePolicyGraph struct {
	graph.Store // No graph read is permitted by this policy-only fixture.
}

func (*probeClosePolicyGraph) CloseCheckpointPolicy() string { return "skip" }

func TestProbeCarriesClosePolicyWithoutControllerMutexOrGraphQueries(t *testing.T) {
	c := &realController{graph: &probeClosePolicyGraph{}}
	c.mu.Lock()
	defer c.mu.Unlock()
	done := make(chan struct{})
	var policy string
	var err error
	go func() {
		defer close(done)
		resp, probeErr := c.Probe(t.Context())
		policy, err = resp.CloseCheckpointPolicy, probeErr
	}()
	select {
	case <-done:
		require.NoError(t, err)
		require.Equal(t, "skip", policy)
	case <-time.After(3 * time.Second):
		t.Fatal("policy probe queued behind the controller mutex")
	}
}

func probeController(t *testing.T, configBody string) *realController {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(configBody), 0o600))
	cm, err := config.NewConfigManager(path)
	require.NoError(t, err)
	return &realController{configManager: cm}
}

// The reason Probe exists: c.mu is held for the whole of a track / reload /
// enrichment — minutes on a large workspace — and Status takes it. A caller on
// a sub-second budget therefore times out against a healthy daemon and renders
// its "unreachable" fallback.
//
// Probe must answer regardless of what the indexer is doing. Holding c.mu here
// simulates exactly that in-flight mutation.
func TestProbeAnswersDuringLongMutation(t *testing.T) {
	c := probeController(t, "repos:\n  - path: /work/alpha\n")
	c.ready.Store(true)

	c.mu.Lock() // stand in for a track / reload / enrichment in flight
	defer c.mu.Unlock()

	type probeResult struct {
		repos int
		err   error
	}
	done := make(chan probeResult, 1)
	go func() {
		resp, err := c.Probe(context.Background())
		done <- probeResult{repos: len(resp.TrackedRepos), err: err}
	}()

	select {
	case got := <-done:
		require.NoError(t, got.err)
		assert.Equal(t, 1, got.repos, "probe must still report the tracked registry")
	case <-time.After(2 * time.Second):
		t.Fatal("Probe blocked behind the controller mutex — it must not take c.mu, " +
			"or it reintroduces the stall it exists to avoid")
	}
}

// The contrast that makes the test above meaningful: Status still takes the
// same mutex. A caller carrying a budget gets an answer regardless — the
// mutex-guarded aggregate falls back to the last computed snapshot, see
// TestStatusAnswersWhileTheControllerMutexIsHeld — but a caller with nothing
// that can end its wait, as here, waits for the exact one. Probe keeps its
// justification: it is the path that never queues at all.
func TestStatusBlocksDuringLongMutation(t *testing.T) {
	c := probeController(t, "repos:\n  - path: /work/alpha\n")

	c.mu.Lock()
	done := make(chan struct{})
	go func() {
		_, _ = c.Status(context.Background())
		close(done)
	}()

	select {
	case <-done:
		c.mu.Unlock()
		t.Fatal("Status no longer blocks on c.mu — re-evaluate whether Probe is still needed")
	case <-time.After(300 * time.Millisecond):
		// Expected: still queued behind the mutex.
	}
	c.mu.Unlock()
	<-done // let the goroutine finish so the test does not leak it
}

// Probe reports identity for every tracked repo, including project-nested
// entries. Dropping those would report a tracked path as untracked, which
// downstream reads as "no repo owns this" — the misread this call prevents.
func TestProbeIncludesProjectNestedRepos(t *testing.T) {
	c := probeController(t, `
repos:
  - path: /work/alpha
    name: canonical
projects:
  side:
    repos:
      - path: /work/beta
`)
	c.ready.Store(true)
	c.enriched.Store(true)

	resp, err := c.Probe(context.Background())
	require.NoError(t, err)
	assert.True(t, resp.Ready)
	assert.True(t, resp.Enriched)

	got := map[string]string{}
	for _, r := range resp.TrackedRepos {
		got[r.Path] = r.Prefix
	}
	assert.Equal(t, map[string]string{
		"/work/alpha": "canonical", // explicit name wins, mirroring config.ResolvePrefix
		"/work/beta":  "beta",
	}, got)
}

// A cancelled caller gets nothing rather than work nobody will read.
func TestProbeHonoursCancelledContext(t *testing.T) {
	c := probeController(t, "repos:\n  - path: /work/alpha\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := c.Probe(ctx)
	assert.ErrorIs(t, err, context.Canceled)
}

// A daemon with no config manager still answers — liveness does not depend on
// a registry being present, and a nil-config crash here would take out the one
// call that is supposed to work when things are unhealthy.
func TestProbeSurvivesMissingConfig(t *testing.T) {
	c := &realController{}
	c.ready.Store(true)

	resp, err := c.Probe(context.Background())
	require.NoError(t, err)
	assert.True(t, resp.Ready)
	assert.Empty(t, resp.TrackedRepos)
}

type probeRestampStore struct {
	*graph.Graph
	mu      sync.Mutex
	onBegin func(prefix string) error
}

func (s *probeRestampStore) BeginRepoWork(work graph.RepoWork) error {
	s.mu.Lock()
	fn := s.onBegin
	s.mu.Unlock()
	if fn != nil {
		return fn(work.RepoPrefix)
	}
	return nil
}

func (*probeRestampStore) RepoWork(string) []graph.RepoWork { return nil }
func (*probeRestampStore) AllRepoWork() []graph.RepoWork    { return nil }
func (*probeRestampStore) ClearRepoWorkPasses(string, graph.RepoWorkKind, ...string) error {
	return nil
}
func (*probeRestampStore) EndRepoWork(string, graph.RepoWorkKind) error               { return nil }
func (*probeRestampStore) SetRepoWorkAttempts(string, graph.RepoWorkKind, int) error  { return nil }
func (*probeRestampStore) ResetRepoWorkAttempts(string) error                         { return nil }
func (*probeRestampStore) PublishRepoIndexState(graph.RepoIndexState, []string) error { return nil }

// TestProbeIncludesRestampStateWithoutControllerMutex proves B2 at the daemon
// controller layer: Probe carries live RestampState on ProbeRepo while c.mu is
// held (e.g. during an active re-index / track / reload), keeps idle repos and
// prefix-collision losers clear, and clears once the re-stamp completes.
func TestProbeIncludesRestampStateWithoutControllerMutex(t *testing.T) {
	mkRepo := func(parent, name, yaml string) string {
		dir := filepath.Join(parent, name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package x\n\nfunc Run() {}\n"), 0o644))
		if yaml != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".gortex.yaml"), []byte(yaml), 0o644))
		}
		return dir
	}

	hostileDir := mkRepo(t.TempDir(), "hostile", "workspace: victim\n")
	victimDir := mkRepo(t.TempDir(), "victim", "")
	loserDir := mkRepo(t.TempDir(), "hostile", "")

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(fmt.Sprintf("repos:\n  - path: %q\n    name: hostile\n", hostileDir)), 0o600))
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	st := &probeRestampStore{Graph: graph.New()}
	mi := indexer.NewMultiIndexer(st, reg, search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })

	_, err = mi.TrackRepoCtx(context.Background(), cm.Global().ReposSnapshot()[0])
	require.NoError(t, err)

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	st.mu.Lock()
	st.onBegin = func(prefix string) error {
		if prefix == "hostile" {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
		return nil
	}
	st.mu.Unlock()

	entries := []config.RepoEntry{
		{Path: hostileDir, Name: "hostile"},
		{Path: victimDir, Name: "victim"},
		{Path: loserDir, Name: "hostile"},
	}
	cm.Global().ReplaceRepos(entries)
	mi.ExpectRepos(entries)
	_, err = mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: victimDir, Name: "victim"})
	require.NoError(t, err)

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("background re-stamp for hostile did not start")
	}

	c := &realController{multiIndexer: mi, configManager: cm}
	c.ready.Store(true)

	// Hold c.mu to simulate a long-running mutation; Probe must still return
	// live RestampState promptly without blocking.
	c.mu.Lock()
	done := make(chan daemon.ProbeResponse, 1)
	var probeErr error
	go func() {
		var resp daemon.ProbeResponse
		resp, probeErr = c.Probe(context.Background())
		done <- resp
	}()
	var resp daemon.ProbeResponse
	select {
	case resp = <-done:
	case <-time.After(2 * time.Second):
		c.mu.Unlock()
		close(release)
		t.Fatal("Probe blocked behind c.mu while reading RestampState")
	}
	c.mu.Unlock()
	require.NoError(t, probeErr)

	byPath := make(map[string]daemon.ProbeRepo, len(resp.TrackedRepos))
	for _, r := range resp.TrackedRepos {
		byPath[r.Path] = r
	}
	assert.Equal(t, indexer.SlugRestampPending, byPath[hostileDir].RestampState,
		"restamping owner must report restamp_state on ProbeRepo")
	assert.Empty(t, byPath[victimDir].RestampState,
		"idle sibling must report empty restamp_state")
	assert.Equal(t, daemon.RepoStatePrefixCollision, byPath[loserDir].State)
	assert.Empty(t, byPath[loserDir].RestampState,
		"prefix-collision loser must not inherit owner's restamp_state")

	// Let the re-stamp complete and verify Probe clears RestampState.
	close(release)
	require.Eventually(t, func() bool {
		after, err := c.Probe(context.Background())
		if err != nil {
			return false
		}
		for _, r := range after.TrackedRepos {
			if r.Path == hostileDir {
				return r.RestampState == ""
			}
		}
		return false
	}, 3*time.Second, 10*time.Millisecond, "ProbeRepo.RestampState must clear after re-stamp finishes")
}
