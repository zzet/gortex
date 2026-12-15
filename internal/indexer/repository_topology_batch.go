package indexer

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/reach"
)

type repositoryTopologyBatchContextKey struct{}

var errRepositoryTopologyBatchOwnerMismatch = errors.New("repository topology batch belongs to another MultiIndexer")

type repositoryTopologyBatch struct {
	owner   *MultiIndexer
	active  atomic.Bool
	changed atomic.Bool
	// writers orders repository teardown against the batch's own writers.
	// Each lane step of a batch member holds the read side; a teardown that
	// joins the batch holds the write side, so its removal never interleaves
	// with another repository's batch writes; the batch takes the write side
	// before it ends, so it never seals its generation under a teardown.
	writers sync.RWMutex
}

func repositoryTopologyBatchFromContext(ctx context.Context) *repositoryTopologyBatch {
	if ctx == nil {
		return nil
	}
	batch, _ := ctx.Value(repositoryTopologyBatchContextKey{}).(*repositoryTopologyBatch)
	return batch
}

func activeRepositoryTopologyBatch(ctx context.Context, owner *MultiIndexer) *repositoryTopologyBatch {
	batch := repositoryTopologyBatchFromContext(ctx)
	if batch == nil || owner == nil || batch.owner != owner || !batch.active.Load() {
		return nil
	}
	return batch
}

// RunRepositoryTopologyBatch owns one reachability-topology generation across
// a joined set of TrackRepoCtx and ReconcileRepoCtx calls. The callback must
// join every goroutine that receives batchCtx before returning; batchCtx must
// not escape. Ordinary mutation pipelines remain blocked at batch admission,
// before taking a repository lane, for the complete callback.
func (mi *MultiIndexer) RunRepositoryTopologyBatch(
	ctx context.Context,
	run func(batchCtx context.Context) error,
) error {
	if run == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if existing := repositoryTopologyBatchFromContext(ctx); existing != nil && existing.active.Load() {
		if existing.owner != mi {
			return errRepositoryTopologyBatchOwnerMismatch
		}
		return run(ctx)
	}

	// Hold the transition writer for the complete callback. Batch-aware
	// Track/Reconcile calls use their stable lane without re-entering this gate;
	// unmarked watcher, MCP, janitor, and global-pass mutations wait before any
	// lane acquisition and therefore cannot form a lane/topology lock cycle.
	mi.batchMutationGate.Lock()
	finishTopologyMutation := reach.BeginTopologyMutation(mi.graph)
	batch := &repositoryTopologyBatch{owner: mi}
	batch.active.Store(true)
	mi.topologyBatch.Store(batch)
	batchCtx := context.WithValue(ctx, repositoryTopologyBatchContextKey{}, batch)
	defer func() {
		batch.writers.Lock()
		batch.active.Store(false)
		mi.topologyBatch.CompareAndSwap(batch, nil)
		batch.writers.Unlock()
		finishTopologyMutation(batch.changed.Load())
		mi.batchMutationGate.Unlock()
	}()

	return run(batchCtx)
}

