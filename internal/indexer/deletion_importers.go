package indexer

import (
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// The per-save deletion frontier.
//
// Deleting a file removes the declarations other files bound to. A whole index
// of the tree after the deletion resolves those files' references from their
// own source: a Go call into a package that no longer exists in the
// repository becomes an external terminal (`dep::<import path>::<name>`, its
// `module::` stub, the `external-call::` node), the import edge lands on
// `external::<import path>`, the dataflow rows follow. The per-save engine
// used to park such references under a bare `unresolved::<name>` and drop the
// import edge with the evicted file node: the qualifier the extractor emitted
// is gone, so no later pass could reach the whole index's rows.
//
// The frontier therefore re-derives, from source, every surviving file that
// records an edge into a deleted file's nodes: the same extraction and
// resolution a whole index runs for it. That includes the files the batch
// itself re-reads: one whose content proves inert keeps its stored rows,
// which no longer hold the links the eviction removed.

// deletionImporterFiles returns the absolute paths of the files that record an
// edge into a node of the deleted files (repository-relative paths), minus the
// deleted files and paths no longer on disk. The files the batch re-reads are
// named too: the deletion has dropped their links to the gone nodes, and an
// inert file would otherwise keep its stored rows without those links.
//
// A file outside the batch that uses an annotation is not an importer of the file
// that happens to own the shared annotation node: carrySharedAnnotation keeps its
// links, and git often deletes that file before it writes the rest of a checkout.
func (idx *Indexer) deletionImporterFiles(deleted, batch []string) []string {
	if idx == nil || len(deleted) == 0 {
		return nil
	}
	graphPaths := make([]string, 0, len(deleted))
	deletedGraph := make(map[string]struct{}, len(deleted))
	for _, rel := range deleted {
		gp := idx.prefixPath(filepath.ToSlash(rel))
		graphPaths = append(graphPaths, gp)
		deletedGraph[gp] = struct{}{}
	}
	var ids []string
	shared := map[string]struct{}{}
	for _, nodes := range idx.graph.GetFileNodesByPaths(graphPaths) {
		for _, node := range nodes {
			if node != nil && node.ID != "" {
				ids = append(ids, node.ID)
				if isSharedAnnotationNode(node) {
					shared[node.ID] = struct{}{}
				}
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	ofTheBatch := make(map[string]struct{}, len(batch))
	for _, path := range batch {
		ofTheBatch[idx.prefixPath(idx.relKey(path))] = struct{}{}
	}
	seen := map[string]struct{}{}
	var out []string
	prefix := ""
	if idx.repoPrefix != "" {
		prefix = idx.repoPrefix + "/"
	}
	for id, edges := range idx.graph.GetInEdgesByNodeIDs(ids) {
		keepsLinks := map[string]struct{}{}
		if _, ok := shared[id]; ok {
			for _, edge := range edges {
				if edge == nil || edge.Kind != graph.EdgeAnnotated {
					continue
				}
				if _, own := ofTheBatch[edge.FilePath]; !own {
					keepsLinks[edge.FilePath] = struct{}{}
				}
			}
		}
		for _, edge := range edges {
			if edge == nil || edge.FilePath == "" {
				continue
			}
			if _, kept := keepsLinks[edge.FilePath]; kept {
				continue
			}
			if _, gone := deletedGraph[edge.FilePath]; gone {
				continue
			}
			if prefix != "" && !strings.HasPrefix(edge.FilePath, prefix) {
				continue // recorded in another repository
			}
			rel := strings.TrimPrefix(edge.FilePath, prefix)
			abs := filepath.Clean(filepath.Join(idx.rootPath, filepath.FromSlash(rel)))
			if _, dup := seen[abs]; dup {
				continue
			}
			seen[abs] = struct{}{}
			if idx.importerOnDisk(abs) {
				out = append(out, abs)
			}
		}
	}
	sort.Strings(out)
	return out
}

// importerOnDisk reports whether an importer can be read again.
func (idx *Indexer) importerOnDisk(abs string) bool {
	info, err := os.Stat(abs)
	present := err == nil && !info.IsDir()
	// A build that proves its reads records the answer: an importer
	// skipped as gone is a payload that holds none of its rows.
	idx.contentProof.probe(abs, present, true)
	return present
}

// forceReparse reports that filePath must be re-derived from source in this
// batch even when its bytes and stored fingerprints say it is unchanged.
func (idx *Indexer) forceReparse(filePath string) bool {
	if idx.importsDeleted(filePath) {
		return true
	}
	if len(idx.reparseKeepingResolutions) == 0 {
		return false
	}
	_, forced := idx.reparseKeepingResolutions[filepath.Clean(filePath)]
	return forced
}

// importsDeleted reports that filePath must be re-derived because a file it uses
// is deleted in this batch, or a Python re-export its references bound through
// changed (pythonReexportRereads).
func (idx *Indexer) importsDeleted(filePath string) bool {
	clean := filepath.Clean(filePath)
	_, saved := idx.savedImporters[clean]
	_, reread := idx.pythonReexportRereads[clean]
	return saved || reread || idx.forceReparseDropsResolutions(filePath)
}

// forceReparseDropsResolutions reports a forced re-parse whose prior
// resolutions must not be reused (forcedReparse): the importer of a deleted
// file, and the unchanged files a per-file delta re-derives because the change
// can move their rows.
func (idx *Indexer) forceReparseDropsResolutions(filePath string) bool {
	if idx.inputsStaleForFile(idx.relKey(filePath)) {
		return true
	}
	// An alias pass may stamp its policy while a failed file still holds rows
	// bound under the previous one. Its retry must not reuse them.
	if closureJSTSPath(filePath) && idx.hasFileIndexFailure(filePath) {
		return true
	}
	if len(idx.forcedReparse) == 0 {
		return false
	}
	_, forced := idx.forcedReparse[filepath.Clean(filePath)]
	return forced
}

// linksOfDeletionImporter returns what the importer of a deleted file keeps of its reuse.
// For a Rust file whose content is as it was, those are the proven links to Rust files that
// the batch neither deletes nor changes. While a type moves, two files declare it for a moment.
// If its callers are read again just then, because yet another file goes, the rules cannot
// tell the two apart, and the only other type with a method of the name would get the call.
func (idx *Indexer) linksOfDeletionImporter(stage *incrementalBatchStage) map[reuseKey]*reuseVal {
	if _, importer := idx.deletionImporters[stage.graphPath]; !importer || !strings.HasSuffix(stage.graphPath, ".rs") ||
		stage.resolutionStale || !idx.IndexedContentMatches(stage.relPath, stage.src) {
		return nil
	}
	maps.DeleteFunc(stage.reuse, func(_ reuseKey, val *reuseVal) bool {
		if val == nil {
			return false
		}
		file, _, _ := strings.Cut(val.to, "::")
		_, importer := idx.deletionImporters[file]
		_, read := idx.deletionReparsePaths[file]
		return !strings.HasSuffix(file, ".rs") || read && !importer || graph.OriginRank(val.origin) < graph.OriginRank(graph.OriginASTResolved)
	})
	// The content is as it was, so the line tells an open call from a linked one of its name.
	for _, open := range stage.priorPending {
		name := reuseIdentifier(graph.UnresolvedName(open.To))
		if val := stage.reuse[reuseKey{from: open.From, kind: open.Kind, recv: edgeReceiverType(open), qualifier: edgeBindingQualifier(open).reuseKey(), name: name}]; val != nil {
			val.openAt = append(val.openAt, open.Line)
		}
	}
	return stage.reuse
}

// A field or a factory along a Rust receiver chain can disappear even
// when the method file survives. Recheck just these chains in a deletion
// importer, including one the batch was already going to read. Direct
// links still have the move-window protection of linksOfDeletionImporter.
func (idx *Indexer) dropDeletionImporterChains(stage *incrementalBatchStage) bool {
	if len(stage.reuse) == 0 || !strings.HasSuffix(stage.graphPath, ".rs") {
		return false
	}
	if _, imported := idx.deletionImporters[stage.graphPath]; !imported {
		if _, saved := idx.savedImporters[filepath.Clean(stage.absPath)]; !saved {
			return false
		}
	}
	before := len(stage.reuse)
	for _, e := range extractionEdges(stage.result) {
		if e.Kind != graph.EdgeCalls || e.Meta["rust_recv_expr"] == nil {
			continue
		}
		delete(stage.reuse, reuseKey{
			from: e.From, kind: e.Kind, recv: edgeReceiverType(e),
			qualifier: edgeBindingQualifier(e).reuseKey(), name: reuseIdentifier(graph.UnresolvedName(e.To)),
		})
	}
	return len(stage.reuse) != before
}

// withoutEdgesRecordedAt drops, from an in-edge index, the edges recorded at
// the given graph paths.
func withoutEdgesRecordedAt(in map[string][]*graph.Edge, paths map[string]struct{}) map[string][]*graph.Edge {
	if len(paths) == 0 || len(in) == 0 {
		return in
	}
	out := make(map[string][]*graph.Edge, len(in))
	for id, edges := range in {
		kept := edges[:0:0]
		for _, e := range edges {
			if e != nil {
				if _, reparsed := paths[e.FilePath]; reparsed {
					continue
				}
			}
			kept = append(kept, e)
		}
		out[id] = kept
	}
	return out
}
