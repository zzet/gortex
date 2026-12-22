package resolver

import (
	"context"
	"iter"

	"github.com/zzet/gortex/internal/graph"
)

// ReadPassInputs reads what a pass over one repository lists in full before it
// binds anything: the dependency contracts, the files of the directory index
// and the Go package inventory with its manifests. A pass lists them again
// each time, in tens of milliseconds while the store's pages are in memory and
// in over a second when they are not. Read once ahead of the first save, the
// disk reads happen without the repository lane. Nothing is kept here.
//
// It takes no resolver lock and may run beside a pass.
func (r *Resolver) ReadPassInputs(ctx context.Context, repoPrefix string) error {
	repo := []string{repoPrefix}
	if err := drainInput(ctx, graph.RepoNodeIdentitiesSeq(r.graph, repo, graph.KindContract)); err != nil {
		return err
	}
	if err := drainInput(ctx, graph.FileNodeIdentitiesSeq(r.graph, repo)); err != nil {
		return err
	}
	if r.goPackageOwnershipFactory == nil {
		return nil
	}
	_, err := r.goPackageOwnershipFactory(ctx, repo, r.goPackageFiles(repo))
	return err
}

func drainInput[T any](ctx context.Context, rows iter.Seq[T]) error {
	for range rows {
		if ctx.Err() != nil {
			break
		}
	}
	return ctx.Err()
}
