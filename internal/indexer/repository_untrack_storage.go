package indexer

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
)

// repositoryPayloadSQLite keeps the checked projections and atomic writes on
// the same SQLite handle, including callers that decorate the native store.
type repositoryPayloadSQLite interface {
	ViewGeneration() int64
	PayloadInputRevisionContext(context.Context) (store_sqlite.PayloadInputRevision, error)
	PurgeRepoWithRestubsContext(context.Context, string, store_sqlite.PayloadInputRevision, [][]graph.EdgeReindex) (bool, error)
	PurgeUncatalogedRepoWithRestubsContext(context.Context, string, store_sqlite.PayloadInputRevision, [][]graph.EdgeReindex) (bool, error)
	RepoFilePathsContext(context.Context, string, string, []string, []string) ([]string, error)
	RepoNodeIDsByKindsContext(context.Context, []string, []graph.NodeKind) ([]string, error)
	GetInEdgeIdentitiesByNodeIDsContext(context.Context, []string) (map[string][]graph.EdgeIdentity, error)
	GetInEdgesByNodeIDsWithMetaContext(context.Context, []string, int) (map[string][]*graph.Edge, bool, error)
	GetEdgeCandidatesErr(context.Context, []graph.EdgeEndpoint, []graph.EdgeSite) (graph.EdgeCandidateSet, error)
	GetNodeContext(context.Context, string) (*graph.Node, error)
	GetNodesByIDsContext(context.Context, []string) (map[string]*graph.Node, error)
}

// repositoryUntrackRestubs uses the existing Go/npm selection over checked
// SQLite reads. It has no underlying graph.Store writer: only the explicitly
// implemented operations below are valid during planning. With a target, it
// writes each batch there at once instead of keeping it for the purge.
type repositoryUntrackRestubs struct {
	graph.Store
	sqlite    repositoryPayloadSQLite
	target    graph.Store
	ctx       context.Context
	batches   [][]graph.EdgeReindex
	parkedNpm map[graph.EdgeIdentity]struct{}
	err       error
}

func (r *repositoryUntrackRestubs) RepoFilePaths(repo, workspace string, languages, extensions []string) []string {
	if r.err != nil {
		return nil
	}
	paths, err := r.sqlite.RepoFilePathsContext(r.ctx, repo, workspace, languages, extensions)
	r.err = err
	return paths
}

func (r *repositoryUntrackRestubs) RepoNodeIdentitiesSeq(repos []string, kinds ...graph.NodeKind) iter.Seq[graph.RepoNodeIdentity] {
	return func(yield func(graph.RepoNodeIdentity) bool) {
		if r.err != nil {
			return
		}
		if len(repos) != 1 {
			r.err = fmt.Errorf("repository removal requires one exact target prefix")
			return
		}
		// Keep the existing kind-then-ID order for bounded reindex batches.
		for _, kind := range kinds {
			if r.err != nil {
				return
			}
			ids, err := r.sqlite.RepoNodeIDsByKindsContext(r.ctx, repos, []graph.NodeKind{kind})
			if err != nil {
				r.err = err
				return
			}
			for _, id := range ids {
				if r.err != nil {
					return
				}
				if r.err = r.ctx.Err(); r.err != nil || !yield(graph.RepoNodeIdentity{ID: id, RepoPrefix: repos[0]}) {
					return
				}
			}
		}
	}
}

func (r *repositoryUntrackRestubs) GetInEdgeIdentitiesByNodeIDs(ids []string) map[string][]graph.EdgeIdentity {
	if r.err != nil {
		return nil
	}
	identities, err := r.sqlite.GetInEdgeIdentitiesByNodeIDsContext(r.ctx, ids)
	r.err = err
	if len(r.parkedNpm) > 0 {
		// The npm pass runs first; what it parked is not parked again while
		// both passes read the precommit graph.
		for target, incoming := range identities {
			identities[target] = slices.DeleteFunc(incoming, func(edge graph.EdgeIdentity) bool {
				_, parked := r.parkedNpm[edge]
				return parked
			})
		}
	}
	return identities
}

func (r *repositoryUntrackRestubs) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	if r.err != nil {
		return nil
	}
	// The restub walks already bound target IDs per batch. Do not truncate a
	// target's incoming edges: a missing edge could otherwise be purged.
	edges, truncated, err := r.sqlite.GetInEdgesByNodeIDsWithMetaContext(r.ctx, ids, math.MaxInt-1)
	r.err = err
	if r.err == nil && truncated {
		r.err = fmt.Errorf("repository removal incoming edge projection is incomplete")
	}
	return edges
}

