package indexer

import (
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
// deleted files and paths no longer on disk, along with the reuse keys claimed
// by each importer's edges into the deleted files. Recording those keys before
// eviction lets the surviving importer reuse its unrelated confirmed links
// without allowing a surviving target of the same shape to stand in for a
// deleted one. The files the batch re-reads are named too: the deletion has
// dropped their links to the gone nodes, and an inert file would otherwise keep
// its stored rows without those links.
func (idx *Indexer) deletionImporterFiles(deleted []string) ([]string, map[string]map[reuseKey]struct{}) {
	if idx == nil || len(deleted) == 0 {
		return nil, nil
	}
	graphPaths := make([]string, 0, len(deleted))
	deletedGraph := make(map[string]struct{}, len(deleted))
	for _, rel := range deleted {
		gp := idx.prefixPath(filepath.ToSlash(rel))
		graphPaths = append(graphPaths, gp)
		deletedGraph[gp] = struct{}{}
	}
	nodesByID := make(map[string]*graph.Node)
	var ids []string
	for _, nodes := range idx.graph.GetFileNodesByPaths(graphPaths) {
		for _, node := range nodes {
			if node != nil && node.ID != "" {
				nodesByID[node.ID] = node
				ids = append(ids, node.ID)
			}
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	presentByAbs := map[string]bool{}
	poisoned := map[string]map[reuseKey]struct{}{}
	var callerOut map[string][]*graph.Edge
	var out []string
	prefix := ""
	if idx.repoPrefix != "" {
		prefix = idx.repoPrefix + "/"
	}
	for _, edges := range idx.graph.GetInEdgesByNodeIDs(ids) {
		for _, edge := range edges {
			if edge == nil || edge.FilePath == "" {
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
			present, checked := presentByAbs[abs]
			if !checked {
				info, err := os.Stat(abs)
				present = err == nil && !info.IsDir()
				// A build that proves its reads records the answer: an importer
				// skipped as gone is a payload that holds none of its rows.
				idx.contentProof.probe(abs, present, true)
				presentByAbs[abs] = present
				if present {
					out = append(out, abs)
					poisoned[abs] = make(map[reuseKey]struct{})
				}
			}
			if !present {
				continue
			}
			if edge.Kind == graph.EdgeCalls && edge.Line > 0 && edge.Meta != nil &&
				edge.Meta["dispatch"] == "override" && !isSemanticConfirmedCall(edge) {
				if callerOut == nil {
					callerOut = make(map[string][]*graph.Edge)
				}
				outs, ok := callerOut[edge.From]
				if !ok {
					outs = idx.graph.GetOutEdges(edge.From)
					callerOut[edge.From] = outs
				}
				shadowed := false
				for _, other := range outs {
					if other != nil && other.Line == edge.Line && isSemanticConfirmedCall(other) {
						if _, targetGone := nodesByID[other.To]; !targetGone {
							shadowed = true
							break
						}
					}
				}
				if shadowed {
					continue
				}
			}
			recordDeletedReuseKeys(poisoned[abs], edge, nodesByID[edge.To])
		}
	}
	sort.Strings(out)
	return out, poisoned
}

// recordDeletedReuseKeys records the reuse keys that e would claim or poison in
// captureIncrementalState / captureIncrementalStateFromView.
func recordDeletedReuseKeys(keys map[reuseKey]struct{}, e *graph.Edge, target *graph.Node) {
	if !reuseKeyClaimant(e) || target == nil || target.Name == "" {
		return
	}
	keys[reuseKey{
		from:      e.From,
		kind:      e.Kind,
		recv:      edgeReceiverType(e),
		qualifier: edgeBindingQualifier(e).reuseKey(),
		name:      reuseTargetName(e, target),
	}] = struct{}{}
	if e.Kind != graph.EdgeCalls || e.Meta == nil {
		return
	}
	addJSScopes := func(name string) {
		if name == "" {
			return
		}
		keys[reuseKey{from: e.From, kind: e.Kind, name: name, jsScope: jsScopeExact}] = struct{}{}
		keys[reuseKey{from: e.From, kind: e.Kind, name: name, jsScope: jsScopeModuleShadow}] = struct{}{}
	}
	if jsOtherShadow(e) {
		addJSScopes(target.Name)
		addJSScopes(stringMeta(e.Meta, graph.JSLexicalRequireLocalMeta))
		return
	}
	if e.Meta["via"] != nil {
		return
	}
	if local, _ := e.Meta[graph.JSBindingNameMeta].(string); local != "" {
		keys[reuseKey{from: e.From, kind: e.Kind, name: local, jsScope: jsScopeExact}] = struct{}{}
		return
	}
	if e.Meta[graph.JSAmbientShadowMeta] == graph.JSShadowModule {
		keys[reuseKey{from: e.From, kind: e.Kind, name: target.Name, jsScope: jsScopeModuleShadow}] = struct{}{}
	}
}

// forceReparse reports that filePath must be re-derived from source in this
// batch even when its bytes and stored fingerprints say it is unchanged.
func (idx *Indexer) forceReparse(filePath string) bool {
	return idx.forceReparseDropsResolutions(filePath) ||
		idx.keepsReparseResolutions(filePath) ||
		idx.isDeletionImporter(filePath)
}

func (idx *Indexer) keepsReparseResolutions(filePath string) bool {
	if len(idx.reparseKeepingResolutions) == 0 {
		return false
	}
	_, forced := idx.reparseKeepingResolutions[filepath.Clean(filePath)]
	return forced
}

func (idx *Indexer) isDeletionImporter(filePath string) bool {
	if len(idx.deletionImporters) == 0 {
		return false
	}
	_, ok := idx.deletionImporters[filepath.Clean(filePath)]
	return ok
}

func (idx *Indexer) deletedImporterReuseKeys(filePath string) map[reuseKey]struct{} {
	if len(idx.deletionImporters) == 0 {
		return nil
	}
	return idx.deletionImporters[filepath.Clean(filePath)]
}

func (idx *Indexer) poisonDeletionImporterReuse(filePath string, reuse map[reuseKey]*reuseVal) {
	if len(reuse) == 0 {
		return
	}
	for k := range idx.deletedImporterReuseKeys(filePath) {
		poisonReuse(reuse, k)
	}
}

// forceReparseDropsResolutions reports a forced re-parse whose prior
// resolutions must not be reused (forcedReparse): stale extractor inputs,
// retried failed JS/TS files, and the unchanged files a per-file delta
// re-derives because the change can move their rows.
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
