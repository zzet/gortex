package mcp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
)

// sourceNameIndexLimit is how many declarations of a name the index is asked
// for when the files of a checkout cannot all be read.
const sourceNameIndexLimit = 100

// slowSourceReadRetry is how long name searches remember that the files of a
// checkout could not all be read, instead of spending the limit again.
const slowSourceReadRetry = 30 * time.Second

// partialReasonResourceBudget: the checkout holds more than a live search reads.
const partialReasonResourceBudget = "resource_budget"

// errSourceDeclarations: a file was read, but its declarations are unknown.
var errSourceDeclarations = errors.New("source declarations unavailable")

// Declaration lookup uses the same complete current corpus proof as text
// search. Its results contain parser facts rather than relationship metadata.
//
// When the files cannot all be read in time, the index says which of them hold
// the name. Those are read and parsed as usual, so that every row is still a
// declaration of this checkout, and the answer says that it is partial.
func (s *Server) handleSourceSearchSymbols(ctx context.Context, req mcp.CallToolRequest, view *requestView, query string, pf pathFilterResult, resolved ResolvedScope) (*mcp.CallToolResult, error) {
	parentCtx, started := ctx, time.Now()
	deadline, requested := s.sourceSearchDeadline(started, ctx, view)
	if requested {
		// The default bounds reading the files, not parsing them. In a large
		// repository the ones that may hold the name take longer than that.
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	fq, paths := pf.fq, pf.paths
	repos := scopedRepoPrefixes(pf.tracked, resolved.RepoAllow)
	scan := s.newSourceNameScan(view, query)
	failed := func(err error) (*mcp.CallToolResult, error) {
		if parentErr := parentCtx.Err(); parentErr != nil {
			return nil, parentErr // the request itself ended
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return mcp.NewToolResultError(fmt.Sprintf(
				"search_symbols: %v, files parsed: %d; set a later wait_deadline or a narrower path", err, scan.parsed)), nil
		}
		return mcp.NewToolResultError("search_symbols: " + err.Error()), nil
	}
	// This caller takes a complete, current answer or none.
	strict := view.sourceRequestFreshness.requireFresh && view.sourceRequestFreshness.requireExact ||
		slices.Contains(view.sourceCapabilities.required, graphview.CapSearchSymbols)
	// A path or a limit of the caller's own always gets the full search.
	remembers := !requested && !strict && len(paths) == 0
	partial := ""
	if remembers {
		partial = s.slowSourceReads.reason(view, started)
	}
	var corpus *sourceSearchCorpus
	var rest []sourceSearchFile
	if partial == "" {
		var err error
		corpus, err = s.sourceSearchSnapshot(withSourceSearchDeadline(ctx, deadline), view, paths, resolved)
		if err == nil {
			rest, err = scan.search(ctx, corpus.files, nil)
		}
		switch {
		case err == nil:
		case errors.Is(err, errSourceDeclarations):
			return s.fallbackSourceSearch(ctx, req, view, s.handleSearchSymbols)
		case errors.Is(err, indexer.ErrSourceSearchBudget):
			// The checkout's own index answers in full once it is ready.
			result, fallbackErr := s.fallbackSourceSearch(withSourceSearchFallbackDeadline(parentCtx, deadline), req, view, s.handleSearchSymbols)
			if strict || fallbackErr != nil || view.sourceFallback != nil || parentCtx.Err() != nil {
				return result, fallbackErr
			}
			partial = partialReasonResourceBudget
		case errors.Is(err, context.DeadlineExceeded) && !strict && parentCtx.Err() == nil:
			partial = freshReasonDeadlineExceeded
		default:
			return failed(err)
		}
		if partial != "" && remembers && !deadline.Before(started.Add(freshnessDefaultWait)) {
			s.slowSourceReads.note(view, partial)
		}
	}
	if partial != "" {
		// The limit is over, but these files are few. They get one of their own.
		until := time.Now().Add(freshnessDefaultWait)
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(parentCtx, until)
		defer cancel()
		known, err := s.indexedNameFiles(ctx, view, scan, query, paths, repos, resolved)
		if err == nil && corpus == nil {
			corpus, err = s.sourceSearchSnapshotOf(withSourceSearchDeadline(ctx, until), view, known, paths, resolved)
			if err == nil {
				rest = corpus.files
			}
		}
		if err == nil {
			_, err = scan.search(ctx, rest, known)
		}
		if err != nil {
			return failed(err)
		}
	}
	nodes := scan.nodes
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
		nodes = applyPathFilter(nodes, paths, repos...)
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
		if a.StartColumn != b.StartColumn {
			return a.StartColumn < b.StartColumn
		}
		return a.ID < b.ID
	})
	nodes, _ = diversifyByFile(nodes, nil, req.GetInt("max_per_file", defaultMaxPerFile))
	if err := ctx.Err(); err != nil {
		return failed(err)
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
	coverage := ""
	if partial != "" {
		coverage = "partial"
	}
	evidence := corpus.evidence(scan.scanned, coverage)
	evidence["files_parsed"] = scan.parsed
	response := map[string]any{
		"results": results, "total": len(nodes), "truncated": end < len(nodes),
		"ranking": "lexical_name", "query_class": "symbol",
		"source_evidence": evidence,
	}
	if partial != "" {
		evidence["partial_reason"] = partial
		response["count_is_exact"] = false
		note := "rows are current declarations of this checkout, but other files may hold more"
		if len(nodes) == 0 {
			note = "zero results does not establish absence; set a narrower path or a later wait_deadline to search every file"
		}
		response["partial_note"] = fmt.Sprintf("coverage is partial (%s); %s", partial, note)
	}
	if end < len(nodes) {
		response["next_cursor"] = encodeTaggedCursor(end, "source")
	}
	if err := s.validateSourceCheckoutIdentity(ctx, view); err != nil {
		return failed(err)
	}
	if err := ctx.Err(); err != nil {
		return failed(err)
	}
	if view.freshness != nil {
		view.freshness.fresh = partial == ""
		if partial != "" {
			view.freshness.reason = freshReasonDeadlineExceeded
		}
	}
	return s.respondScopedJSONOrTOON(ctx, req, response, resolved)
}

