package indexer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"time"
	"weak"

	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graphview"
)

// A certificate owns no lease and does not keep a replaced indexer alive.
// Directories distinguish a deleted subtree from a single missing file.
type relationCertificate struct {
	index     weak.Pointer[Indexer]
	watch     relationWatchStamp
	inventory *relationInventory
}

type relationCoverage struct {
	status        *RepoWatchStatus
	policy        *excludes.Matcher
	reconciled    uint64
	dropped, lost int64
	head          string
}

type relationWatchStamp struct {
	relationCoverage
	events, admitted uint64
	filtered         int64
}

// RelationRead carries a proved baseline across the walk. Its use is always
// conditional on the actual reader's base pin and a second native barrier.
type RelationRead struct {
	index   *Indexer
	watcher *Watcher
	start   relationWatchStamp
	source  graphview.BaseSourceStamp
	base    *relationCertificate
	delta   []string
}

// BeginRelationRead catches up admitted saves before choosing the discovery
// frontier. Only a gap-free chain of point publications can skip discovery.
func (mi *MultiIndexer) BeginRelationRead(ctx context.Context, idx *Indexer, mw *MultiWatcher) (*RelationRead, error) {
	r := &RelationRead{index: idx}
	if mw != nil && mw.multi == mi {
		mw.mu.Lock()
		if !mw.stopped && mw.started[idx.repoPrefix] {
			r.watcher = mw.watchers[idx.repoPrefix]
		}
		mw.mu.Unlock()
	}
	w := r.watcher
	if w == nil {
		return r, mi.refreshRelations(ctx, idx, nil, nil)
	}
	fenced := w.relations.active.Load() && w.relationBarrier(ctx)
	if err := w.settleRelationPoints(ctx); err != nil {
		return nil, err
	}
	stamp := w.relationStamp(idx)
	var paths []string
	if fenced && stamp.status != nil {
		pin := mi.outputGenerationAuthority().ViewLeases().AcquireBaseCorpus(idx.repoPrefix)
		source, ok := pin.AcceptedSourceStamp()
		pin.Release()
		if ok {
			base, delta, refresh := w.relations.plan(idx, source, stamp)
			if base != nil && !refresh && (len(delta) != 0 || base.inventory.unchanged(ctx)) {
				r.base, r.delta, r.start, r.source = base, delta, stamp, source
				return r, nil
			}
			paths = delta
		}
	}
	if len(paths) != 0 {
		return r, mi.refreshRelations(ctx, idx, paths, w)
	}
	_, err := w.shareRelationWork(ctx, relationFlightKey{index: idx, watch: stamp}, func(shared context.Context) (*relationInventory, error) {
		return nil, mi.refreshRelations(shared, idx, nil, w)
	})
	return r, err
}

// Validate samples the cold stamp after publication settled, not while a
// debounce is outstanding. Concurrent readers can share disk work, never
// their own final source pins, barrier, or cancellation.
func (r *RelationRead) Validate(ctx context.Context, pin *graphview.BasePin) error {
	idx, w := r.index, r.watcher
	source, ok := pin.AcceptedSourceStamp()
	if !ok || r.base != nil && source != r.source {
		return graphview.ErrBaseCorpusChanged
	}
	if w == nil {
		_, err := idx.validateRelationSources(ctx)
		return err
	}
	// The backend can filter a path before our journal sees it. A changed
	// counter requires a full byte and membership check, just like a racy
	// timestamp. Never subtract a separately sampled count of Git events.
	if r.base != nil && r.base.watch.filtered == r.start.filtered && !r.base.inventory.rehash && r.base.inventory.unchanged(ctx) {
		if err := idx.validateRelationDelta(ctx, r.delta); err != nil {
			return err
		}
		if w.matchesRelations(ctx, idx, r.start) {
			if len(r.delta) != 0 && pin.ValidateAcceptedCurrent() == nil {
				w.relations.recordCertificate(idx, source, r.start, r.base.inventory)
			}
			return ctx.Err()
		}
		// Publication or coverage moved during the read. The delta is no
		// longer enough; do not renew a certificate with a missing interval.
		_, err := idx.validateRelationSources(ctx)
		return err
	}
	start := w.relationStamp(idx)
	key := relationFlightKey{index: idx, source: source, watch: start, verify: true}
	inventory, err := w.shareRelationWork(ctx, key, func(shared context.Context) (*relationInventory, error) {
		// The initiating reader can cancel while another still needs the pass.
		held := idx.outputGenerationAuthority().ViewLeases().AcquireBaseCorpus(idx.repoPrefix)
		defer held.Release()
		if stamp, ok := held.AcceptedSourceStamp(); !ok || stamp != source {
			return nil, graphview.ErrBaseCorpusChanged
		}
		return idx.validateRelationSources(shared)
	})
	if err != nil {
		return err
	}
	if start.status == nil {
		// This cohort enrolled before the disk pass started. There is no
		// marker with which to certify the result for a future reader.
		return pin.ValidateAcceptedCurrent()
	}
	if !w.matchesRelations(ctx, idx, start) || !inventory.unchanged(ctx) {
		// A later joiner cannot inherit a scan begun before its request
		// without a successful fence covering the entire shared interval.
		_, err := idx.validateRelationSources(ctx)
		return err
	}
	if err := pin.ValidateAcceptedCurrent(); err != nil {
		return err
	}
	w.relations.recordCertificate(idx, source, start, inventory)
	return ctx.Err()
}

