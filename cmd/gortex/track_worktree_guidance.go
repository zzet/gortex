package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

var (
	trackDaemonRunningFn = daemon.IsRunning
	trackFamilyProbeFn   = probeTrackFamilyRoots
	trackExplainViewFn   = explainTrackWorktree
)

// refuseAutomaticWorktree runs before config mutation or any track RPC. The
// only daemon contacts are best-effort read-only identity/explanation probes,
// and only when a daemon already runs. It never autostarts one.
func refuseAutomaticWorktree(w io.Writer, target string, gc *config.GlobalConfig) bool {
	info := indexer.ResolveWorktree(target)
	if trackAsWorktree || !info.IsWorktree {
		return false
	}
	roots := gc.ConfiguredRepoRoots()
	knownTarget := gc.FindRepoByPath(target) != nil
	family := agents.LinkedWorktreeFamily(target, roots)
	running := trackDaemonRunningFn()
	if family == "" && running {
		// Registered-only families can exist after an external config edit.
		// Read identity, never counts or a graph, before choosing the remedy.
		if registered, err := trackFamilyProbeFn(); err == nil {
			for _, root := range registered {
				knownTarget = knownTarget || pathkey.SamePathIdentity(pathkey.CanonicalExistingRoot(root), target)
			}
			family = agents.LinkedWorktreeFamily(target, agents.FamilyRepoRoots(registered, roots))
		}
	}
	if family == "" {
		if !knownTarget {
			if pathkey.SamePathIdentity(info.MainRepoPath, target) {
				// A bare repository's family has no main checkout to point at.
				fmt.Fprintf(w, "%s will become this Git family's tracked primary checkout (its repository is bare, so there is no main checkout). Prefer the worktree on the default branch.\n", target)
			} else {
				fmt.Fprintf(w, "%s will become this Git family's tracked primary checkout. Prefer tracking the default-branch checkout instead (main checkout: %s).\n", target, info.MainRepoPath)
			}
		}
		return false
	}
	fmt.Fprintln(w, agents.LinkedWorktreeTrackRefusal(target, family, "--as-worktree"))
	if running {
		if raw, err := trackExplainViewFn(target); err == nil {
			var view viewBindingPayload
			if json.Unmarshal(raw, &view) == nil {
				route := "none"
				if view.Route != nil {
					route = view.Route.State
				}
				fmt.Fprintln(w, agents.ExplainViewSummary(view.CheckoutState, view.EffectiveMode, route, view.Reason))
			}
		} else {
			fmt.Fprintf(w, "explain-view is currently unavailable: %v\n", err)
		}
	}
	return true
}

func probeTrackFamilyRoots() ([]string, error) {
	client, err := daemon.Dial(daemon.Handshake{Mode: daemon.ModeControl, ClientName: "cli-track-guidance"})
	if err != nil {
		return nil, err
	}
	defer client.Close()
	response, err := client.ControlWithTimeout(daemon.ControlProbe, nil, daemonRoutingProbeTimeout)
	if err != nil {
		return nil, err
	}
	if !response.OK {
		return nil, fmt.Errorf("daemon identity probe unavailable: %s", response.ErrorCode)
	}
	var probe daemon.ProbeResponse
	if err := json.Unmarshal(response.Result, &probe); err != nil {
		return nil, err
	}
	var roots []string
	for _, repo := range probe.TrackedRepos {
		roots = append(roots, repo.Path)
	}
	return roots, nil
}

func explainTrackWorktree(path string) (json.RawMessage, error) {
	// An unbound CWD is deliberate for this metadata-only diagnostic, just as
	// checkoutsRelayPath avoids binding to the checkout being explained.
	client, err := daemon.Dial(daemon.Handshake{Mode: daemon.ModeMCP, ClientName: "cli-track-guidance", Tools: cliLegacyToolSurface, ToolsMode: cliLegacyToolMode, Role: daemon.RoleOperator})
	if err != nil {
		return nil, err
	}
	defer client.Close()
	if err := client.Conn.SetDeadline(time.Now().Add(daemonRoutingProbeTimeout)); err != nil {
		return nil, err
	}
	executor := &daemonExecutor{client: client, pinJSONDefault: true}
	return executor.CallTool(context.Background(), "explain_view", map[string]any{"path": path})
}