// sourceNameScan parses the files that may hold a name and keeps the
// declarations that do.
type sourceNameScan struct {
	view              *requestView
	idx               *indexer.Indexer
	needle, prefilter string
	nodes             []*graph.Node
	scanned, parsed   int
}

func (s *Server) newSourceNameScan(view *requestView, name string) *sourceNameScan {
	needle := strings.ToLower(name)
	return &sourceNameScan{
		view: view, idx: s.sourceSearchIndexer(view),
		needle: needle, prefilter: needle[strings.LastIndexAny(needle, ".:")+1:],
	}
}

func (n *sourceNameScan) matches(node *graph.Node) bool {
	return node != nil && !graph.IsRustAttribute(node) && (strings.Contains(strings.ToLower(node.Name), n.needle) ||
		strings.Contains(strings.ToLower(node.QualName), n.needle) ||
		strings.Contains(strings.ToLower(node.RetrievalMetadata().QualName), n.needle))
}

// search adds the matching declarations of files, and returns the files it did
// not get to when ctx ends. With known set the answer is partial anyway: it
// skips every other file and those whose declarations are unknown.
func (n *sourceNameScan) search(ctx context.Context, files []sourceSearchFile, known map[string]bool) ([]sourceSearchFile, error) {
	for i, file := range files {
		if err := ctx.Err(); err != nil {
			return files[i:], err
		}
		if known != nil && !known[file.path] {
			continue
		}
		// Qualified names may be synthesized from package/receiver facts.
		// Some languages allow escape spelling in identifiers. Go identifiers
		// are literal UTF-8, so escapes in strings do not require extraction.
		graphPath := sourceSearchGraphPath(n.view, file.path)
		extractor, source, ok, err := n.idx.PrepareSourceDeclaration(file.abs, graphPath, file.content)
		if err != nil {
			if known != nil {
				continue
			}
			return nil, errSourceDeclarations
		}
		if !ok {
			continue
		}
		n.scanned++
		raw := string(source)
		escapedIdentifierPossible := extractor.Language() != "go" && (strings.Contains(raw, "\\u") || strings.Contains(raw, "\\U"))
		if n.prefilter != "" && !escapedIdentifierPossible && !strings.Contains(strings.ToLower(raw), n.prefilter) {
			continue
		}
		result, err := parser.Extract(extractor, graphPath, source, parser.ExtractionOptions{})
		n.parsed++
		if err != nil || result == nil {
			if result != nil {
				result.ReleaseTree()
			}
			if known != nil {
				continue
			}
			return nil, errSourceDeclarations
		}
		indexer.NormalizeSourceDeclarations(result, source)
		for _, node := range result.Nodes {
			if !n.matches(node) {
				continue
			}
			node.RepoPrefix, node.WorkspaceID, node.ProjectID = n.view.sourceRepoPrefix, n.idx.WorkspaceID(), n.idx.ProjectID()
			n.nodes = append(n.nodes, node)
		}
		result.ReleaseTree()
	}
	return nil, nil
}

