package indexer

import (
	"bytes"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// A write tool projects the bytes it is about to write (ProjectWrite) and the
// graph patch that follows parses the same bytes again. The projection's
// extraction is handed to the patch so a file is parsed once per write.
//
// The handoff keeps the parse tree, because the patch reads it for contract
// receipts and parse-error locations. Tree memory is native and invisible to
// the Go GC, so a handoff is short-lived and bounded: it is released when the
// patch takes it, when a newer projection of the same file replaces it, when
// the bounds below evict it, or when it expires.
const (
	// projectedHandoffTTL covers the gap between a write's projection and
	// its patch, including a wait for the repository lane behind an earlier
	// patch. A handoff nobody takes, such as for a refused write, is freed
	// then.
	projectedHandoffTTL = 10 * time.Second
	// The bounds hold one maximum-size source, or a few small files of a
	// batch write. Older handoffs are evicted first; an evicted file is
	// parsed by its patch as before.
	projectedHandoffMaxFiles = 8
	projectedHandoffMaxBytes = maxAdHocExtractSourceBytes
)

// projectedExtraction is a projection's extraction, before the repository
// prefix is applied: the state prepareFileDelta reaches after its own
// extraction and coverage pass. It records what the extraction depended on
// so the patch takes it only for the same bytes, parsed the same way.
type projectedExtraction struct {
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
// returns the copy the projection itself may use. The projection applies the
// repository prefix and publishes its nodes to readers, while the patch
// stamps fingerprints and contract inputs onto its own; neither may see the
// other's writes, so the projection gets fresh nodes, edges and metadata and
// no tree. result must not have the repository prefix applied yet.
func (idx *Indexer) offerProjectedExtraction(absPath, relPath, lang string, ext parser.Extractor, opts *parser.ExtractionOptions, isolated bool, src []byte, result *parser.ExtractionResult) *parser.ExtractionResult {
	if int64(len(src)) > projectedHandoffMaxBytes {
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
		absPath:  absPath,
		relPath:  relPath,
		lang:     lang,
		ext:      ext,
		opts:     opts,
		isolated: isolated,
		src:      bytes.Clone(src),
		result:   result,
	}

	var evicted []*projectedExtraction
	idx.projectedMu.Lock()
	if idx.projected == nil {
		idx.projected = make(map[string]*projectedExtraction)
	}
	if prev := idx.projected[absPath]; prev != nil {
		evicted = append(evicted, idx.removeProjectedLocked(prev))
	}
	for len(idx.projectedOrder) > 0 && (len(idx.projectedOrder) >= projectedHandoffMaxFiles ||
		idx.projectedBytes+int64(len(entry.src)) > projectedHandoffMaxBytes) {
		evicted = append(evicted, idx.removeProjectedLocked(idx.projectedOrder[0]))
	}
	idx.projected[absPath] = entry
	idx.projectedOrder = append(idx.projectedOrder, entry)
	idx.projectedBytes += int64(len(entry.src))
	entry.timer = time.AfterFunc(projectedHandoffTTL, func() { idx.expireProjectedExtraction(entry) })
	idx.projectedMu.Unlock()

	// Released outside the lock: a release closes the tree through cgo.
	for _, old := range evicted {
		old.release()
	}
	return projectionCopy
}

// removeProjectedLocked unlinks entry from the handoff set. The caller holds
// projectedMu and releases entry after unlocking.
func (idx *Indexer) removeProjectedLocked(entry *projectedExtraction) *projectedExtraction {
	if idx.projected[entry.absPath] == entry {
		delete(idx.projected, entry.absPath)
	}
	for i, queued := range idx.projectedOrder {
		if queued == entry {
			idx.projectedOrder = append(idx.projectedOrder[:i], idx.projectedOrder[i+1:]...)
			idx.projectedBytes -= int64(len(entry.src))
			break
		}
	}
	return entry
}

func (idx *Indexer) expireProjectedExtraction(entry *projectedExtraction) {
	idx.projectedMu.Lock()
	if idx.projected[entry.absPath] != entry {
		idx.projectedMu.Unlock()
		return
	}
	idx.removeProjectedLocked(entry)
	idx.projectedMu.Unlock()
	entry.release()
}

// takeProjectedExtraction returns the handed-off extraction of absPath when
// it was built from exactly src, the transformed bytes the caller read, by the
// same extractor and options it would parse with now. Any other handoff for
// the path is released: the file has moved past it. The caller owns the
// returned result, tree included.
func (idx *Indexer) takeProjectedExtraction(absPath, relPath, lang string, ext parser.Extractor, isolated bool, src []byte) *parser.ExtractionResult {
	idx.projectedMu.Lock()
	entry := idx.projected[absPath]
	if entry != nil {
		idx.removeProjectedLocked(entry)
	}
	idx.projectedMu.Unlock()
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
	return result
}

// releaseProjectedExtractions frees every handoff; the indexer is closing.
func (idx *Indexer) releaseProjectedExtractions() {
	idx.projectedMu.Lock()
	entries := idx.projectedOrder
	idx.projected, idx.projectedOrder, idx.projectedBytes = nil, nil, 0
	idx.projectedMu.Unlock()
	for _, entry := range entries {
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
