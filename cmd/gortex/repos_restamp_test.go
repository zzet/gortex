package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A repository whose freshness row matches HEAD but whose re-stamp after a
// workspace change is running, or gave up, is not fresh: `gortex repos`
// reads the durable re-stamp record from the store, with no daemon, and
// shows it in FRESHNESS and under work_outstanding.
func TestRunRepos_ShowsRestampInFreshness(t *testing.T) {
	base := t.TempDir()
	dirs := map[string]string{}
	heads := map[string]string{}
	for _, name := range []string{"alpha", "beta", "gamma"} {
		dirs[name] = filepath.Join(base, name)
		heads[name] = gitInitRepo(t, dirs[name])
	}
	reposTestEnv(t, []config.RepoEntry{
		{Path: dirs["alpha"], Name: "alpha"},
		{Path: dirs["beta"], Name: "beta"},
		{Path: dirs["gamma"], Name: "gamma"},
	})
	indexedAt := time.Now().Add(-time.Minute).Truncate(time.Second)
	for name, head := range heads {
		seedIndexState(t, name, head, false, indexedAt)
	}
	st, err := store_sqlite.Open(reposBackendPath)
	require.NoError(t, err)
	require.NoError(t, st.BeginRepoWork(graph.RepoWork{RepoPrefix: "alpha", Kind: graph.RepoWorkRestamp,
		Phase: graph.RestampPhaseRunning}))
	require.NoError(t, st.BeginRepoWork(graph.RepoWork{RepoPrefix: "beta", Kind: graph.RepoWorkRestamp,
		Phase: graph.RestampPhaseFailed}))
	require.NoError(t, st.Close())

	reposJSON = true
	t.Cleanup(func() { reposJSON = false })
	cmd, buf := newReposCmd()
	require.NoError(t, runRepos(cmd, nil))
	var got []repoStatus
	require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
	byName := map[string]repoStatus{}
	for _, e := range got {
		byName[e.Name] = e
	}
	for name, phase := range map[string]string{"alpha": graph.RestampPhaseRunning, "beta": graph.RestampPhaseFailed} {
		e := byName[name]
		assert.False(t, e.Stale, "%s: its freshness row matches HEAD", name)
		require.Len(t, e.WorkOutstanding, 1, name)
		assert.Equal(t, string(graph.RepoWorkRestamp), e.WorkOutstanding[0].Kind, name)
		assert.Equal(t, phase, e.WorkOutstanding[0].Phase, name)
		assert.False(t, e.WorkOutstanding[0].RecoveryStopped, name)
	}
	assert.Empty(t, byName["gamma"].WorkOutstanding)

	reposJSON = false
	cmd, buf = newReposCmd()
	require.NoError(t, runRepos(cmd, nil))
	out := buf.String()
	assert.Contains(t, out, "restamping")
	assert.Contains(t, out, "restamp failed")
	assert.Equal(t, "restamping", freshnessCell(byName["alpha"], false))
	assert.Equal(t, "restamp failed", freshnessCell(byName["beta"], false))
	assert.Equal(t, "fresh", freshnessCell(byName["gamma"], false))
}

// The label picks the most serious record. A running re-stamp holds a
// re-track record of its own, so it reads restamping rather than recovering;
// a failed re-stamp needs the operator; a stopped recovery outranks both.
func TestWorkOutstandingLabelRanksRestamp(t *testing.T) {
	retrack := daemon.WorkOutstandingStatus{Kind: string(graph.RepoWorkRetrack), Phase: graph.RetrackPhaseReplace}
	stopped := daemon.WorkOutstandingStatus{Kind: string(graph.RepoWorkRetrack), RecoveryStopped: true}
	passes := daemon.WorkOutstandingStatus{Kind: string(graph.RepoWorkDeferredPasses)}
	restamping := daemon.WorkOutstandingStatus{Kind: string(graph.RepoWorkRestamp), Phase: graph.RestampPhaseRunning}
	failed := daemon.WorkOutstandingStatus{Kind: string(graph.RepoWorkRestamp), Phase: graph.RestampPhaseFailed}

	for _, tc := range []struct {
		work      []daemon.WorkOutstandingStatus
		label     string
		needsUser bool
	}{
		{[]daemon.WorkOutstandingStatus{passes, restamping, retrack}, "restamping", false},
		{[]daemon.WorkOutstandingStatus{retrack, failed}, "restamp failed", true},
		{[]daemon.WorkOutstandingStatus{failed, stopped}, "recovery stopped", true},
		{[]daemon.WorkOutstandingStatus{passes, retrack}, "recovering", false},
	} {
		label, needsUser := workOutstandingLabel(tc.work)
		assert.Equal(t, tc.label, label)
		assert.Equal(t, tc.needsUser, needsUser, tc.label)
	}

	// A re-stamp record is never a stopped recovery, whatever its count.
	rows := daemon.WorkOutstandingFromRows([]graph.RepoWork{{RepoPrefix: "a", Kind: graph.RepoWorkRestamp,
		Phase: graph.RestampPhaseFailed, Attempts: graph.RepoWorkRecoveryLimit}}, nil)
	require.Len(t, rows, 1)
	assert.False(t, rows[0].RecoveryStopped)
	assert.Contains(t, rows[0].Summary, "failed")
}
