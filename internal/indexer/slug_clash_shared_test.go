package indexer

import (
	"path/filepath"

	"github.com/zzet/gortex/internal/config"
)

// pinRepoYAMLSlugs moves each repo's .gortex.yaml workspace/project into its
// global-config entry. Repositories are co-located by operator config only, so
// fixtures that pair repos through a shared name must pin it there.
func pinRepoYAMLSlugs(gc *config.GlobalConfig) {
	for i := range gc.Repos {
		cfg, err := config.ParseWorkspaceFile(filepath.Join(gc.Repos[i].Path, ".gortex.yaml"))
		if err != nil {
			continue
		}
		if gc.Repos[i].Workspace == "" {
			gc.Repos[i].Workspace = cfg.Workspace
		}
		if gc.Repos[i].Project == "" {
			gc.Repos[i].Project = cfg.Project
		}
		if len(gc.Repos[i].CrossWorkspaceDeps) == 0 {
			gc.Repos[i].CrossWorkspaceDeps = cfg.CrossWorkspaceDeps
		}
	}
	// Publish the in-place edits to the config's lock-free readers.
	gc.ReplaceRepos(gc.Repos)
}
