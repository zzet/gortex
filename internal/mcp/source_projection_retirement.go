package mcp

import (
	"context"
	"os"
	"weak"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/pathkey"
)

// canonicalReadDelete records which indexer tracked a file when a read
// observed its deletion. A stale tombstone must not keep an old indexer alive.
type canonicalReadDelete struct {
	owner weak.Pointer[indexer.Indexer]
	root  os.FileInfo
}

func rememberCanonicalReadDelete(ctx context.Context, root string, idx *indexer.Indexer, tracked bool, entry, previous *projectionEntry) *canonicalReadDelete {
	view := requestViewFromContext(ctx)
	if view.routed() || view.readsOwnCheckout() || pathguard.ResolveRoot(root) != pathguard.ResolveRoot(idx.RootPath()) {
		return nil
	}
	if previous != nil && previous.graphPath == entry.graphPath && previous.repoPrefix == entry.repoPrefix &&
		previous.readDelete != nil && previous.readDelete.owner.Value() == idx {
		return previous.readDelete
	}
	if !tracked {
		return nil
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil
	}
	return &canonicalReadDelete{owner: weak.Make(idx), root: info}
}

// This work belongs only to the daemon's canonical backend, whose lifetime is
// independent of a request/view pin. Checkout tickets never use this fallback:
// their retirement needs checked metadata from the selected generation stack.
type sourceProjectionRetirement struct {
	registry *pendingProjections
	backend  projectionStore
	key      string
}

func (s *Server) canonicalProjectionRetirement(absPath string) *sourceProjectionRetirement {
	registry := pendingFileProjections
	if !registry.enabled || len(registry.snap.Load().entries) == 0 {
		return nil
	}
	backend, ok := s.graph.(projectionStore)
	if !ok {
		return nil
	}
	return &sourceProjectionRetirement{registry: registry, backend: backend, key: pathkey.MutationKey(absPath)}
}

func (work *sourceProjectionRetirement) run() {
	if work == nil {
		return
	}
	// Retain the physical key captured at admission, rather than resolving an
	// alias again after publication. The same hash/node/hash and COW checks run.
	work.registry.retireSelected(work.backend, map[string]struct{}{work.key: {}})
}

// A canonical read that selects a projection after the watcher has published
// every generation admitted for its file answers from the published graph
// once the graph holds the projection's bytes, retiring it with the same
// checks a publication receipt runs. Only an edit's receipt retires its own
// projection; a projection a read built, for an out-of-band write or to
// replace an edit's projection during that edit's retirement, has no receipt.
// Without this every later read of the file serves it and reports pending
// relations until the file changes again. The read retires the projection
// before retaining it, so this read is never refused for it; while any
// generation for the file is admitted, reads keep serving the projection. A
// read-built projection waits for its own catch-up unless the canonical index
// independently published the deletion. Like read-built admission, this only
// applies to reads through the owning indexer's root.
func (s *Server) retireCaughtUpProjection(proofCtx, ctx context.Context, root string, idx *indexer.Indexer, entry *projectionEntry) bool {
	if view := requestViewFromContext(ctx); view.routed() || view.readsOwnCheckout() {
		return false // a selected checkout retires through its own reader
	}
	if entry.repoPrefix != idx.RepoPrefix() || pathguard.ResolveRoot(root) != pathguard.ResolveRoot(idx.RootPath()) {
		return false
	}
	watcher, ok := s.currentWatcher().(interface {
		TierState(string) indexer.MutationTierState
	})
	if !ok || watcher.TierState(entry.absPath).Generation != 0 {
		return false
	}
	base := s.requestBaseStore(ctx)
	backend, ok := base.(projectionStore)
	if !ok {
		return false
	}
	// The catch-up is optional, so its reads stop where the read's allowance
	// does. A store that cannot bound them keeps the unbounded reads.
	store := backend
	if bounded, ok := base.(contextProjectionReader); ok {
		store = &contextProjectionStore{ctx: proofCtx, reader: bounded}
	}
	var proveReadDelete func() bool
	if entry.tombstone && entry.readDelete != nil && entry.readDelete.owner.Value() == idx {
		proveReadDelete = func() bool {
			owner, rel := s.indexerForRelCtx(ctx, entry.graphPath)
			if owner != idx || idx.IsTracked(rel) || !s.readDeleteWatcherIdle(entry) {
				return false
			}
			store, ok := backend.(interface {
				FilePayloadAbsentContext(context.Context, string, string) (bool, error)
			})
			if !ok {
				return false
			}
			absent, err := store.FilePayloadAbsentContext(proofCtx, entry.repoPrefix, entry.graphPath)
			if err != nil || !absent {
				return false
			}
			owner, rel = s.indexerForRelCtx(ctx, entry.graphPath)
			info, err := os.Stat(root)
			return err == nil && os.SameFile(entry.readDelete.root, info) && owner == idx && !idx.IsTracked(rel) &&
				s.readDeleteWatcherIdle(entry) && liveProjectionForAcknowledgement(entry) && proofCtx.Err() == nil
		}
	}
	return pendingFileProjections.retireCaughtUp(store, entry, proveReadDelete)
}

// contextProjectionReader is the deadline-aware half of a projectionStore.
type contextProjectionReader interface {
	FileMetasByPathsContext(ctx context.Context, repoPrefix string, filePaths []string) (map[string]graph.FileMetaRow, error)
	GetFileNodesContext(ctx context.Context, filePath string) []*graph.Node
}

// contextProjectionStore binds a read's catch-up retirement to the read's
// context, so a busy store cannot hold the read past its allowance (#1699).
// A node read has no error to return and comes back short when the context
// ends, so the first failure sticks and fails validateProjectionRetirement:
// a cut-short read is never retirement evidence.
type contextProjectionStore struct {
	ctx    context.Context
	reader contextProjectionReader
	err    error
}

func (p *contextProjectionStore) FileMetasByPaths(repoPrefix string, filePaths []string) (map[string]graph.FileMetaRow, error) {
	if p.err != nil {
		return nil, p.err
	}
	rows, err := p.reader.FileMetasByPathsContext(p.ctx, repoPrefix, filePaths)
	if err != nil {
		p.err = err
		return nil, err
	}
	return rows, nil
}

func (p *contextProjectionStore) GetFileNodes(filePath string) []*graph.Node {
	if p.err != nil {
		return nil
	}
	nodes := p.reader.GetFileNodesContext(p.ctx, filePath)
	if err := p.ctx.Err(); err != nil {
		p.err = err
		return nil
	}
	return nodes
}

// validateProjectionRetirement runs after every read and before the registry
// lock is taken (see caughtUp).
func (p *contextProjectionStore) validateProjectionRetirement() error {
	if p.err != nil {
		return p.err
	}
	return p.ctx.Err()
}

// A delegated watcher can return a zero tier for a repository it does not
// watch. Require its affirmative authority across the tier sample.
func (s *Server) readDeleteWatcherIdle(entry *projectionEntry) bool {
	watcher := s.currentWatcher()
	tiers, ok := watcher.(interface {
		TierState(string) indexer.MutationTierState
	})
	if !ok {
		return false
	}
	if authority, ok := watcher.(interface{ TierAuthority(string) bool }); ok {
		return authority.TierAuthority(entry.repoPrefix) &&
			tiers.TierState(entry.absPath).Generation == 0 &&
			authority.TierAuthority(entry.repoPrefix)
	}
	// The direct watcher has no prefix delegation.
	return s.multiIndexer == nil && tiers.TierState(entry.absPath).Generation == 0
}
