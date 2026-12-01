package config

import (
	"fmt"
	"path/filepath"
	"sort"

	"go.uber.org/zap"
)

// PinSharedRepoLocalSlugs is the one-time migration that keeps existing
// co-location working when repo-local workspace / project names stop being
// able to join an already-used name. On the first start with this version it
// finds every group of configured repos that currently share a name and writes
// that name into each claimant's own global-config entry, where it counts as an
// operator assignment. Repos tracked afterwards cannot join a name unless the
// operator config assigns it.
//
// It is idempotent (guarded by RepoSlugPinningMigrated) and never drops an
// entry: if the config cannot be saved it logs and carries on, and the pins
// stay in memory so a later save persists them with the marker; otherwise the
// next start runs the pass again. It returns the "repo kind=name" lines pinned.
func PinSharedRepoLocalSlugs(gc *GlobalConfig, logger *zap.Logger) []string {
	if gc == nil || gc.RepoSlugPinningMigrated {
		return nil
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
		entry         *RepoEntry
		label         string
		ws, proj      string // effective names before the migration
		localWS, locP string // repo-local claims (valid slugs only)
	}
	claims := make([]claim, 0, len(entries))
	for _, e := range entries {
		c := claim{entry: e, label: ResolvePrefix(*e)}
		if cfg, err := ParseWorkspaceFile(filepath.Join(e.Path, ".gortex.yaml")); err == nil {
			if ValidSlug(cfg.Workspace) {
				c.localWS = cfg.Workspace
			}
			if ValidSlug(cfg.Project) {
				c.locP = cfg.Project
			}
		}
		c.ws, c.proj = firstNonEmpty(e.Workspace, c.localWS, c.label), firstNonEmpty(e.Project, c.locP, c.label)
		claims = append(claims, c)
	}
	byWS, byProj := map[string]int{}, map[string]int{}
	for _, c := range claims {
		byWS[c.ws]++
		byProj[c.proj]++
	}
	var pinned []string
	for _, c := range claims {
		if c.entry.Workspace == "" && c.localWS != "" && byWS[c.ws] > 1 {
			c.entry.Workspace = c.localWS
			pinned = append(pinned, fmt.Sprintf("%s workspace=%s", c.label, c.localWS))
		}
		if c.entry.Project == "" && c.locP != "" && byProj[c.proj] > 1 {
			c.entry.Project = c.locP
			pinned = append(pinned, fmt.Sprintf("%s project=%s", c.label, c.locP))
		}
	}
	gc.RepoSlugPinningMigrated = true
	gc.repoRevision++
	var saveErr error
	if gc.ConfigPath() != "" {
		saveErr = saveGlobalConfigLocked(gc)
	}
	globalConfigMu.Unlock()
	sort.Strings(pinned)
	if len(pinned) > 0 {
		logger.Info("pinned repo-local workspace/project names shared by existing repositories into the global config so they keep co-locating",
			zap.Strings("pinned", pinned))
	}
	if saveErr != nil {
		logger.Warn("could not persist the workspace/project name pinning; it applies for this run and is retried on the next save or start",
			zap.Error(saveErr))
		if len(pinned) == 0 {
			// Nothing to keep; rerun on the next start rather than lose the marker's meaning.
			gc.RepoSlugPinningMigrated = false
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
