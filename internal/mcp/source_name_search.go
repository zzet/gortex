package mcp

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
)

// Declaration lookup uses the same complete current corpus proof as text
// search. Its results contain parser facts rather than relationship metadata.
func (s *Server) handleSourceSearchSymbols(ctx context.Context, req mcp.CallToolRequest, view *requestView, query string, pf pathFilterResult, resolved ResolvedScope) (*mcp.CallToolResult, error) {
	parentCtx := ctx
	deadline, requested := s.sourceSearchDeadline(time.Now(), ctx, view)
	if requested {
		// The default bounds reading the files, not parsing them. In a large
		// repository the ones that may hold the name take longer than that, and
		// this search has no partial answer to give instead.
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	fq, paths := pf.fq, pf.paths
	corpus, err := s.sourceSearchSnapshot(withSourceSearchDeadline(ctx, deadline), view, paths, resolved)
	if err != nil {
		if errors.Is(err, indexer.ErrSourceSearchBudget) {
			return s.fallbackSourceSearch(withSourceSearchFallbackDeadline(parentCtx, deadline), req, view, s.handleSearchSymbols)
		}
		return mcp.NewToolResultError("search_symbols: " + err.Error()), nil
	}
	idx := s.sourceSearchIndexer(view)
	needle := strings.ToLower(query)
	prefilter := needle
	if at := strings.LastIndexAny(prefilter, ".:"); at >= 0 {
		prefilter = prefilter[at+1:]
	}
	nodes := make([]*graph.Node, 0)
	scanned, parsed := 0, 0
	expired := func() (*mcp.CallToolResult, error) {
		if err := parentCtx.Err(); err != nil {
			return nil, err // the request itself ended
		}
		return mcp.NewToolResultError(fmt.Sprintf(
			"search_symbols: %v, files parsed: %d; set a later wait_deadline or a narrower path", ctx.Err(), parsed)), nil
	}
	for _, file := range corpus.files {
		if ctx.Err() != nil {
			return expired()
		}
		// Qualified names may be synthesized from package/receiver facts.
		// Some languages allow escape spelling in identifiers. Go identifiers
		// are literal UTF-8, so escapes in strings do not require extraction.
		graphPath := sourceSearchGraphPath(view, file.path)
		extractor, source, ok, prepareErr := idx.PrepareSourceDeclaration(file.abs, graphPath, file.content)
		if prepareErr != nil {
			return s.fallbackSourceSearch(ctx, req, view, s.handleSearchSymbols)
		}
		if !ok {
			continue
		}
		scanned++
		raw := string(source)
		escapedIdentifierPossible := extractor.Language() != "go" && (strings.Contains(raw, "\\u") || strings.Contains(raw, "\\U"))
		if prefilter != "" && !escapedIdentifierPossible && !strings.Contains(strings.ToLower(raw), prefilter) {
			continue
		}
		result, parseErr := parser.Extract(extractor, graphPath, source, parser.ExtractionOptions{})
		parsed++
		if parseErr != nil {
			if result != nil {
				result.ReleaseTree()
			}
			return s.fallbackSourceSearch(ctx, req, view, s.handleSearchSymbols)
		}
		if result == nil {
			return s.fallbackSourceSearch(ctx, req, view, s.handleSearchSymbols)
		}
		indexer.NormalizeSourceDeclarations(result, source)
		for _, node := range result.Nodes {
			if node == nil || (!strings.Contains(strings.ToLower(node.Name), needle) && !strings.Contains(strings.ToLower(node.QualName), needle) && !strings.Contains(strings.ToLower(node.RetrievalMetadata().QualName), needle)) {
				continue
			}
			node.RepoPrefix, node.WorkspaceID, node.ProjectID = view.sourceRepoPrefix, idx.WorkspaceID(), idx.ProjectID()
			nodes = append(nodes, node)
		}
		result.ReleaseTree()
	}
	kind := strings.TrimSpace(req.GetString("kind", ""))
	if kind == "" {
		kind = fq.Kind
	}
	flavor := strings.TrimSpace(req.GetString("flavor", ""))
	if flavor == "" {
		flavor = fq.Flavor
	}
	kind, movedFlavor := reclassifyKindFlavor(kind)
	if movedFlavor != "" {
		if flavor != "" {
			flavor += ","
		}
		flavor += movedFlavor
	}
	nodes = filterNodes(nodes, resolved.RepoAllow)
	nodes = filterNodesByKind(nodes, kind)
	nodes = applyFieldFilters(nodes, fq)
	if flavor != "" {
		nodes = applyFlavorFilter(nodes, flavor)
	}
	nodes = filterNodesByCorpus(nodes, corpusCode)
	if len(paths) > 0 {
		nodes = applyPathFilter(nodes, paths, scopedRepoPrefixes(pf.tracked, resolved.RepoAllow)...)
	}
	// Parameters and locals carry the name they bind, so a bare name matches
	// every one of them: they follow the declarations, as in ranked search,
	// unless the query spells a binding ID.
	demoteBindings := !strings.Contains(query, "#")
	sort.SliceStable(nodes, func(i, j int) bool {
		a, b := nodes[i], nodes[j]
		if demoteBindings {
			if bindA, bindB := graph.IsBindingKind(a.Kind), graph.IsBindingKind(b.Kind); bindA != bindB {
				return bindB
			}
		}
		exactA := strings.EqualFold(a.Name, query) || strings.EqualFold(a.QualName, query) || strings.EqualFold(a.RetrievalMetadata().QualName, query)
		exactB := strings.EqualFold(b.Name, query) || strings.EqualFold(b.QualName, query) || strings.EqualFold(b.RetrievalMetadata().QualName, query)
		if exactA != exactB {
			return exactA
		}
		if a.FilePath != b.FilePath {
			return a.FilePath < b.FilePath
		}
		if a.StartLine != b.StartLine {
			return a.StartLine < b.StartLine
		}
		return a.ID < b.ID
	})
	nodes, _ = diversifyByFile(nodes, nil, req.GetInt("max_per_file", defaultMaxPerFile))
	if ctx.Err() != nil {
		return expired()
	}
	limit := req.GetInt("limit", 20)
	if limit <= 0 {
		limit = 20
	}
	offset := min(max(0, decodeCursor(req.GetString("cursor", ""))), len(nodes))
	end := offset + min(limit, len(nodes)-offset)
	results := make([]map[string]any, 0, end-offset)
	for _, node := range s.withAbsPaths(ctx, nodes[offset:end]) {
		results = append(results, node.Brief())
	}
	// Pagination limits returned rows, not the declaration scan.
	evidence := corpus.evidence(scanned, "")
	evidence["files_parsed"] = parsed
	response := map[string]any{
		"results": results, "total": len(nodes), "truncated": end < len(nodes),
		"ranking": "lexical_name", "query_class": "symbol",
		"source_evidence": evidence,
	}
	if end < len(nodes) {
		response["next_cursor"] = encodeTaggedCursor(end, "source")
	}
	if err := s.validateSourceCheckoutIdentity(ctx, view); err != nil {
		return mcp.NewToolResultError("search_symbols: " + err.Error()), nil
	}
	if ctx.Err() != nil {
		return expired()
	}
	if view.freshness != nil {
		view.freshness.fresh = true
	}
	return s.respondScopedJSONOrTOON(ctx, req, response, resolved)
}
