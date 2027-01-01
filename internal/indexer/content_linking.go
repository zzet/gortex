package indexer

import (
	"sort"
	"strings"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/artifacts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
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

// contentLinkScopeRepos returns the repository prefixes whose documents
// and symbols a save in this indexer may link between: the document's
// own workspace in multi-repo mode (the same scope the global pass
// uses), or just this repository standalone.
func (idx *Indexer) contentLinkScopeRepos() []string {
	if owner := idx.repositoryMutationOwner; owner != nil && idx.repoPrefix != "" {
		ws := idx.WorkspaceID()
		if ws == "" {
			ws = idx.repoPrefix
		}
		repos := owner.ReposInWorkspace(ws)
		repos[idx.repoPrefix] = true // never empty: an empty set means all repositories
		out := make([]string, 0, len(repos))
		for repo := range repos {
			out = append(out, repo)
		}
		sort.Strings(out)
		return out
	}
	return []string{idx.repoPrefix}
}

// contentDocsPresent reports whether any repository in repos holds
// content chunks, via the cheapest probe the store offers: the disk
// row-existence check first, the repo's content nodes next. A store
// offering neither is treated as having documents (proceed).
func (idx *Indexer) contentDocsPresent(g graph.Store, cs graph.ContentSearcher, repos []string) bool {
	for _, repo := range repos {
		if cs != nil {
			if p, ok := cs.(interface {
				ContentRepoHasRows(repoPrefix string) (bool, error)
			}); ok {
				if has, err := p.ContentRepoHasRows(repo); err == nil {
					if has {
						return true
					}
					continue
				}
			}
		}
		if r, ok := g.(graph.ContentNodeReader); ok {
			if len(r.GetRepoContentNodes(repo)) > 0 {
				return true
			}
			continue
		}
		return true
	}
	return false
}

// contentLinkRemainingBudget returns how many NEW EdgeMotivates links the
// save path may still add: the shared budget minus the content links
// already in the graph, plus the set of existing from->to pairs so
// re-minted duplicates do not consume it.
func contentLinkRemainingBudget(g graph.Store) (int, map[[2]string]bool) {
	pairs := make(map[[2]string]bool)
	isContent := make(map[string]bool)
	existing := 0
	for e := range g.EdgesByKind(graph.EdgeMotivates) {
		if e == nil {
			continue
		}
		content, ok := isContent[e.From]
		if !ok {
			content = graph.IsContentNode(g.GetNode(e.From))
			isContent[e.From] = content
		}
		if !content {
			continue
		}
		existing++
		pairs[[2]string{e.From, e.To}] = true
	}
	return contentLinkEdgeBudget(g.EdgeCount()) - existing, pairs
}

func mentionsAnyName(text string, names []string) bool {
	for _, name := range names {
		if strings.Contains(text, name) {
			return true
		}
	}
	return false
}

func (idx *Indexer) contentNodesOfRepo(g graph.Store, repo string) []*graph.Node {
	if r, ok := g.(graph.ContentNodeReader); ok {
		return r.GetRepoContentNodes(repo)
	}
	var out []*graph.Node
	for n := range g.NodesByKind(graph.KindDoc) {
		if n != nil && n.RepoPrefix == repo && graph.IsContentNode(n) {
			out = append(out, n)
		}
	}
	return out
}

// contentBodiesForChunks reads full bodies for the given content chunk
// nodes: point reads from the content index when available (the graph
// nodes themselves carry only a snippet on disk), a scoped scan as
// fallback, and the nodes' own section_text for in-memory stores.
func (idx *Indexer) contentBodiesForChunks(cs graph.ContentSearcher, chunks []*graph.Node) map[string]string {
	out := make(map[string]string, len(chunks))
	want := make(map[string]bool, len(chunks))
	ids := make([]string, 0, len(chunks))
	for _, c := range chunks {
		ids = append(ids, c.ID)
		want[c.ID] = true
	}
	if cs != nil {
		if br, ok := cs.(graph.ContentBodyReader); ok {
			if bodies, err := br.ContentBodies(ids); err == nil {
				for id, body := range bodies {
					if want[id] {
						out[id] = body
					}
				}
			}
		}
		if len(out) < len(chunks) {
			repos := make(map[string]bool)
			for _, c := range chunks {
				repos[c.RepoPrefix] = true
			}
			for repo := range repos {
				_ = cs.ScanContent(repo, func(nodeID, _, body string) bool {
					if want[nodeID] {
						out[nodeID] = body
					}
					return true
				})
			}
		}
		return out
	}
	for _, c := range chunks {
		if c.Meta != nil {
			if text, _ := c.Meta["section_text"].(string); text != "" {
				out[c.ID] = text
			}
		}
	}
	return out
}

// contentCandidateBodies returns the bodies (by chunk ID, with file
// paths) of chunks in repos that may mention any of names. On disk the
// candidates come from content-index searches per name and repo, with a
// streaming fallback when a search saturates its limit or point reads
// are unavailable; in memory the repo's chunk nodes are prefiltered by
// substring. Exact judgement is scanReferences' job downstream.
func (idx *Indexer) contentCandidateBodies(g graph.Store, cs graph.ContentSearcher, repos, names []string) (map[string]string, map[string]string) {
	bodies := make(map[string]string)
	fileByID := make(map[string]string)
	if cs != nil {
		const searchLimit = 1000
		cand := make(map[string]bool)
		truncated := false
		for _, repo := range repos {
			for _, name := range names {
				// Lower-case the query so search.Tokenize (used by
				// buildFTSMatch) does not split camelCase into broad OR
				// prefixes: FTS5 folds case and keeps the identifier as one
				// token, so the lookup is narrow and still finds names whose
				// first camel-case word is a single letter (xOffset).
				hits, err := cs.SearchContent(strings.ToLower(name), repo, searchLimit)
				if err != nil {
					continue
				}
				if len(hits) >= searchLimit {
					truncated = true
				}
				for _, h := range hits {
					cand[h.NodeID] = true
					fileByID[h.NodeID] = h.FilePath
				}
			}
		}
		if !truncated && len(cand) > 0 {
			if br, ok := cs.(graph.ContentBodyReader); ok {
				ids := make([]string, 0, len(cand))
				for id := range cand {
					ids = append(ids, id)
				}
				if got, err := br.ContentBodies(ids); err == nil {
					for id, body := range got {
						bodies[id] = body
					}
				}
			}
		}
		if truncated || len(bodies) < len(cand) {
			for _, repo := range repos {
				_ = cs.ScanContent(repo, func(nodeID, filePath, body string) bool {
					if cand[nodeID] || mentionsAnyName(body, names) {
						bodies[nodeID] = body
						fileByID[nodeID] = filePath
					}
					return true
				})
			}
		}
		return bodies, fileByID
	}
	for _, repo := range repos {
		for _, chunk := range idx.contentNodesOfRepo(g, repo) {
			if chunk.Meta == nil {
				continue
			}
			text, _ := chunk.Meta["section_text"].(string)
			if text != "" && mentionsAnyName(text, names) {
				bodies[chunk.ID] = text
				fileByID[chunk.ID] = chunk.FilePath
			}
		}
	}
	return bodies, fileByID
}

// contentLinkPriorNames reduces receipt evicted stub names (the plain
// Name and QualName forms ReceiptNamesForEvictedSymbol records) to the
// plain symbol names the content index keys by: the last dotted
// segment. Import-stub forms never name a symbol and are dropped.
func contentLinkPriorNames(prior []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, name := range prior {
		if i := strings.LastIndex(name, "."); i >= 0 {
			name = name[i+1:]
		}
		if name == "" || strings.ContainsAny(name, "::/") || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// docNodesInFiles reads only the document nodes of files where the store can:
// a save of a much-called function lists every caller file, and loading all
// their nodes costs more than the relink itself.
func docNodesInFiles(g graph.Store, files []string) []*graph.Node {
	if finder, ok := g.(graph.NodesInFilesByKindFinder); ok {
		return finder.NodesInFilesByKind(files, []graph.NodeKind{graph.KindDoc})
	}
	var out []*graph.Node
	for _, nodes := range g.GetFileNodesByPaths(files) {
		out = append(out, nodes...)
	}
	return out
}

// relinkContentToFiles re-judges the EdgeMotivates links a save may
// have invalidated, aiming to reproduce exactly what a fresh index of
// the final files would compute within the workspace scope. Two
// branches:
//
//   - Saved content documents: their chunks are rescanned against every
//     same-named symbol in the workspace scope (names harvested from the
//     new text), so edited mentions drop and add correctly.
//   - Names whose declaration set changed: what definitionPaths declare
//     now, plus what they declared before the save (priorNames, the
//     receipt's evicted names). changedPaths are the files that only
//     gained or lost edges, such as the callers of a saved function; they
//     declare what they declared before, so only their documents count. Existing links to those names survive
//     only when a rescan of the chunk against the FULL same-name
//     candidate set still yields them — a duplicate landing elsewhere
//     makes a bare mention ambiguous and its stale link is removed
//     (cross-repo parallel included), while a duplicate going away
//     restores the link. Only links the rescan rejects are removed, so
//     valid links never churn through the budget.
//
// New links draw on the remaining shared edge budget (existing content
// links counted after removals, so freed edges are reusable), and
// cross-repo parallels are materialised for the new edges. Returns the
// number of links changed (removed and added, parallels included) and
// the touched files, for topology accounting by the caller.
func (idx *Indexer) relinkContentToFiles(definitionPaths, changedPaths, priorNames []string) (int, []string) {
	graphPaths := appendUniqueSorted(definitionPaths, changedPaths...)
	if idx == nil || len(graphPaths) == 0 {
		return 0, nil
	}
	g := idx.graph
	if g == nil {
		return 0, nil
	}
	scope := idx.contentLinkScopeRepos()
	cs := idx.contentSearcher()
	if !idx.contentDocsPresent(g, cs, scope) {
		return 0, nil
	}

	var docChunks []*graph.Node
	for _, n := range docNodesInFiles(g, graphPaths) {
		if graph.IsContentNode(n) {
			docChunks = append(docChunks, n)
		}
	}

	// Names whose declaration set this save may have changed: what the
	// saved files declare now, plus what they declared before the save.
	affected := make(map[string]bool)
	for name := range artifacts.SymbolInfosForFiles(g, definitionPaths) {
		affected[name] = true
	}
	for _, name := range contentLinkPriorNames(priorNames) {
		affected[name] = true
	}
	scopeSet := make(map[string]bool, len(scope))
	for _, repo := range scope {
		scopeSet[repo] = true
	}
	touched := make(map[string]bool)
	changed := 0
	var affectedIndex map[string][]artifacts.SymbolInfo
	var affectedBodies map[string]string
	var affectedFiles map[string]string
	if len(affected) > 0 {
		names := make([]string, 0, len(affected))
		for name := range affected {
			names = append(names, name)
		}
		sort.Strings(names)
		affectedIndex = artifacts.SymbolInfosForNames(g, names, scope)

		// Enumerate existing links to affected names and remove the
		// ones a rescan of the chunk's body no longer yields. Chunks
		// whose bodies cannot be read keep their links unjudged.
		existing := make(map[string][]*graph.Edge)
		chunkNodes := make(map[string]*graph.Node)
		toNodes := make(map[string]*graph.Node)
		for e := range g.EdgesByKind(graph.EdgeMotivates) {
			if e == nil {
				continue
			}
			to, ok := toNodes[e.To]
			if !ok {
				to = g.GetNode(e.To)
				toNodes[e.To] = to
			}
			if to == nil || !affected[to.Name] {
				continue
			}
			from, ok := chunkNodes[e.From]
			if !ok {
				from = g.GetNode(e.From)
				chunkNodes[e.From] = from
			}
			if from == nil || !graph.IsContentNode(from) || !scopeSet[from.RepoPrefix] {
				continue
			}
			existing[e.From] = append(existing[e.From], e)
		}
		if len(existing) > 0 {
			chunks := make([]*graph.Node, 0, len(existing))
			for id := range existing {
				chunks = append(chunks, chunkNodes[id])
			}
			bodies := idx.contentBodiesForChunks(cs, chunks)
			var stale []*graph.Edge
			for id, edges := range existing {
				body := bodies[id]
				if body == "" {
					continue
				}
				desired := make(map[string]bool)
				for _, hit := range artifacts.ScanSymbolRefs([]byte(body), affectedIndex) {
					desired[hit] = true
				}
				for _, e := range edges {
					if !desired[e.To] {
						stale = append(stale, e)
					}
				}
			}
			if len(stale) > 0 {
				changed += graph.RemoveEdgesExact(g, stale)
				for _, e := range stale {
					if g.RemoveEdge(e.From, e.To, graph.EdgeCrossRepoMotivates) {
						changed++
					}
					touched[chunkNodes[e.From].FilePath] = true
					if to := toNodes[e.To]; to != nil && to.FilePath != "" {
						touched[to.FilePath] = true
					}
				}
			}
			affectedBodies = bodies
			affectedFiles = make(map[string]string, len(chunks))
			for _, c := range chunks {
				affectedFiles[c.ID] = c.FilePath
			}
		}

		// Restoration candidates: chunks mentioning affected names that
		// still have declarations in scope to link to.
		var searchNames []string
		for _, name := range names {
			if len(affectedIndex[name]) > 0 {
				searchNames = append(searchNames, name)
			}
		}
		if len(searchNames) > 0 {
			bodies, fileByID := idx.contentCandidateBodies(g, cs, scope, searchNames)
			if affectedBodies == nil {
				affectedBodies, affectedFiles = bodies, fileByID
			} else {
				for id, body := range bodies {
					if _, ok := affectedBodies[id]; !ok {
						affectedBodies[id] = body
					}
				}
				for id, file := range fileByID {
					if _, ok := affectedFiles[id]; !ok {
						affectedFiles[id] = file
					}
				}
			}
		}
	}

	// The budget is computed after removals, so freed edges are reusable.
	remaining, existingPairs := contentLinkRemainingBudget(g)

	var edges []*graph.Edge
	addedPairs := make(map[[2]string]bool)
	targetFiles := make(map[string]string)
	sourceFiles := make(map[string]bool)
	targetFileSet := make(map[string]bool)
	newCount := 0
	stopped := false
	register := func(index map[string][]artifacts.SymbolInfo) {
		for _, infos := range index {
			for _, info := range infos {
				targetFiles[info.ID] = info.FilePath
			}
		}
	}
	addHits := func(chunkID, filePath, text string, hits []string) {
		if stopped || text == "" {
			return
		}
		signal := mineDocSignal(text)
		for _, sym := range hits {
			if sym == chunkID {
				continue
			}
			pair := [2]string{chunkID, sym}
			if existingPairs[pair] || addedPairs[pair] {
				continue
			}
			if newCount >= remaining {
				stopped = true
				return
			}
			addedPairs[pair] = true
			newCount++
			edges = append(edges, &graph.Edge{
				From: chunkID, To: sym, Kind: graph.EdgeMotivates,
				FilePath: filePath, Origin: graph.OriginTextMatched,
				Meta: map[string]any{"signal": signal},
			})
			sourceFiles[filePath] = true
			if tf := targetFiles[sym]; tf != "" {
				targetFileSet[tf] = true
			}
		}
	}

	register(affectedIndex)
	if remaining > 0 && len(docChunks) > 0 {
		bodies := idx.contentBodiesForChunks(cs, docChunks)
		seen := make(map[string]bool)
		var names []string
		for _, body := range bodies {
			for _, tok := range artifacts.IdentifierTokens(body) {
				if !seen[tok] {
					seen[tok] = true
					names = append(names, tok)
				}
			}
		}
		full := artifacts.SymbolInfosForNames(g, names, scope)
		register(full)
		for _, chunk := range docChunks {
			text := bodies[chunk.ID]
			addHits(chunk.ID, chunk.FilePath, text, artifacts.ScanSymbolRefs([]byte(text), full))
		}
	}

	if remaining > 0 && !stopped && len(affectedIndex) > 0 {
		ids := make([]string, 0, len(affectedBodies))
		for id := range affectedBodies {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			addHits(id, affectedFiles[id], affectedBodies[id],
				artifacts.ScanSymbolRefs([]byte(affectedBodies[id]), affectedIndex))
			if stopped {
				break
			}
		}
	}

	if len(edges) > 0 {
		g.AddBatch(nil, edges)
	}
	for f := range sourceFiles {
		touched[f] = true
	}
	for f := range targetFileSet {
		touched[f] = true
	}
	if len(touched) == 0 {
		return 0, nil
	}
	files := make([]string, 0, len(touched))
	for f := range touched {
		files = append(files, f)
	}
	sort.Strings(files)
	cross := 0
	if len(edges) > 0 {
		cross = resolver.DetectCrossRepoEdgesForFiles(g, files)
	}
	return changed + newCount + cross, files
}