// admitRepositoryTeardown gives a repository teardown its batch and topology
// admission. Outside a topology batch that is the batch gate's read side and a
// topology writer of its own. A topology batch (the daemon's warmup load)
// holds the gate's write side until every repository has loaded, so a
// teardown waiting for it would wait for the whole warmup. It joins the
// batch's topology generation instead: its own lane is already drained and
// closed, it waits only for the batch steps other repositories have in
// flight, and the batch cannot end until the returned finish runs.
func (mi *MultiIndexer) admitRepositoryTeardown(ctx context.Context) (func(changed bool), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if mi.batchMutationGate.TryRLock() {
			finishTopology, err := reach.BeginTopologyMutationContext(ctx, mi.graph)
			if err != nil {
				mi.batchMutationGate.RUnlock()
				return nil, err
			}
			return func(changed bool) {
				finishTopology(changed)
				mi.batchMutationGate.RUnlock()
			}, nil
		}
		finish, joined, err := mi.joinTopologyBatch(ctx)
		if err != nil {
			return nil, err
		}
		if joined {
			return finish, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// admitRepositoryDrainChunk admits one chunk of a departing repository's
// pre-commit drain. It is admitRepositoryTeardown scoped to the repository:
// the batch gate's read side, or the warmup batch's writer side, plus a
// topology writer for only the repositories coupled with prefix, held for one
// chunk. Other repositories' patches wait for at most one chunk, not for the
// whole removal. The drain only deletes rows, so the finish passes an empty
// frontier: it invalidates the coupled records and learns no new coupling.
func (mi *MultiIndexer) admitRepositoryDrainChunk(ctx context.Context, prefix string) (func(changed bool), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if mi.batchMutationGate.TryRLock() {
			finishTopology, err := reach.BeginRepoTopologyMutationContext(ctx, mi.graph, prefix)
			if err != nil {
				mi.batchMutationGate.RUnlock()
				return nil, err
			}
			return func(changed bool) {
				finishTopology(changed, []string{})
				mi.batchMutationGate.RUnlock()
			}, nil
		}
		finish, joined, err := mi.joinTopologyBatch(ctx)
		if err != nil {
			return nil, err
		}
		if joined {
			return finish, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (mi *MultiIndexer) joinTopologyBatch(ctx context.Context) (func(changed bool), bool, error) {
	batch := mi.topologyBatch.Load()
	if batch == nil {
		return nil, false, nil
	}
	acquired := make(chan struct{})
	go func() {
		batch.writers.Lock()
		close(acquired)
	}()
	select {
	case <-acquired:
	case <-ctx.Done():
		go func() {
			<-acquired
			batch.writers.Unlock()
		}()
		return nil, false, ctx.Err()
	}
	if !batch.active.Load() {
		batch.writers.Unlock()
		return nil, false, nil
	}
	var once sync.Once
	return func(changed bool) {
		once.Do(func() {
			if changed {
				batch.changed.Store(true)
			}
			batch.writers.Unlock()
		})
	}, true, nil
}

func (mi *MultiIndexer) newPerRepoIndexerForMutation(
	ctx context.Context,
	cfg config.IndexConfig,
) *Indexer {
	if activeRepositoryTopologyBatch(ctx, mi) != nil {
		return mi.newPerRepoIndexerGuarded(cfg)
	}
	return mi.newPerRepoIndexer(cfg)
}

// coordinateRepositoryTopologyMutation runs fn on idx's stable lane. Inside a
// topology batch it is a batch member: lane only, plus the batch's writer read
// side, so a teardown joined to the batch never interleaves with it. A closed
// lane or an untrack reservation refuses fn either way.
func (mi *MultiIndexer) coordinateRepositoryTopologyMutation(
	ctx context.Context,
	idx *Indexer,
	fn func() error,
) error {
	if batch := activeRepositoryTopologyBatch(ctx, mi); batch != nil {
		// The lane-only arm is the second door into the same generation-zero
		// payload. It names its output generation through the same authority,
		// inside the lane, exactly as the coordinated arm does.
		return idx.repositoryMutations().runExclusiveLaneOnlyFor(ctx, OutputEntryRepositoryTopology, func() error {
			batch.writers.RLock()
			defer batch.writers.RUnlock()
			return idx.withOutputGeneration(ctx, OutputEntryRepositoryTopology, fn)
		})
	}
	return idx.coordinateRepositoryMutation(ctx, OutputEntryRepositoryTopology, fn)
}

func (mi *MultiIndexer) beginRepositoryTopologyMutation(ctx context.Context) func(changed bool) {
	if batch := activeRepositoryTopologyBatch(ctx, mi); batch != nil {
		var once sync.Once
		return func(changed bool) {
			once.Do(func() {
				if changed {
					batch.changed.Store(true)
				}
			})
		}
	}
	return reach.BeginTopologyMutation(mi.graph)
}
