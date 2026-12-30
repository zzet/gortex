package indexer

import (
	"strings"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/artifacts"
	"github.com/zzet/gortex/internal/graph"
)

// contentLinkMinEdgeBudget is the floor on EdgeMotivates the doc->code linker
// may add. Above it the budget scales to 10% of the live edge count, so the
// derived why-layer can never approach doubling the graph.
const contentLinkMinEdgeBudget = 2000

// contentLinkEdgeBudget is the single authority bounding how many EdgeMotivates
// edges the content->code linker emits: max(2000, 10% of live edges).
func contentLinkEdgeBudget(edgeCount int) int {
	if scaled := edgeCount / 10; scaled > contentLinkMinEdgeBudget {
		return scaled
	}
	return contentLinkMinEdgeBudget
}

// linkContentToCode mints EdgeMotivates edges from content chunks (pdf / office
// / text KindDoc tagged data_class=content) to the code symbols their text
// names, reusing the artifact reference scanner (whole-token match, 4-char
// floor, 200 refs/chunk, 1 MiB scan cap). Same-repo edges are emitted here;
// because EdgeMotivates is registered in BaseKindsForCrossRepo, the
// DetectCrossRepoEdges pass that runs next mints the cross_repo_motivates
// parallel for any edge spanning a repo boundary. Bounded by a single edge
// budget so the why-layer cannot bloat the graph; over budget, it stops and
// logs rather than silently truncating.
func (idx *Indexer) linkContentToCode() {
	idx.linkContentToCodeOn(idx.graph)
}

// lazySymbolNameIndex builds the symbol-name index on first use and caches
// it, so a repository with no content chunks never pays for the full
// symbol scan. The index is scoped to repoPrefixes — the repositories of
// one workspace — so a document never links to a same-named symbol in a
// foreign workspace; the MultiIndexer global pass shares one holder per
// workspace, building each workspace's index at most once per pass. An
// empty repoPrefixes keeps the legacy union across all repositories (no
// repository identity to scope by).
type lazySymbolNameIndex struct {
	built        bool
	names        map[string][]artifacts.SymbolInfo
	repoPrefixes map[string]bool
}

func (l *lazySymbolNameIndex) get(g graph.Store) map[string][]artifacts.SymbolInfo {
	if !l.built {
		if len(l.repoPrefixes) == 0 {
			l.names = artifacts.SymbolNameIndex(g, "")
		} else {
			l.names = artifacts.SymbolNameIndexForRepos(g, l.repoPrefixes)
		}
		l.built = true
	}
	return l.names
}

// linkContentToCodeOn is linkContentToCode minting into an explicit store:
// the MultiIndexer global passes write through their caller-owned store
// (rebind-budget / refused-derivation wrappers), so the edges must land
// there rather than directly on idx.graph. Content bodies still resolve
// through this indexer's content searcher.
func (idx *Indexer) linkContentToCodeOn(g graph.Store) {
	idx.linkContentToCodeIndexed(g, &lazySymbolNameIndex{repoPrefixes: idx.contentLinkRepoPrefixes()})
}

// contentLinkRepoPrefixes scopes the direct (single-indexer) path to this
// indexer's own repository: a standalone indexer knows no workspace mates,
// so cross-repository same-workspace links are left to the MultiIndexer
// global pass, which supplies the full workspace prefix set.
func (idx *Indexer) contentLinkRepoPrefixes() map[string]bool {
	if idx.repoPrefix == "" {
		return nil
	}
	return map[string]bool{idx.repoPrefix: true}
}

// linkContentToCodeIndexed is linkContentToCodeOn with a caller-supplied
// lazy name index. The index and the edge budget are built only when emit
// first sees a non-empty content body and are reused for every subsequent
// chunk, so a repository without content chunks costs exactly one empty
// content scan.
func (idx *Indexer) linkContentToCodeIndexed(g graph.Store, names *lazySymbolNameIndex) {
	if g == nil {
		return
	}
	if names == nil {
		names = &lazySymbolNameIndex{}
	}

	var edges []*graph.Edge
	added := 0
	truncated := false
	var nameIndex map[string][]artifacts.SymbolInfo
	budget := 0
	initialized := false

	// emit scans one chunk's FULL body for symbol references and mints the
	// EdgeMotivates edges, honouring the single edge budget. Returns false
	// when the budget is exhausted (or no symbols exist) so the caller
	// stops the scan.
	emit := func(chunkID, filePath, text string) bool {
		if text == "" {
			return true
		}
		if !initialized {
			nameIndex = names.get(g)
			if len(nameIndex) == 0 {
				return false
			}
			budget = contentLinkEdgeBudget(g.EdgeCount())
			initialized = true
		}
		signal := mineDocSignal(text)
		for _, sym := range artifacts.ScanSymbolRefs([]byte(text), nameIndex) {
			if sym == chunkID {
				continue
			}
			if added >= budget {
				truncated = true
				return false
			}
			edges = append(edges, &graph.Edge{
				From: chunkID, To: sym, Kind: graph.EdgeMotivates,
				FilePath: filePath, Origin: graph.OriginTextMatched,
				Meta: map[string]any{"signal": signal},
			})
			added++
		}
		return true
	}

	idx.scanContentChunks(g, emit)

	if len(edges) > 0 {
		g.AddBatch(nil, edges)
	}
	if idx.logger == nil {
		return
	}
	if truncated {
		idx.logger.Warn("indexer: content->code linking hit the edge budget; remaining links dropped",
			zap.Int("budget", budget), zap.Int("emitted", added))
	} else if added > 0 {
		idx.logger.Info("indexer: content->code why-links emitted (global)", zap.Int("edges", added))
	}
}

