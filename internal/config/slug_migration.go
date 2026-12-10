package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/textsafe"
)

// PinSharedRepoLocalSlugs is the one-time migration that keeps existing
// co-location working now that a repo-local workspace / project name cannot
// join a name another repository already uses, and that cross_workspace_deps
// are operator-only. On the first start it writes, into each configured repo's
// global-config entry:
//   - a workspace / project name that the repo claims in its own .gortex.yaml
//     and that at least one other configured repo also uses, and
//   - the cross_workspace_deps the repo declares in its own .gortex.yaml.
//
// Completion is recorded in markerPath, a file in the daemon state directory,
// not in the user's config, so a start that has nothing to pin never rewrites
// ~/.gortex/config.yaml. The config is saved only when something was pinned.
// The pass is idempotent and never drops an entry; if the save fails it logs
// and returns without writing the marker, so the next start retries (the pins
// stay in memory for this run). A rerun after the marker was lost pins only the
// repo that holds a shared name today (the first by config order, or an entry
// already pinned to it), never a repo that arrived later, and never
// cross_workspace_deps. A workspace name an operator-configured remote hosts is
// pinned the same way even when only one repo claims it, so existing routing
// keeps working.
// It returns the "repo kind=name" lines pinned.
func PinSharedRepoLocalSlugs(gc *GlobalConfig, markerPath string, hostsRemote func(string) bool, logger *zap.Logger) []string {
	if gc == nil {
		return nil
	}
	if markerPath != "" {
		if _, err := os.Stat(markerPath); err == nil {
			return nil
		}
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	globalConfigMu.Lock()
	var entries []*RepoEntry
	for i := range gc.Repos {
		entries = append(entries, &gc.Repos[i])
	}
	for _, name := range sortedProjectNames(gc) {
		proj := gc.Projects[name]
		for i := range proj.Repos {
			entries = append(entries, &proj.Repos[i])
		}
	}
	type claim struct {
		entry    *RepoEntry
		label    string
		ws, proj string // names in force before the migration
		localWS  string
		localP   string
		deps     []CrossWorkspaceDep
	}
	claims := make([]claim, 0, len(entries))
	rerun := false
	for _, e := range entries {
		c := claim{entry: e, label: ResolvePrefix(*e)}
		if cfg, err := ParseWorkspaceFile(filepath.Join(e.Path, ".gortex.yaml")); err == nil {
			c.localWS, c.localP, c.deps = cfg.Workspace, cfg.Project, cfg.CrossWorkspaceDeps
		}
		if (e.Workspace != "" && e.Workspace == c.localWS) || (e.Project != "" && e.Project == c.localP) {
			rerun = true
		}
		c.ws, c.proj = firstNonEmpty(e.Workspace, c.localWS, c.label), firstNonEmpty(e.Project, c.localP, c.label)
		claims = append(claims, c)
	}
	byWS, byProj := map[string]int{}, map[string]int{}
	for _, c := range claims {
		byWS[c.ws]++
		byProj[c.proj]++
	}
	var pinned, skipped []string
	// pinnable decides whether the claim may be pinned under the first-run or
	// rerun rule; held tracks names already owned by an earlier entry.
	heldWS, heldProj := map[string]bool{}, map[string]bool{}
	for _, c := range claims {
		if c.entry.Workspace != "" {
			heldWS[c.entry.Workspace] = true
		}
		if c.entry.Project != "" {
			heldProj[c.entry.Project] = true
		}
	}
	pin := func(name string, count int, held map[string]bool, current *string, label, kind string) {
		shared := count >= 2 || (kind == "workspace" && hostsRemote != nil && hostsRemote(name))
		if *current != "" || name == "" || !shared {
			return
		}
		if rerun && held[name] {
			return
		}
		if !ValidSlug(name) && textsafe.InlineLabel(name, 200) != name {
			skipped = append(skipped, fmt.Sprintf("%s %s", label, kind))
			return
		}
		*current = name
		held[name] = true
		pinned = append(pinned, fmt.Sprintf("%s %s=%s", label, kind, name))
	}
	for _, c := range claims {
		pin(c.localWS, byWS[c.ws], heldWS, &c.entry.Workspace, c.label, "workspace")
		pin(c.localP, byProj[c.proj], heldProj, &c.entry.Project, c.label, "project")
		if !rerun && len(c.entry.CrossWorkspaceDeps) == 0 {
			var keep []CrossWorkspaceDep
			for _, d := range c.deps {
				if d.Workspace != "" && textsafe.InlineLabel(d.Workspace, 200) == d.Workspace {
					keep = append(keep, d)
				}
			}
			if len(keep) > 0 {
				c.entry.CrossWorkspaceDeps = keep
				pinned = append(pinned, fmt.Sprintf("%s cross_workspace_deps=%d", c.label, len(keep)))
			}
		}
	}
	var saveErr error
	if len(pinned) > 0 {
		gc.repoRevision++
		gc.publishRepoViewLocked()
		if gc.configPathLocked() != "" {
			saveErr = saveGlobalConfigLocked(gc)
			if saveErr == nil {
				gc.publishRepoViewLocked()
			}
		}
	}
	globalConfigMu.Unlock()
	sort.Strings(pinned)
	if len(pinned) > 0 {
		logger.Info("pinned repo-local workspace/project names and cross_workspace_deps of existing repositories into the global config so they keep working",
			zap.Strings("pinned", pinned))
	}
	if len(skipped) > 0 {
		logger.Warn("shared repo-local names that are not plain text were not pinned; those repos use their default names",
			zap.Strings("skipped", skipped))
	}
	if saveErr != nil {
		logger.Warn("could not persist the workspace/project name pinning; it applies for this run and is retried on the next start",
			zap.Error(saveErr))
		return pinned
	}
	if markerPath != "" {
		if err := os.MkdirAll(filepath.Dir(markerPath), 0o755); err == nil {
			if err := os.WriteFile(markerPath, []byte("done\n"), 0o644); err != nil {
				logger.Warn("could not write the pinning marker; the pass is idempotent and will rerun", zap.Error(err))
			}
		}
	}
	return pinned
}

func sortedProjectNames(gc *GlobalConfig) []string {
	names := make([]string, 0, len(gc.Projects))
	for n := range gc.Projects {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// SlugPinningMarkerPath is the marker file for the pinning pass: a separate
// file next to the global config, so the config itself is not touched.
func SlugPinningMarkerPath(gc *GlobalConfig) string {
	if gc == nil || gc.ConfigPath() == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(gc.ConfigPath()), ".repo-slug-pinning.done")
}
