package indexer

import (
	"maps"
	"path/filepath"
	"slices"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// A cold relation read can win the lane before the native event is admitted.
// That later point will see the new receipt (or an already empty deletion),
// so the pass that actually applied the change owns its announcement.
type reconcilePublication struct {
	watcher *Watcher
	idx     *Indexer
	start   time.Time
	files   map[string]*reconcileFileChange
	pending []symbolChangeNotification
}

type reconcileFileChange struct {
	before       pointFileBefore
	kind         ChangeKind
	applied      bool
	inert        bool
	metadataOnly bool
}

// One pass publishes once, not once per reader. A reader that stops waiting
// cannot withdraw the watcher from work a durable waiter still needs.
func beginReconcilePublication(waiters []*repositoryMutationWaiter) *reconcilePublication {
	for i := len(waiters) - 1; i >= 0; i-- {
		w := waiters[i].watcher
		if w != nil && w.beginReconcileWork() {
			w.reconcileMu.Unlock()
			return &reconcilePublication{watcher: w, start: time.Now()}
		}
	}
	return nil
}

func (p *reconcilePublication) captureDeletions(rels []string) {
	for _, rel := range rels {
		p.capture(filepath.Join(p.idx.rootPath, filepath.FromSlash(rel)), ChangeDeleted)
	}
}

func (p *reconcilePublication) applied(path string) {
	if change := p.files[path]; change != nil {
		change.applied = true
	}
}

func (p *reconcilePublication) capture(path string, kind ChangeKind) *reconcileFileChange {
	if f := p.files[path]; f != nil {
		return f // a version retry keeps the original symbols
	}
	before := capturePointFileBefore(p.idx, path, kind)
	if before.nodes == 0 && !p.idx.IsTracked(before.callbackPath) {
		if kind == ChangeDeleted {
			if !p.idx.incrementalPathOwned(path) {
				return nil // a failure ledger entry alone is not a deletion
			}
		} else {
			kind = ChangeCreated
		}
	}
	if p.files == nil {
		p.files = make(map[string]*reconcileFileChange)
	}
	f := &reconcileFileChange{before: before, kind: kind}
	p.files[path] = f
	return f
}

// Use the bounded chunk's actual reads. A forced reparse, an importer repair
// or an mtime-only touch can leave the bytes identical. Do not copy graph
// state for those, and never use the entire walk as a notification frontier.
func (p *reconcilePublication) captureChunk(graphPaths []string, stages []*incrementalBatchStage, inert map[string]graph.FileMetaRow, fallbacks []incrementalFallback) {
	var prior map[string]graph.FileMetaRow
	if reader, ok := p.idx.graph.(graph.FileMetaPathReader); ok {
		if rows, err := reader.FileMetasByPaths(p.idx.repoPrefix, graphPaths); err == nil {
			prior = rows
		}
	}
	for _, stage := range stages {
		row := prior[stage.graphPath]
		if row.ContentHash != "" && row.Size == len(stage.src) && row.ContentHash == contentHashForSource(stage.src) {
			continue
		}
		p.capture(stage.absPath, ChangeModified)
	}
	for path, row := range inert {
		if prior[row.FilePath].ContentHash != row.ContentHash {
			p.capture(path, ChangeModified)
		}
	}
	for _, fallback := range fallbacks {
		if !p.idx.indexedFileReceiptMatches(fallback.filePath) {
			p.capture(fallback.filePath, ChangeModified)
		}
	}
}

// Publish history and freeze callback data before releasing the lane. The
// point classifier needs this file's disposition, not batch-wide counters.
func (p *reconcilePublication) publishAcceptedChanges() {
	if p == nil || len(p.files) == 0 {
		return
	}
	for _, path := range slices.Sorted(maps.Keys(p.files)) {
		f := p.files[path]
		if !f.applied {
			continue
		}
		var plan DerivedInvalidationPlan
		if f.inert {
			plan.InertFiles = 1
		} else if f.metadataOnly {
			plan.MetadataOnlyFiles = 1
		}
		var pending symbolChangeNotification
		ev := p.watcher.capturePointFileChange(p.idx, path, f.kind, f.before, plan, p.start, &pending, nil)
		p.watcher.publishGraphChange(ev)
		if pending.callback != nil {
			p.pending = append(p.pending, pending)
		}
	}
	p.files = nil
}

func (p *reconcilePublication) finish() {
	if p == nil {
		return
	}
	defer p.watcher.asyncWork.Done()
	for i := range p.pending {
		p.pending[i].dispatch()
	}
}