// scanContentChunks streams this repository's content chunks (full bodies)
// to emit: from the disk content index when one exists, else from the
// section_text left on the doc nodes. emit returning false stops the scan.
func (idx *Indexer) scanContentChunks(g graph.Store, emit func(chunkID, filePath, text string) bool) {
	if cs := idx.contentSearcher(); cs != nil {
		// Disk path: read FULL section bodies from the content index — the
		// graph node keeps only a snippet — streamed so a content-heavy
		// repo's hundreds of thousands of sections never materialise here.
		// contentSearcher() resolves the disk sink even while idx.graph is
		// the in-memory shadow (where the content rows were streamed to disk).
		_ = cs.ScanContent(idx.repoPrefix, func(nodeID, filePath, body string) bool {
			return emit(nodeID, filePath, body)
		})
		return
	}
	// In-memory fallback: with no content index the full text is still on
	// the nodes (streamContentSections leans only when a content searcher
	// exists). Prefer the compound repo+content predicate; adapter stores
	// still enumerate only KindDoc rows and never snapshot the node corpus.
	visit := func(chunk *graph.Node) bool {
		if !graph.IsContentNode(chunk) || chunk.RepoPrefix != idx.repoPrefix {
			return true
		}
		text, _ := chunk.Meta["section_text"].(string)
		return emit(chunk.ID, chunk.FilePath, text)
	}
	if reader, ok := g.(graph.ContentNodeReader); ok {
		for _, chunk := range reader.GetRepoContentNodes(idx.repoPrefix) {
			if !visit(chunk) {
				break
			}
		}
	} else {
		for chunk := range g.NodesByKind(graph.KindDoc) {
			if !visit(chunk) {
				break
			}
		}
	}
}

// relinkContentToFiles re-mints EdgeMotivates from this repository's
// content documents to the symbols declared in graphPaths (files a save
// just rewrote) under the current scanner rules. A save evicts the file's
// nodes — and every edge touching them, the documents' why-links included
// — then re-adds fresh nodes, so without this pass the links would stay
// lost until the next full index. The name index is built only from the
// saved files' own symbols and chunks naming none of them are skipped by
// a substring prefilter, so no whole-graph symbol scan happens per save.
func (idx *Indexer) relinkContentToFiles(graphPaths []string) {
	if idx == nil || len(graphPaths) == 0 {
		return
	}
	g := idx.graph
	if g == nil {
		return
	}
	nameIndex := artifacts.SymbolInfosForFiles(g, graphPaths)
	if len(nameIndex) == 0 {
		return
	}
	names := make([]string, 0, len(nameIndex))
	for name := range nameIndex {
		names = append(names, name)
	}
	budget := contentLinkEdgeBudget(g.EdgeCount())
	var edges []*graph.Edge
	idx.scanContentChunks(g, func(chunkID, filePath, text string) bool {
		if text == "" {
			return true
		}
		mentions := false
		for _, name := range names {
			if strings.Contains(text, name) {
				mentions = true
				break
			}
		}
		if !mentions {
			return true
		}
		signal := mineDocSignal(text)
		for _, sym := range artifacts.ScanSymbolRefs([]byte(text), nameIndex) {
			if sym == chunkID {
				continue
			}
			if len(edges) >= budget {
				return false
			}
			edges = append(edges, &graph.Edge{
				From: chunkID, To: sym, Kind: graph.EdgeMotivates,
				FilePath: filePath, Origin: graph.OriginTextMatched,
				Meta: map[string]any{"signal": signal},
			})
		}
		return true
	})
	if len(edges) > 0 {
		g.AddBatch(nil, edges)
	}
}