func (w *Watcher) matchesRelations(ctx context.Context, idx *Indexer, want relationWatchStamp) bool {
	return w.relations.events.Load() == want.events && w.relationBarrier(ctx) && w.relationStamp(idx) == want
}

func (w *Watcher) relationStamp(idx *Indexer) relationWatchStamp {
	// The inotify and ReadDirectoryChangesW backends process each root's
	// notifications in order. Other backends and pollers use the full proof.
	status := w.statusSnap.Load()
	if (runtime.GOOS != "linux" && runtime.GOOS != "windows") || w.relations.coverageLost.Load() ||
		status == nil || status.Mode != WatchModeLive || status.Reason != "" || w.currentMutationIndexer() != idx || idx.owesResolution() {
		return relationWatchStamp{}
	}
	w.backendMu.Lock()
	fsw := w.fsw
	w.backendMu.Unlock()
	if fsw == nil || !fsw.IsRunning() {
		return relationWatchStamp{}
	}
	stats := fsw.Stats()
	if stats.EventsPartial != 0 || runtime.GOOS == "linux" && (stats.EventsLost != 0 || stats.EventsDropped != 0) {
		return relationWatchStamp{}
	}
	// Check for a changed ancestor ignore policy even on an idle stream.
	w.currentExcludeMatcher()
	w.mu.Lock()
	busy := w.stopping || len(w.pendingGeneration) != 0 || len(w.heldNative) != 0 || len(w.mutationWaiters) != 0
	admitted := w.nextGeneration
	w.mu.Unlock()
	w.reconcileMu.Lock()
	busy = busy || w.reconcilePending || w.dirScanActive
	reconciled := w.reconcileGeneration
	w.reconcileMu.Unlock()
	if busy {
		return relationWatchStamp{}
	}
	gitDir := filepath.Join(idx.rootPath, ".git")
	info, err := os.Lstat(gitDir)
	if err != nil || !info.IsDir() {
		return relationWatchStamp{}
	}
	ref, err := observeGitRefProbe(gitDir, gitDir)
	if err != nil {
		return relationWatchStamp{}
	}
	return relationWatchStamp{
		relationCoverage: relationCoverage{
			status: status, policy: idx.excludeMatcher(), reconciled: reconciled, head: ref.signature,
			dropped: stats.EventsDropped, lost: stats.EventsLost,
		},
		events: w.relations.events.Load(), admitted: admitted, filtered: stats.EventsFiltered,
	}
}

// The event counter cannot see a save still in the kernel queue. Wait for a
// unique handshake marker through the same stream and event loop. Never put
// the marker into the working tree, and never wait out the request on a lost
// probe when we could still verify the files directly.
func (w *Watcher) issueRelationMarker() bool {
	root := w.indexer.rootPath
	dir, err := os.OpenRoot(root)
	if err != nil {
		return false
	}
	defer dir.Close()
	base := nextProbeBase(0)
	name := filepath.Join(".git", base)
	ready := make(chan struct{})
	path := filepath.Join(root, name)
	w.probeWaiters.Store(path, ready)
	defer w.probeWaiters.Delete(path)
	file, err := dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	info, _ := file.Stat()
	closeErr := file.Close()
	if !removeRelationMarker(dir, name, info) || closeErr != nil {
		return false
	}
	timer := time.NewTimer(50 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ready:
		return true
	case <-w.done:
	case <-timer.C:
	}
	return false
}

// A scanner may briefly deny deletion on Windows. The issuing worker owns
// cleanup even after its last reader cancels. Never sweep another process's
// marker, or retry a name that now belongs to a different file.
func removeRelationMarker(dir *os.Root, name string, owned os.FileInfo) bool {
	for attempt := 0; ; attempt++ {
		if err := dir.Remove(name); err == nil || os.IsNotExist(err) {
			return true
		}
		if attempt == 3 || owned == nil {
			return false
		}
		time.Sleep(time.Millisecond << attempt)
		current, err := dir.Lstat(name)
		if err != nil || !os.SameFile(owned, current) {
			return os.IsNotExist(err)
		}
	}
}