// indexedNameFiles names the files in which the index declares the name, and
// the files with edits it has not taken in yet. It asks the index that any
// other read of this session gets: the checkout's own once that is ready, the
// primary's until then. The index only says where to look.
func (s *Server) indexedNameFiles(ctx context.Context, view *requestView, scan *sourceNameScan, query string, paths, repos []string, resolved ResolvedScope) (map[string]bool, error) {
	// Only a search that takes a partial answer gets here, and it was already
	// found not to ask for contracts: it may read a withdrawn working tree.
	selectCtx := context.WithValue(ctx, linkedPendingReadKey{}, "search_symbols")
	if indexed, err := s.selectRequestView(selectCtx, view.requestedSelector, requestViewPolicy{}); err == nil && indexed != nil {
		defer indexed.close()
		ctx = withRequestView(ctx, indexed)
	}
	scope := queryOptionsForResolvedScope(resolved)
	scope.SkipVectorChannel = true
	applySearchPathFilter(&scope, normalizePathPrefixes(paths), repos)
	nodes, err := searchSymbolsScopedContextErr(ctx, s.engineFor(ctx), query, sourceNameIndexLimit, scope)
	if err != nil {
		return nil, err
	}
	files := make(map[string]bool, len(view.sourcePendingPaths))
	for _, node := range nodes {
		if scan.matches(node) {
			files[repoRelativePath(node)] = true
		}
	}
	for _, path := range view.sourcePendingPaths {
		files[path] = true
	}
	return files, nil
}

// slowSourceReads remembers the checkouts whose files a name search could not
// all read, and why.
type slowSourceReads struct {
	mu    sync.Mutex
	known map[slowSourceReadKey]slowSourceRead
}

type slowSourceReadKey struct{ root, incarnation string }

type slowSourceRead struct {
	reason string
	until  time.Time
}

func (r *slowSourceReads) reason(view *requestView, now time.Time) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	read := r.known[slowSourceReadKey{view.viewRoot, view.sourceCheckoutIncarnation}]
	if !now.Before(read.until) {
		return ""
	}
	return read.reason
}

func (r *slowSourceReads) note(view *requestView, reason string) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.known == nil {
		r.known = make(map[slowSourceReadKey]slowSourceRead)
	}
	maps.DeleteFunc(r.known, func(_ slowSourceReadKey, read slowSourceRead) bool { return !now.Before(read.until) })
	r.known[slowSourceReadKey{view.viewRoot, view.sourceCheckoutIncarnation}] = slowSourceRead{reason, now.Add(slowSourceReadRetry)}
}
