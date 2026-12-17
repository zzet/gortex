package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

func seedRepoRetrackWork(t *testing.T, prefix string) {
	t.Helper()
	st, err := store_sqlite.Open(reposBackendPath)
	require.NoError(t, err)
	require.NoError(t, st.BeginRepoWork(graph.RepoWork{
		RepoPrefix: prefix,
		Kind:       graph.RepoWorkRetrack,
		Phase:      graph.RetrackPhaseReplace,
	}))
	require.NoError(t, st.Close())
}

// TestRunRepos_ShowsRestampStateInFreshnessAndJSON verifies end-to-end that
// `gortex repos` reads tracked_repos[].restamp_state via ControlProbe (never
// waiting on ControlStatus), renders "restamping" / "restamp failed" ahead of
// the durable re-track work_outstanding record created by IndexRepo, emits a
// recovery hint on stderr for failed re-stamps, and keeps idle/recovering-only
// rows unchanged.
func TestRunRepos_ShowsRestampStateInFreshnessAndJSON(t *testing.T) {
	base := t.TempDir()
	alphaDir := filepath.Join(base, "alpha")
	betaDir := filepath.Join(base, "beta")
	gammaDir := filepath.Join(base, "gamma")
	deltaDir := filepath.Join(base, "delta")

	alphaHead := gitInitRepo(t, alphaDir)
	betaHead := gitInitRepo(t, betaDir)
	gammaHead := gitInitRepo(t, gammaDir)
	deltaHead := gitInitRepo(t, deltaDir)

	reposTestEnv(t, []config.RepoEntry{
		{Path: alphaDir, Name: "alpha"},
		{Path: betaDir, Name: "beta"},
		{Path: gammaDir, Name: "gamma"},
		{Path: deltaDir, Name: "delta"},
	})

	now := time.Now().Truncate(time.Second)
	// All four repositories have a fresh SQLite index matching HEAD.
	seedIndexState(t, "alpha", alphaHead, false, now)
	seedIndexState(t, "beta", betaHead, false, now)
	seedIndexState(t, "gamma", gammaHead, false, now)
	seedIndexState(t, "delta", deltaHead, false, now)
	// alpha, beta, and delta also carry an in-flight durable re-track record
	// (which IndexRepo writes before evicting during a re-stamp).
	seedRepoRetrackWork(t, "alpha")
	seedRepoRetrackWork(t, "beta")
	seedRepoRetrackWork(t, "delta")

	// Reuse the existing routingStubDaemon with a 2s ControlStatus delay to
	// prove `gortex repos` uses ControlProbe and never blocks on ControlStatus.
	stub := startRoutingStubDaemon(t, nil, true, 2*time.Second)
	stub.setProbeRepos([]daemon.ProbeRepo{
		{Prefix: "alpha", Path: alphaDir, RestampState: indexer.SlugRestampPending},
		{Prefix: "beta", Path: betaDir, RestampState: indexer.SlugRestampFailed},
		{Prefix: "gamma", Path: gammaDir},
		{Prefix: "delta", Path: deltaDir},
	})

	// 1. Table output: FRESHNESS shows restamping / restamp failed / fresh / recovering.
	reposJSON = false
	cmd, buf := newReposCmd()
	started := time.Now()
	require.NoError(t, runRepos(cmd, nil))
	elapsed := time.Since(started)
	assert.Less(t, elapsed, time.Second,
		"gortex repos must not block behind a slow ControlStatus (took %s)", elapsed)

	tableOut := buf.String()
	var alphaLine, betaLine, gammaLine, deltaLine string
	for _, line := range strings.Split(tableOut, "\n") {
		switch {
		case strings.Contains(line, alphaDir):
			alphaLine = line
		case strings.Contains(line, betaDir):
			betaLine = line
		case strings.Contains(line, gammaDir):
			gammaLine = line
		case strings.Contains(line, deltaDir):
			deltaLine = line
		}
	}
	alphaRow := strings.ReplaceAll(alphaLine, alphaDir, "")
	betaRow := strings.ReplaceAll(betaLine, betaDir, "")
	gammaRow := strings.ReplaceAll(gammaLine, gammaDir, "")
	deltaRow := strings.ReplaceAll(deltaLine, deltaDir, "")
	assert.Contains(t, alphaRow, "restamping", "alpha row with both re-stamp and re-track work should show restamping:\n%s", tableOut)
	assert.NotContains(t, alphaRow, "recovering", "alpha row must not let recovering hide restamping:\n%s", tableOut)
	assert.NotContains(t, alphaRow, "fresh", "alpha row must not show fresh while restamping:\n%s", tableOut)
	assert.Contains(t, betaRow, "restamp failed", "beta row should show restamp failed:\n%s", tableOut)
	assert.NotContains(t, betaRow, "recovering", "beta row must not let recovering hide restamp failed:\n%s", tableOut)
	assert.NotContains(t, betaRow, "fresh", "beta row must not show fresh after restamp failure:\n%s", tableOut)
	assert.Contains(t, gammaRow, "fresh", "gamma row should remain fresh:\n%s", tableOut)
	assert.Contains(t, deltaRow, "recovering", "delta row with only work_outstanding should stay recovering:\n%s", tableOut)
	assert.Contains(t, tableOut, "gortex daemon reload", "failed restamp should print a recovery hint")

	// 2. JSON output carries both restamp_state and work_outstanding where present.
	reposJSON = true
	t.Cleanup(func() { reposJSON = false })
	cmd, buf = newReposCmd()
	require.NoError(t, runRepos(cmd, nil))

	var got []repoStatus
	require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
	require.Len(t, got, 4)

	byName := make(map[string]repoStatus, len(got))
	for _, e := range got {
		byName[e.Name] = e
	}
	assert.Equal(t, indexer.SlugRestampPending, byName["alpha"].RestampState)
	assert.NotEmpty(t, byName["alpha"].WorkOutstanding)
	assert.Equal(t, indexer.SlugRestampFailed, byName["beta"].RestampState)
	assert.NotEmpty(t, byName["beta"].WorkOutstanding)
	assert.Empty(t, byName["gamma"].RestampState)
	assert.Empty(t, byName["delta"].RestampState)
	assert.NotEmpty(t, byName["delta"].WorkOutstanding)

	// 3. Only ControlProbe was queried — never ControlStatus.
	assert.Equal(t, []string{daemon.ControlProbe, daemon.ControlProbe}, stub.askedKinds())

	// 4. Help documentation names the probe field, best-effort read, and recovery hint.
	assert.Contains(t, reposCmd.Long, "tracked_repos[].restamp_state")
	assert.Contains(t, reposCmd.Long, "best-effort")
	assert.Contains(t, reposCmd.Long, "gortex daemon reload")
}

