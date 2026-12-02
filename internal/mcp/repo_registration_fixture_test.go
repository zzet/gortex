package mcp

import (
	"context"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

// registerMCPFixtureRepos uses the daemon's registration and shared deferred
// stages. Cross-repository queries need all roots published before resolution
// and contract matching; independent TrackRepo calls do not establish that
// boundary. These fixtures start empty and have no concurrent lifecycle writer.
func registerMCPFixtureRepos(t *testing.T, mi *indexer.MultiIndexer, cm *config.ConfigManager) {
	t.Helper()
	ctx := context.Background()
	mi.BeginParallelBatch()
	defer mi.ResetBatch()
	pinFixtureRepoSlugs(cm.Global())
	entries := cm.ActiveRepos()
	mi.ExpectRepos(entries)
	var prefixes []string
	for _, entry := range mi.ResolveConfiguredRepos(ctx, entries) {
		mi.StartRepoLoad(entry.Path)
		result, err := mi.TrackRepoCtx(ctx, entry)
		mi.FinishRepoLoad(entry.Path, err)
		require.NoError(t, err)
		prefixes = append(prefixes, result.RepoPrefix)
	}
	require.NoError(t, mi.RunPreEnrichResolve(ctx, nil, nil))
	mi.RunDeferredPassesAllResult(ctx)
	mi.ReconcileContractEdges()
	// SQLite query fixtures also need their durable resolved-reference sidecar
	// after the shared resolution, rather than after each individual root.
	if rebuilder, ok := mi.Graph().(graph.RefFactsRebuilder); ok {
		sort.Strings(prefixes)
		require.NoError(t, rebuilder.RebuildRefFactsForRepos(prefixes))
	}
	mi.EndBatch()
}

// pinFixtureRepoSlugs moves each fixture repo's .gortex.yaml workspace,
// project and cross_workspace_deps into its global-config entry. Repositories
// are co-located by operator config only, so fixtures that pair repos through a
// shared repo-local name pin it there.
func pinFixtureRepoSlugs(gc *config.GlobalConfig) {
	pin := func(entries []config.RepoEntry) {
		for i := range entries {
			cfg, err := config.ParseWorkspaceFile(filepath.Join(entries[i].Path, ".gortex.yaml"))
			if err != nil {
				continue
			}
			if entries[i].Workspace == "" {
				entries[i].Workspace = cfg.Workspace
			}
			if entries[i].Project == "" {
				entries[i].Project = cfg.Project
			}
			if len(entries[i].CrossWorkspaceDeps) == 0 {
				entries[i].CrossWorkspaceDeps = cfg.CrossWorkspaceDeps
			}
		}
	}
	repos := gc.ReposSnapshot()
	pin(repos)
	for _, p := range gc.Projects {
		pin(p.Repos)
	}
	// Publish the pinned entries (and the project entries edited in place)
	// to the config's lock-free readers.
	gc.ReplaceRepos(repos)
}
