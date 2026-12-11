package indexer

import (
	"bytes"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// A write tool projects the bytes it is about to write (ProjectWrite) and the
// graph patch that follows parses the same bytes again. The projection's
// extraction is handed to the patch so a file is parsed once per write.
//
// The handoff keeps the parse tree, because the patch reads it for contract
// receipts and parse-error locations. A retained extraction costs about 45x
// its source in Go heap plus its native tree (internal/resolver/resolver.go,
// 318 KiB: 14 MiB heap, about 25 MiB resident), so handoffs are short-lived
// and bounded for the whole process, not per repository. A handoff is
// released when the patch takes it, when a newer projection of the same file
// replaces it, when the bounds below evict it, or when it expires. A file
// whose handoff is gone is parsed by its patch, as before.
const (
	// projectedHandoffTTL covers the gap between a write's projection and
	// its patch, including a wait for the repository lane behind an earlier
	// patch. A handoff nobody takes, such as for a refused write, is freed
	// then.
	projectedHandoffTTL = 10 * time.Second
	// The process holds at most projectedHandoffMaxBytes of handed-off
	// source: one large file, or a few small files of a batch write. A larger
	// source is not handed off. Older handoffs are evicted first.
	projectedHandoffMaxFiles = 8
	projectedHandoffMaxBytes = 512 << 10
)

// projectedHandoffs is the process-wide handoff set, shared by every Indexer
// so the memory bound does not grow with the number of repositories.
var projectedHandoffs projectedHandoffSet

// projectedHandoffsSuspended counts the callers of SuspendProjectedHandoffs
// still holding it. While it is above zero no write hands its extraction off,
// so every patch parses its file.
var projectedHandoffsSuspended atomic.Int32

// SuspendProjectedHandoffs makes every graph patch parse its file until the
// returned resume is called, as it does when no handoff is waiting. Tests
// that hold the patch's parser to observe an in-flight publication use it;
// with a handoff the patch would never enter that parser. It nests and is
// safe for concurrent tests; resume is idempotent.
func SuspendProjectedHandoffs() (resume func()) {
	projectedHandoffsSuspended.Add(1)
	var once sync.Once
	return func() { once.Do(func() { projectedHandoffsSuspended.Add(-1) }) }
}

type projectedHandoffSet struct {
	mu     sync.Mutex
	byPath map[string]*projectedExtraction
	order  []*projectedExtraction // oldest first, for eviction
	bytes  int64
}

// projectedExtraction is a projection's extraction, before the repository
// prefix is applied: the state prepareFileDelta reaches after its own
// extraction and coverage pass. It records what the extraction depended on
// so the patch takes it only for the same bytes, parsed the same way.
type projectedExtraction struct {
	owner    *Indexer
	absPath  string
	relPath  string
	lang     string
	ext      parser.Extractor
	opts     *parser.ExtractionOptions
	isolated bool
	src      []byte // transformed source the extraction parsed
	result   *parser.ExtractionResult

	timer       *time.Timer
	releaseOnce sync.Once
}

func (p *projectedExtraction) release() {
	if p == nil {
		return
	}
	p.releaseOnce.Do(func() {
		if p.timer != nil {
			p.timer.Stop()
		}
		p.result.ReleaseTree()
	})
}

// offerProjectedExtraction keeps result for the next patch of absPath and
// returns the extraction the projection itself may use. When result is kept,
// that is a copy: the projection applies the repository prefix and publishes
// its nodes to readers, while the patch stamps fingerprints and contract
// inputs onto its own, so neither may see the other's writes. The copy has
// fresh nodes, edges and metadata and no tree. A source over the bound is not
// kept, and result is returned as it is. result must not have the
// repository prefix applied yet.
func (idx *Indexer) offerProjectedExtraction(absPath, relPath, lang string, ext parser.Extractor, opts *parser.ExtractionOptions, isolated bool, src []byte, result *parser.ExtractionResult) *parser.ExtractionResult {
	if int64(len(src)) > projectedHandoffMaxBytes || projectedHandoffsSuspended.Load() > 0 {
		return result
	}
	projectionCopy := &parser.ExtractionResult{
		ParseChecked: result.ParseChecked,
		ParseErrors:  result.ParseErrors,
		Nodes:        cloneExtractedNodes(result.Nodes),
		Edges:        cloneExtractedEdges(result.Edges),
		ConstValues:  append([]parser.ConstValue(nil), result.ConstValues...),
	}
	entry := &projectedExtraction{
		owner:    idx,
		absPath:  absPath,
		relPath:  relPath,
		lang:     lang,
		ext:      ext,
		opts:     opts,
		isolated: isolated,
		src:      bytes.Clone(src),
		result:   result,
	}

	set := &projectedHandoffs
	var evicted []*projectedExtraction
	set.mu.Lock()
	if set.byPath == nil {
		set.byPath = make(map[string]*projectedExtraction)
	}
	if prev := set.byPath[absPath]; prev != nil {
		evicted = append(evicted, set.removeLocked(prev))
	}
	for len(set.order) > 0 && (len(set.order) >= projectedHandoffMaxFiles ||
		set.bytes+int64(len(entry.src)) > projectedHandoffMaxBytes) {
		evicted = append(evicted, set.removeLocked(set.order[0]))
	}
	set.byPath[absPath] = entry
	set.order = append(set.order, entry)
	set.bytes += int64(len(entry.src))
	entry.timer = time.AfterFunc(projectedHandoffTTL, func() { set.expire(entry) })
	set.mu.Unlock()

	// Released outside the lock: a release closes the tree through cgo.
	for _, old := range evicted {
		old.release()
	}
	return projectionCopy
}

// removeLocked unlinks entry from the set. The caller holds mu and releases
// entry after unlocking.
func (set *projectedHandoffSet) removeLocked(entry *projectedExtraction) *projectedExtraction {
	if set.byPath[entry.absPath] == entry {
		delete(set.byPath, entry.absPath)
	}
	for i, queued := range set.order {
		if queued == entry {
			set.order = append(set.order[:i], set.order[i+1:]...)
			set.bytes -= int64(len(entry.src))
			break
		}
	}
	return entry
}

func (set *projectedHandoffSet) expire(entry *projectedExtraction) {
	set.mu.Lock()
	if set.byPath[entry.absPath] != entry {
		set.mu.Unlock()
		return
	}
	set.removeLocked(entry)
	set.mu.Unlock()
	entry.release()
}

// takeProjectedExtraction returns the handed-off extraction of absPath when
// this indexer projected it from exactly src, the transformed bytes the
// caller read, with the same extractor and options it would parse with now.
// Any other handoff of this indexer for the path is released: the file has
// moved past it. The caller owns the returned result, tree included.
func (idx *Indexer) takeProjectedExtraction(absPath, relPath, lang string, ext parser.Extractor, isolated bool, src []byte) *parser.ExtractionResult {
	set := &projectedHandoffs
	set.mu.Lock()
	entry := set.byPath[absPath]
	if entry != nil && entry.owner != idx {
		entry = nil
	}
	if entry != nil {
		set.removeLocked(entry)
	}
	set.mu.Unlock()
	if entry == nil {
		return nil
	}
	if entry.relPath != relPath || entry.lang != lang || entry.isolated != isolated ||
		entry.opts != idx.extractionOptions.Load() || !sameExtractor(entry.ext, ext) ||
		!bytes.Equal(entry.src, src) {
		entry.release()
		return nil
	}
	if entry.timer != nil {
		entry.timer.Stop()
	}
	result := entry.result
	entry.result = nil
	// The projection's extraction queued its silent-zero note; a pass that
	// flushed the queue since would let this patch's read receipt clear the
	// ledger row, so queue the note again for this pass.
	if silentZeroExtraction(result) {
		idx.noteSilentZeroExtraction(relPath)
	}
	return result
}

// releaseProjectedExtractions frees this indexer's handoffs; it is closing.
func (idx *Indexer) releaseProjectedExtractions() {
	set := &projectedHandoffs
	var released []*projectedExtraction
	set.mu.Lock()
	for _, entry := range append([]*projectedExtraction(nil), set.order...) {
		if entry.owner == idx {
			released = append(released, set.removeLocked(entry))
		}
	}
	set.mu.Unlock()
	for _, entry := range released {
		entry.release()
	}
}

// sameExtractor compares two registered extractors. An extractor whose
// dynamic type is not comparable is never treated as the same.
func sameExtractor(a, b parser.Extractor) (same bool) {
	defer func() {
		if recover() != nil {
			same = false
		}
	}()
	return a == b
}

func cloneExtractedNodes(nodes []*graph.Node) []*graph.Node {
	cloned := make([]*graph.Node, len(nodes))
	for i, node := range nodes {
		if node == nil {
			continue
		}
		copyNode := *node
		copyNode.Meta = cloneExtractedMeta(node.Meta)
		cloned[i] = &copyNode
	}
	return cloned
}

func cloneExtractedEdges(edges []*graph.Edge) []*graph.Edge {
	cloned := make([]*graph.Edge, len(edges))
	for i, edge := range edges {
		if edge == nil {
			continue
		}
		copyEdge := *edge
		copyEdge.Meta = cloneExtractedMeta(edge.Meta)
		cloned[i] = &copyEdge
	}
	return cloned
}

func cloneExtractedMeta(meta map[string]any) map[string]any {
	if meta == nil {
		return nil
	}
	cloned := make(map[string]any, len(meta))
	for key, value := range meta {
		cloned[key] = cloneSymbolChangeMeta(value)
	}
	return cloned
}