func (r *repositoryUntrackRestubs) GetEdgeCandidates(endpoints []graph.EdgeEndpoint, sites []graph.EdgeSite) graph.EdgeCandidateSet {
	if r.err != nil {
		return graph.EdgeCandidateSet{}
	}
	candidates, err := r.sqlite.GetEdgeCandidatesErr(r.ctx, endpoints, sites)
	r.err = err
	return candidates
}

func (r *repositoryUntrackRestubs) GetNode(id string) *graph.Node {
	if r.err != nil {
		return nil
	}
	node, err := r.sqlite.GetNodeContext(r.ctx, id)
	r.err = err
	return node
}

func (r *repositoryUntrackRestubs) GetNodesByIDs(ids []string) map[string]*graph.Node {
	if r.err != nil {
		return nil
	}
	nodes, err := r.sqlite.GetNodesByIDsContext(r.ctx, ids)
	r.err = err
	return nodes
}

func (r *repositoryUntrackRestubs) ReindexEdges(batch []graph.EdgeReindex) {
	if r.err != nil || len(batch) == 0 {
		return
	}
	if r.target == nil {
		r.batches = append(r.batches, batch)
		return
	}
	if store, ok := r.target.(interface {
		ReindexEdgesApplied([]graph.EdgeReindex) bool
	}); !ok {
		r.target.ReindexEdges(batch)
	} else if !store.ReindexEdgesApplied(batch) {
		r.err = resolver.ErrReindexWriteRefused
	}
}

func (r *repositoryUntrackRestubs) RemoveEdgesExact(edges []*graph.Edge) int {
	// A whole-provider restub only selects targets that the purge deletes.
	// Its obsolete parallels are incident to those targets and the purge
	// removes them. A separate exact removal implies a different plan.
	if r.err == nil && len(edges) > 0 {
		r.err = fmt.Errorf("repository removal found an edge outside its target deletion")
	}
	return 0
}

func purgeSQLiteRepositoryPayload(ctx context.Context, store repositoryPayloadSQLite, prefix string, uncataloged bool) (parked []graph.EdgeIdentity, committed bool, err error) {
	commit := store.PurgeRepoWithRestubsContext
	if uncataloged {
		commit = store.PurgeUncatalogedRepoWithRestubsContext
	}
	return replaceSQLiteRepositoryPayload(ctx, store, prefix, commit)
}

func unfilteredPayloadSQLite(store repositoryPayloadSQLite, prefix string) repositoryPayloadSQLite {
	if store == nil || !graph.IsRepoWithdrawn(store, prefix) {
		return store
	}
	if u, ok := store.(interface{ Unfiltered() *store_sqlite.Store }); ok {
		if raw := u.Unfiltered(); raw != nil {
			return raw
		}
	}
	if u, ok := store.(graph.UnfilteredStoreReader); ok {
		if raw, ok := u.UnfilteredStore().(repositoryPayloadSQLite); ok && raw != nil {
			return raw
		}
	}
	return store
}

// Park surviving consumers in the same transaction that replaces their provider's payload.
func replaceSQLiteRepositoryPayload(ctx context.Context, store repositoryPayloadSQLite, prefix string, commit func(context.Context, string, store_sqlite.PayloadInputRevision, [][]graph.EdgeReindex) (bool, error)) (parked []graph.EdgeIdentity, committed bool, err error) {
	witness, err := store.PayloadInputRevisionContext(ctx)
	if err != nil {
		return nil, false, err
	}
	plan := &repositoryUntrackRestubs{sqlite: unfilteredPayloadSQLite(store, prefix), ctx: ctx}
	if err := errors.Join(restubTrackedNpmRepoIncoming(plan, prefix), plan.err); err != nil {
		return nil, false, fmt.Errorf("plan surviving npm references: %w", err)
	}
	if len(plan.batches) > 0 {
		plan.parkedNpm = make(map[graph.EdgeIdentity]struct{})
		for _, batch := range plan.batches {
			for _, reindex := range batch {
				old := graph.EdgeIdentityFor(reindex.Edge)
				old.To = reindex.OldTo
				plan.parkedNpm[old] = struct{}{}
			}
		}
	}
	parked, err = parkRepoIncoming(plan, prefix)
	if err != nil {
		return nil, false, fmt.Errorf("plan surviving references: %w", err)
	}
	committed, err = commit(ctx, prefix, witness, plan.batches)
	if !committed {
		return nil, false, err
	}
	return parked, true, err
}
