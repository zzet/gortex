package indexer

import "context"

// reindexUnderLane gives a direct fixture invocation the same batch admission
// and stable repository lane that ContractStuckRepair.pass owns in production.
// realReindex itself is a raw executor whose caller must already own that lane.
func (f *contractRepairFixture) reindexUnderLane(ctx context.Context, repo string, paths []string) error {
	return f.mi.repositoryMutationCoordinator(repo).runExclusive(ctx, func() error {
		return f.r.realReindex(withHeldRepositoryLanes(ctx, []string{repo}), repo, paths)
	})
}