// TestRestampTakesPrecedenceOverWorkOutstanding proves B1: a re-stamp runs
// IndexRepo, which records a durable re-track work_outstanding row before
// evicting. Both freshnessCell and emitReposSummary must report "restamping" /
// "restamp failed" ahead of "recovering" / "work outstanding".
func TestRestampTakesPrecedenceOverWorkOutstanding(t *testing.T) {
	retrackWork := []daemon.WorkOutstandingStatus{
		{Prefix: "alpha", Kind: string(graph.RepoWorkRetrack), Phase: graph.RetrackPhaseReplace},
	}

	restampingRow := repoStatus{
		Name:            "alpha",
		Indexed:         true,
		RestampState:    indexer.SlugRestampPending,
		WorkOutstanding: retrackWork,
	}
	failedRow := repoStatus{
		Name:            "beta",
		Indexed:         true,
		RestampState:    indexer.SlugRestampFailed,
		WorkOutstanding: retrackWork,
	}
	recoveringOnlyRow := repoStatus{
		Name:            "gamma",
		Indexed:         true,
		WorkOutstanding: retrackWork,
	}

	assert.Equal(t, "restamping", freshnessCell(restampingRow, false),
		"re-stamp in progress must win over the re-track work_outstanding record it created")
	assert.Equal(t, "restamp failed", freshnessCell(failedRow, false),
		"exhausted re-stamp must win over the re-track work_outstanding record")
	assert.Equal(t, "recovering", freshnessCell(recoveringOnlyRow, false),
		"an ordinary interrupted re-track without restamp state still renders recovering")

	var summary bytes.Buffer
	emitReposSummary(&summary, []repoStatus{restampingRow, failedRow, recoveringOnlyRow})
	got := summary.String()
	assert.Contains(t, got, "1 restamping", "summary must count restamping row under restamping: %q", got)
	assert.Contains(t, got, "1 restamp failed", "summary must count failed row under restamp failed: %q", got)
	assert.Contains(t, got, "1 work outstanding", "summary must count only the non-restamp recovering row under work outstanding: %q", got)
}

// TestFetchDaemonRestampStatesUsesProbeNotStatus proves B2: fetchDaemonRestampStates
// queries ControlProbe (never ControlStatus) so a slow status aggregate under
// indexing load never causes a timeout fallback to "fresh", degrades cleanly on
// a daemon that predates probe, and isolates prefix-collision losers by path.
func TestFetchDaemonRestampStatesUsesProbeNotStatus(t *testing.T) {
	ownerPath := filepath.Join(t.TempDir(), "one", "app")
	loserPath := filepath.Join(t.TempDir(), "two", "app")

	t.Run("reads probe without touching slow status", func(t *testing.T) {
		stub := startRoutingStubDaemon(t, nil, true, 2*time.Second)
		stub.setProbeRepos([]daemon.ProbeRepo{
			{Prefix: "app", Path: ownerPath, State: daemon.RepoStateReady, RestampState: indexer.SlugRestampPending},
			{Prefix: "app", Path: loserPath, State: daemon.RepoStatePrefixCollision},
		})

		started := time.Now()
		states := fetchDaemonRestampStates()
		elapsed := time.Since(started)

		assert.Equal(t, []string{daemon.ControlProbe}, stub.askedKinds(),
			"gortex repos must query ControlProbe, never ControlStatus")
		assert.Less(t, elapsed, 400*time.Millisecond,
			"probe must answer quickly even when ControlStatus is delayed (took %s)", elapsed)

		owner := describeRepo(nil, states, 2, config.RepoEntry{Path: ownerPath})
		loser := describeRepo(nil, states, 2, config.RepoEntry{Path: loserPath})
		assert.Equal(t, indexer.SlugRestampPending, owner.RestampState)
		assert.Empty(t, loser.RestampState, "prefix-collision loser must not inherit owner's restamp state")
	})

	t.Run("best-effort fallback when daemon lacks probe", func(t *testing.T) {
		stub := startRoutingStubDaemon(t, nil, false, 2*time.Second)
		started := time.Now()
		states := fetchDaemonRestampStates()
		elapsed := time.Since(started)

		assert.Nil(t, states)
		assert.Equal(t, []string{daemon.ControlProbe}, stub.askedKinds(),
			"older daemon without probe must not trigger a slow ControlStatus fallback")
		assert.Less(t, elapsed, 400*time.Millisecond)
	})
}
