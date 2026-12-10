package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Linked-worktree read cells report each tool's latency for the primary
// checkout and for the linked worktrees apart, keyed by the session's checkout.
func TestWorktreeReadToolsSplitByCheckoutRole(t *testing.T) {
	roles := checkoutRoles([]privateRepo{{Path: "/run/primary"}, {Path: "/run/wt-1"}, {Path: "/run/wt-2/"}})
	attempts := []Attempt{
		{Tool: "read.source", Role: "workload", CWD: "/run/primary", Outcome: "success", LogicalMS: 10},
		{Tool: "read.source", Role: "workload", CWD: "/run/primary", Outcome: "success", LogicalMS: 20},
		{Tool: "read.source", Role: "workload", CWD: "/run/wt-1", Outcome: "success", LogicalMS: 40},
		{Tool: "read.source", Role: "workload", CWD: "/run/wt-2", Outcome: "success", LogicalMS: 80},
		{Tool: "read.source", Role: "workload", CWD: "/run/wt-2", Outcome: "busy"},
		{Tool: "search.text", Role: "workload", CWD: "/run/wt-1", Outcome: "success", LogicalMS: 5},
		// Neither a checkout session nor workload: never attributed.
		{Tool: "read.source", Role: "workload", CWD: "/elsewhere", Outcome: "success", LogicalMS: 1000},
		{Tool: "read.source", Role: "workload", Outcome: "success", LogicalMS: 1000},
		{Tool: "search.symbols", Role: "probe", CWD: "/run/primary", Outcome: "success", LogicalMS: 7},
	}
	split := summarizeByCheckoutRole(attempts, 10, roles)
	require.Len(t, split, 2)

	primary := split["primary"]
	require.Len(t, primary, 1, "a tool only the worktrees called has no primary row")
	require.Equal(t, 2, primary["read.source"].Successes)
	require.Equal(t, 20.0, *primary["read.source"].Latency.Max.Value)

	worktree := split["worktree"]
	require.Equal(t, 2, worktree["read.source"].Successes)
	require.Equal(t, 1, worktree["read.source"].BusyRefusals)
	require.Equal(t, 40.0, *worktree["read.source"].Latency.P50.Value)
	require.Equal(t, 80.0, *worktree["read.source"].Latency.Max.Value)
	require.Equal(t, 1, worktree["search.text"].Successes)

	require.Nil(t, summarizeByCheckoutRole(attempts, 10, nil), "no checkout roles, no split")
	require.Nil(t, summarizeByCheckoutRole(attempts[6:8], 10, roles), "nothing attributable, no split")
}

// Routed linked-worktree edit cells summarize the primary route's edits and
// the linked routes' edits apart; other cells carry no split.
func TestLinkedEditProbeSummarySplitByCheckoutRole(t *testing.T) {
	record := func(route string, ack float64) editProbeRecord {
		return editProbeRecord{Route: route, Outcome: "complete", Ack: measured(ack, "ms"), Readback: measured(ack*2, "ms")}
	}
	records := []editProbeRecord{record("gortex", 100), record("linked-1", 300), record("gortex", 120), record("linked-2", 500), record("linked-1", 400)}
	linked := editProbePlan{LinkedWorktrees: 2, Routes: []editProbeRoute{{ID: "gortex"}, {ID: "linked-1"}, {ID: "linked-2"}}}

	split := summarizeEditProbeByCheckoutRole(linked, records, 1)
	require.Len(t, split, 2)
	require.Equal(t, 2, split["primary"].Offered)
	require.Equal(t, 120.0, *split["primary"].Measures["t_ack_ms"].Max.Value)
	require.Equal(t, 3, split["worktree"].Offered)
	require.Equal(t, 400.0, *split["worktree"].Measures["t_ack_ms"].P50.Value)
	require.Equal(t, 1000.0, *split["worktree"].Measures["t_readback_ms"].Max.Value)

	sixRepos := editProbePlan{Routes: []editProbeRoute{{ID: "a"}, {ID: "b"}}}
	require.Nil(t, summarizeEditProbeByCheckoutRole(sixRepos, records, 1), "six-repository routes are not checkout roles")
	require.Nil(t, summarizeEditProbeByCheckoutRole(editProbePlan{}, records, 1), "single-checkout cells have no split")
}
