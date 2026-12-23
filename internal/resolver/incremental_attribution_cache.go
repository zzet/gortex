package resolver

import (
	"sort"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// prepareIncrementalAttributionCache installs the preloaded changed-file
// frontier, leaving same-package paths for the first uncached file-node read.
func (r *Resolver) prepareIncrementalAttributionCache(frontier incrementalFileFrontier) {
	r.incrementalNodesByFile = make(map[string][]*graph.Node, len(frontier.nodesByFile))
	for _, path := range frontier.paths {
		// Record empty buckets too; absence would make the helper fall through
		// to a point query for files with no surviving nodes.
		r.incrementalNodesByFile[path] = frontier.nodesByFile[path]
	}
	r.incrementalOutByNode = frontier.outByNode
	r.incrementalDetached = make(map[string][]*graph.Edge)
	for _, edge := range frontier.detached {
		r.incrementalDetached[edge.FilePath] = append(r.incrementalDetached[edge.FilePath], edge)
	}
	r.incrementalSiblingPaths = nil
}

func (r *Resolver) prepareIncrementalSiblingPaths() {
	r.ensurePendingDirIndex()
	missingSet := make(map[string]struct{})
	for path := range r.incrementalNodesByFile {
		for _, fileNode := range r.dirIndex[filePathDir(path)] {
			if fileNode.FilePath == "" {
				continue
			}
			if _, cached := r.incrementalNodesByFile[fileNode.FilePath]; !cached {
				missingSet[fileNode.FilePath] = struct{}{}
			}
		}
	}
	r.incrementalSiblingPaths = missingSet
}

// loadIncrementalSiblings batch-loads every pending same-package file of the
// frontier into the attribution cache.
func (r *Resolver) loadIncrementalSiblings() {
	if len(r.incrementalSiblingPaths) == 0 {
		return
	}
	missing := make([]string, 0, len(r.incrementalSiblingPaths))
	for path := range r.incrementalSiblingPaths {
		missing = append(missing, path)
	}
	sort.Strings(missing)
	clear(r.incrementalSiblingPaths)
	fetched := r.graph.GetFileNodesByPaths(missing)
	for _, path := range missing {
		r.incrementalNodesByFile[path] = fetched[path]
	}
}

// runFileAttributionPassesForFilesLocked preserves the whole-graph pass order
// across a changed-file frontier. Each pass consumes the preloaded node/edge
// cache, and mutations are flushed by pass rather than by file.
func (r *Resolver) runFileAttributionPassesForFilesLocked(frontier incrementalFileFrontier) {
	legs := newAttributionLegs()
	defer func() { r.logger.Info("resolver: attribution legs", legs.fields()...) }()
	// The receiver rebind's sub-laps: its file-node reads (count and wall)
	// when the graph counts them, the rest of its wall being outside them.
	readsBefore, readWallBefore := fileNodeReadStats(r.graph)
	rebindStarted := time.Now()
	rebound := false
	if r.passReindexMaxWait == 0 {
		if rebinder, ok := r.graph.(graph.GoMethodReceiverBatchRebinder); ok {
			if _, err := rebinder.RebindGoMethodReceiversForFiles(frontier.paths); err == nil {
				rebound = true
			} else {
				r.logger.Warn("resolver: backend batch Go receiver rebind failed; using cached fallback", zap.Error(err))
			}
		}
	}
	if !rebound {
		for _, path := range frontier.paths {
			if r.writeRefused() {
				return
			}
			r.rebindGoMethodReceiversForFile(path)
		}
	}
	legs.lap("rebind_receivers")
	{
		wall := time.Since(rebindStarted)
		reads, readWall := fileNodeReadStats(r.graph)
		reads, readWall = reads-readsBefore, readWall-readWallBefore
		legs.note(zap.Int("rebind_receivers_files", len(frontier.paths)),
			zap.Bool("rebind_receivers_batch", rebound),
			zap.Int64("rebind_receivers_file_node_reads", reads),
			zap.Duration("rebind_receivers_file_node_read_wall", readWall),
			zap.Duration("rebind_receivers_outside_file_node_reads", wall-readWall))
	}
	if r.writeRefused() {
		return
	}
	for _, path := range frontier.paths {
		if r.writeRefused() {
			return
		}
		r.bindBareNameScopeRefsForFile(path)
	}
	legs.lap("bare_name_scope")
	if r.writeRefused() {
		return
	}
	for _, path := range frontier.paths {
		if r.writeRefused() {
			return
		}
		r.bindDataflowCalleeRefsForFile(path)
	}
	legs.lap("dataflow_callee")
	if r.writeRefused() {
		return
	}
	for _, path := range frontier.paths {
		if r.writeRefused() {
			return
		}
		r.bindGenericParamRefsForFile(path)
	}
	legs.lap("generic_params")
	// Make all scope/dataflow/receiver rewrites visible in backend indexes
	// before the builtin and external materialisation passes inspect them.
	r.flushIncrementalAttributionReindexes()
	legs.lap("flush")
	if r.writeRefused() {
		return
	}

	r.mergeCSharpPartialTypesForFiles(frontier.nodesByFile)
	legs.lap("csharp_partials")
	if r.writeRefused() {
		return
	}

	if !r.graphHasLanguage("go") {
		return
	}
	candidates := r.goBuiltinFileCandidates(frontier.paths)
	legs.lap("out_edges")
	r.attributeGoBuiltinCandidates(candidates)
	legs.lap("builtin")
	if r.writeRefused() {
		return
	}
	seen := make(map[extKey]struct{})
	for _, edge := range candidates {
		collectGoExternalTarget(edge, seen)
	}
	r.materializeGoExternalSeen(seen)
	legs.lap("external")
}

func (r *Resolver) flushIncrementalAttributionReindexes() {
	batch := r.incrementalAttributionReindex
	// Release the resolver-owned backing array before entering the store. Every
	// emitted chunk is still referenced by batch until its write completes.
	r.incrementalAttributionReindex = nil
	if len(batch) == 0 || r.writeRefused() {
		return
	}
	r.noteImportEdgeReindexes(batch)
	for len(batch) > 0 {
		n := attributionReindexBatchSize
		if len(batch) < n {
			n = len(batch)
		}
		if !r.applyReindexEdges(batch[:n]) {
			return
		}
		batch = batch[n:]
	}
}

func (r *Resolver) clearIncrementalAttributionCache() {
	r.flushIncrementalAttributionReindexes()
	r.incrementalNodesByFile = nil
	r.incrementalOutByNode = nil
	r.incrementalDetached = nil
	r.incrementalSiblingPaths = nil
}

func (r *Resolver) persistAttributionReindexes(batch []graph.EdgeReindex) {
	if len(batch) == 0 || r.writeRefused() {
		return
	}
	r.noteImportEdgeReindexes(batch)
	if r.incrementalNodesByFile == nil {
		for len(batch) > 0 {
			n := attributionReindexBatchSize
			if len(batch) < n {
				n = len(batch)
			}
			if !r.applyReindexEdges(batch[:n]) {
				return
			}
			batch = batch[n:]
		}
		return
	}

	for len(batch) > 0 {
		if len(r.incrementalAttributionReindex) >= attributionReindexBatchSize {
			r.flushIncrementalAttributionReindexes()
			if r.writeRefused() {
				return
			}
		}
		room := attributionReindexBatchSize - len(r.incrementalAttributionReindex)
		n := room
		if len(batch) < n {
			n = len(batch)
		}
		r.incrementalAttributionReindex = append(r.incrementalAttributionReindex, batch[:n]...)
		batch = batch[n:]
		if len(r.incrementalAttributionReindex) == attributionReindexBatchSize {
			r.flushIncrementalAttributionReindexes()
			if r.writeRefused() {
				return
			}
		}
	}
}

func (r *Resolver) incrementalFileNodes(filePath string) []*graph.Node {
	if r.incrementalNodesByFile != nil {
		if nodes, cached := r.incrementalNodesByFile[filePath]; cached {
			return nodes
		}
		if r.incrementalSiblingPaths == nil {
			r.prepareIncrementalSiblingPaths()
		}
		if _, pending := r.incrementalSiblingPaths[filePath]; pending {
			r.loadIncrementalSiblings()
			return r.incrementalNodesByFile[filePath]
		}
	}
	return r.graph.GetFileNodes(filePath)
}

// attributionLegs times the attribution sub-passes of one incremental
// resolve, each with the major page faults it took, for one summary record.
type attributionLegs struct {
	last    time.Time
	faults  int64
	names   []string
	took    []time.Duration
	faulted []int64
	extra   []zap.Field
}

// note adds fields to the legs' record (a leg's sub-laps).
func (l *attributionLegs) note(fields ...zap.Field) {
	if l != nil {
		l.extra = append(l.extra, fields...)
	}
}

// fileNodeReadStats reads g's file-node read counter, zero when it has none.
func fileNodeReadStats(g any) (int64, time.Duration) {
	if c, ok := g.(graph.FileNodeReadCounter); ok {
		return c.FileNodeReadStats()
	}
	return 0, 0
}

func newAttributionLegs() *attributionLegs {
	return &attributionLegs{last: time.Now(), faults: processMajorFaults()}
}

func (l *attributionLegs) lap(name string) {
	if l == nil {
		return
	}
	now, faults := time.Now(), processMajorFaults()
	l.names = append(l.names, name)
	l.took = append(l.took, now.Sub(l.last))
	l.faulted = append(l.faulted, faults-l.faults)
	l.last, l.faults = now, faults
}

func (l *attributionLegs) fields() []zap.Field {
	fields := make([]zap.Field, 0, 2*len(l.names))
	for i, name := range l.names {
		fields = append(fields, zap.Duration(name, l.took[i]), zap.Int64(name+"_faults", l.faulted[i]))
	}
	return append(fields, l.extra...)
}
