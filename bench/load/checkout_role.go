package main

import "path/filepath"

// Linked-worktree cells compare a worktree's latency with the primary's in
// the same run, so their reports split by the checkout a session runs in.
const (
	checkoutRolePrimary  = "primary"
	checkoutRoleWorktree = "worktree"
)

// The first private repository is the primary checkout; every other one in a
// worktree cell is a linked worktree of it. Keys are cleaned session CWDs.
func checkoutRoles(repos []privateRepo) map[string]string {
	roles := make(map[string]string, len(repos))
	for i, repo := range repos {
		role := checkoutRoleWorktree
		if i == 0 {
			role = checkoutRolePrimary
		}
		roles[filepath.Clean(repo.Path)] = role
	}
	return roles
}

// Workload tool metrics per checkout role. An attempt whose session CWD is
// not one of the cell's checkouts is left out of the split (it still counts
// in the phase's tools). Nil when nothing could be attributed.
func summarizeByCheckoutRole(attempts []Attempt, seconds float64, roles map[string]string) map[string]map[string]ToolMetrics {
	byRole := map[string][]Attempt{}
	for _, a := range attempts {
		if a.CWD == "" {
			continue
		}
		if role, ok := roles[filepath.Clean(a.CWD)]; ok {
			byRole[role] = append(byRole[role], a)
		}
	}
	var out map[string]map[string]ToolMetrics
	for role, rows := range byRole {
		if tools := summarize(rows, seconds, "workload"); len(tools) > 0 {
			if out == nil {
				out = make(map[string]map[string]ToolMetrics, len(byRole))
			}
			out[role] = tools
		}
	}
	return out
}

// Edit-probe summaries per checkout role for a routed linked-worktree plan:
// the first route is the primary, the others its linked worktrees. Other
// plans (one checkout, six repositories) have no checkout roles: nil.
func summarizeEditProbeByCheckoutRole(plan editProbePlan, records []editProbeRecord, seed int64) map[string]*editProbeSummary {
	if plan.LinkedWorktrees == 0 || len(plan.Routes) == 0 {
		return nil
	}
	roles := make(map[string]string, len(plan.Routes))
	for i, route := range plan.Routes {
		roles[route.ID] = checkoutRoleWorktree
		if i == 0 {
			roles[route.ID] = checkoutRolePrimary
		}
	}
	byRole := map[string][]editProbeRecord{}
	for _, record := range records {
		if role, ok := roles[record.Route]; ok {
			byRole[role] = append(byRole[role], record)
		}
	}
	var out map[string]*editProbeSummary
	for role, rows := range byRole {
		if out == nil {
			out = make(map[string]*editProbeSummary, len(byRole))
		}
		out[role] = summarizeEditProbe(rows, seed)
	}
	return out
}
