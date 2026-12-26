package mcp

import (
	"context"
	"sort"
	"strings"

	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// This file owns enclosing-scope resolution shared across the search
// and AST tools: the per-file line->symbol index (fileSymbolIndex)
// and the enclosing-owner derivation (enclosingName). search_ast,
// search_text, search_symbols, and the analyze-* detectors all need
// to answer "which symbol contains this?" -- they share this code so
// the answer stays consistent.

const astPostMatchFileLimit = 64

// astPostMatchSymbolLookupContext builds enclosing-symbol indexes only for the
// first 64 distinct files that survived a caller's stable ordering and result
// limit. Enrichment reads through the request reader, so a call carrying an
// editor overlay attributes its matches to the buffer's symbols.
func (s *Server) astPostMatchSymbolLookupContext(
	ctx context.Context,
	count int,
	pathAt func(int) string,
) astquery.SymbolLookup {
	if s == nil || count <= 0 || pathAt == nil || ctx.Err() != nil {
		return nil
	}
	reader := s.readerFor(ctx)
	if reader == nil {
		return nil
	}
	paths := make([]string, 0, astPostMatchFileLimit)
	admitted := make(map[string]struct{}, astPostMatchFileLimit)
	for index := 0; index < count && len(paths) < astPostMatchFileLimit; index++ {
		path := pathAt(index)
		if path == "" {
			continue
		}
		if _, duplicate := admitted[path]; duplicate {
			continue
		}
		admitted[path] = struct{}{}
		paths = append(paths, path)
	}
	if len(paths) == 0 {
		return nil
	}
	indexes := s.verifyFileIndexesWithCheck(
		ctx, reader, paths, query.QueryOptions{}, nil,
	)
	return func(path string, line int) (string, string) {
		if _, ok := admitted[path]; !ok {
			return "", ""
		}
		idx := indexes[path]
		if idx == nil || idx.saturated {
			return "", ""
		}
		return idx.find(line)
	}
}

func (s *Server) enrichASTMatchesContext(ctx context.Context, matches []astquery.Match) {
	for index := range matches {
		matches[index].SymbolID = ""
		matches[index].SymbolName = ""
		matches[index].AttributionWithheld = false
	}
	if s == nil || len(matches) == 0 {
		return
	}
	reader := s.readerFor(ctx)
	if reader == nil || ctx.Err() != nil {
		for index := range matches {
			matches[index].AttributionWithheld = true
		}
		return
	}
	paths := make([]string, 0, astPostMatchFileLimit)
	admitted := make(map[string]struct{}, astPostMatchFileLimit)
	byPath := make(map[string][]int, astPostMatchFileLimit)
	for i := range matches {
		path := matches[i].File
		if path == "" {
			continue
		}
		if _, ok := admitted[path]; !ok {
			if len(paths) >= astPostMatchFileLimit {
				continue
			}
			admitted[path] = struct{}{}
			paths = append(paths, path)
		}
		gp := graphPathKey(path)
		byPath[gp] = append(byPath[gp], i)
	}
	if len(paths) == 0 {
		for index := range matches {
			matches[index].AttributionWithheld = true
		}
		return
	}
	checkASTFile := func(path string, raw []byte) bool {
		idxs := byPath[graphPathKey(path)]
		if len(idxs) == 0 {
			return true
		}
		diskHash := blake3.Sum256(raw)
		for _, idx := range idxs {
			if matches[idx].SourceHash != diskHash {
				return false
			}
		}
		return true
	}
	projectedReader, boundPending := s.bindPendingFiles(ctx, reader, "", "", paths, false)
	indexes := s.verifyFileIndexesWithProofs(ctx, projectedReader, reader, boundPending, paths, query.QueryOptions{}, nil, checkASTFile)
	for i := range matches {
		m := &matches[i]
		if m.File == "" {
			m.AttributionWithheld = true
			continue
		}
		if _, ok := admitted[m.File]; !ok {
			m.AttributionWithheld = true
			continue
		}
		idx := fileSymbolIndexForPath(indexes, m.File)
		if idx == nil || idx.saturated {
			m.AttributionWithheld = true
			continue
		}
		if m.Line == m.EndLine && m.EndCol-m.Column == len(m.Text) {
			if owner, found := idx.rustDeclarationAt(m.Line, m.Column, m.Text, false); found {
				if owner == nil {
					m.AttributionWithheld = true
				} else {
					m.SymbolID, m.SymbolName = owner.ID, owner.Name
				}
				continue
			}
		}
		endLine := m.EndLine
		if endLine < m.Line {
			endLine = m.Line
		} else if endLine > m.Line && m.EndCol == 0 {
			endLine--
		}
		owner, ambiguous := idx.smallestEnclosingRange(m.Line, endLine)
		if ambiguous {
			m.AttributionWithheld = true
		} else if owner != nil {
			m.SymbolID = owner.ID
			m.SymbolName = owner.Name
		}
	}
}

func (s *Server) enrichASTSymbolIDsContext(
	ctx context.Context,
	count int,
	pathAt func(int) string,
	lineAt func(int) int,
	set func(int, string),
) {
	if pathAt == nil || lineAt == nil || set == nil {
		return
	}
	lookup := s.astPostMatchSymbolLookupContext(ctx, count, pathAt)
	for index := 0; index < count; index++ {
		id := ""
		if lookup != nil {
			id, _ = lookup(pathAt(index), lineAt(index))
		}
		set(index, id)
	}
}

// fileSymbolIndex is the per-file lookup used by the SymbolLookup
// closure. We keep symbols sorted by [StartLine, EndLine] descending
// width so `find` returns the deepest enclosing scope (a closure
// inside a method beats the method itself).
type fileSymbolIndex struct {
	syms              []*graph.Node
	fileNode          *graph.Node
	saturated         bool
	strictAttribution bool
}

func (i *fileSymbolIndex) add(n *graph.Node) { i.syms = append(i.syms, n) }

func (i *fileSymbolIndex) finalise() {
	sort.Slice(i.syms, func(a, b int) bool {
		if i.syms[a].StartLine != i.syms[b].StartLine {
			return i.syms[a].StartLine < i.syms[b].StartLine
		}
		// For nodes at the same start line, narrowest-first so the deepest
		// scope wins. Equal line ranges are not distinguishable without byte
		// positions, so canonical identity supplies a deterministic final tie.
		spanA := i.syms[a].EndLine - i.syms[a].StartLine
		spanB := i.syms[b].EndLine - i.syms[b].StartLine
		if spanA != spanB {
			return spanA < spanB
		}
		return i.syms[a].ID < i.syms[b].ID
	})
}

// rustDeclarationAt checks the name token, not a spelling in an attribute,
// signature or body. With only a line citation (-1), several declarations on
// that line are ambiguous; never let the lexical order of impl IDs decide.
func (i *fileSymbolIndex) rustDeclarationAt(line, column int, name string, omitClosures bool) (*graph.Node, bool) {
	if i == nil || i.saturated || len(i.syms) == 0 || i.syms[0].Language != "rust" {
		return nil, false
	}
	at := sort.Search(len(i.syms), func(j int) bool { return i.syms[j].StartLine >= line })
	var found *graph.Node
	for _, n := range i.syms[at:] {
		if n.StartLine != line {
			break
		}
		if omitClosures && n.Kind == graph.KindClosure {
			continue
		}
		if n.EndColumn == 0 || n.Language != "rust" || column >= 0 && (n.StartColumn != column || n.Name != name) {
			continue
		}
		if found != nil && found.ID != n.ID {
			return nil, true
		}
		found = n
	}
	return found, found != nil
}

// A text hit describes a whole line. Only a unique literal supplies an
// exact byte position; otherwise the usual strict line rules still apply.
func (i *fileSymbolIndex) findText(line int, text, literal string) (string, string) {
	if literal != "" && len(i.syms) != 0 && i.syms[0].Language == "rust" {
		if col := strings.Index(text, literal); col >= 0 && col == strings.LastIndex(text, literal) {
			if n, found := i.rustDeclarationAt(line, col, literal, false); found {
				if n == nil {
					return "", ""
				}
				return n.ID, n.Name
			}
		}
	}
	return i.find(line)
}

// smallestEnclosing returns the narrowest symbol whose [StartLine,
// EndLine] range covers `line`, or nil when no symbol does. Lines are
// 1-based; graph nodes store the same convention. syms is sorted by
// StartLine ascending, so the scan can stop once StartLine passes line.
func (i *fileSymbolIndex) smallestEnclosing(line int) *graph.Node {
	if i == nil || i.saturated {
		return nil
	}
	if i.strictAttribution {
		owner, _ := i.smallestEnclosingRange(line, line)
		return owner
	}
	return i.enclosingLine(line, false)
}

func (i *fileSymbolIndex) enclosingLine(line int, omitClosures bool) *graph.Node {
	if n, found := i.rustDeclarationAt(line, -1, "", omitClosures); found {
		return n
	}
	var best *graph.Node
	bestSpan := int(^uint(0) >> 1)
	for _, n := range i.syms {
		if n.StartLine > line {
			break
		}
		if n.EndLine < line || omitClosures && n.Kind == graph.KindClosure {
			continue
		}
		span := n.EndLine - n.StartLine
		if best == nil || span < bestSpan {
			best = n
			bestSpan = span
		}
	}
	return best
}

// smallestEnclosingRange returns the unique narrowest symbol covering
// [startLine, endLine], or (nil, ambiguous) when either no symbol covers the
// range (ambiguous=false) or line coordinates alone cannot unambiguously
// establish ownership (ambiguous=true: saturated index, equal-span ties,
// partially overlapping siblings, shared start-line or non-type shared
// end-line siblings, or closure boundary lines).
func (i *fileSymbolIndex) smallestEnclosingRange(startLine, endLine int) (*graph.Node, bool) {
	if i == nil || i.saturated || startLine <= 0 {
		return nil, i != nil && i.saturated
	}
	if endLine < startLine {
		endLine = startLine
	}
	var best *graph.Node
	bestSpan := int(^uint(0) >> 1)
	for _, n := range i.syms {
		if n.StartLine > startLine {
			break
		}
		if n.EndLine < endLine {
			continue
		}
		span := n.EndLine - n.StartLine
		if best == nil || span < bestSpan {
			best = n
			bestSpan = span
		}
	}
	if best == nil {
		return nil, false
	}
	if best.Kind == graph.KindClosure && (startLine == best.StartLine || endLine == best.EndLine) {
		return nil, true
	}
	for _, other := range i.syms {
		if other.StartLine > startLine {
			break
		}
		if other.EndLine < endLine || other.ID == best.ID {
			continue
		}
		if other.StartLine == best.StartLine && other.EndLine == best.EndLine {
			return nil, true
		}
		if other.StartLine > best.StartLine || other.EndLine < best.EndLine {
			return nil, true
		}
		if other.StartLine == best.StartLine && startLine == best.StartLine {
			return nil, true
		}
		if other.EndLine == best.EndLine && endLine == best.EndLine &&
			other.Kind != graph.KindType && other.Kind != graph.KindInterface {
			return nil, true
		}
	}
	return best, false
}

// find returns (symbol_id, name) for the smallest enclosing symbol
// whose [StartLine, EndLine] range covers `line`.
func (i *fileSymbolIndex) find(line int) (string, string) {
	best := i.smallestEnclosing(line)
	if best == nil {
		return "", ""
	}
	return best.ID, best.Name
}

// enclosingForRange returns the symbols that enclose any line in the
// inclusive [start, end] range, choosing the smallest enclosing symbol
// at each covered line — so a range inside one function yields that
// function, while a range spanning two functions yields both. Results
// are deduplicated by node ID and returned in first-seen (top-down)
// order. A degenerate range (end < start) collapses to the single
// start line.
func (i *fileSymbolIndex) enclosingForRange(start, end int) []*graph.Node {
	if i == nil {
		return nil
	}
	if end < start {
		end = start
	}
	seen := make(map[string]struct{})
	var out []*graph.Node
	for line := start; line <= end; line++ {
		best := i.smallestEnclosing(line)
		if best == nil {
			continue
		}
		if _, ok := seen[best.ID]; ok {
			continue
		}
		seen[best.ID] = struct{}{}
		out = append(out, best)
	}
	return out
}

// enclosingName derives the enclosing owner of a node -- the symbol
// the node is declared *inside* -- and returns its (id, name).
//
//   - For a method, the owner is its receiver type, recovered from
//     the EdgeMemberOf edge, or failing that from the node ID prefix
//     (the ID convention is "<file>::<Owner>.<method>").
//   - For a field, enum member, closure, or nested function, the
//     owner is whatever EdgeMemberOf points at -- the struct, enum,
//     or enclosing function.
//   - For everything else (a top-level function, type, package-level
//     variable) there is no enclosing owner; both return values are
//     empty.
//
// A nil node or reader yields two empty strings.
func enclosingName(n *graph.Node, g graph.Reader) (id, name string) {
	if n == nil {
		return "", ""
	}
	switch n.Kind {
	case graph.KindMethod, graph.KindField, graph.KindEnumMember,
		graph.KindClosure:
		// These kinds are always declared inside an owner.
	case graph.KindFunction:
		// A function is enclosed only when it is nested (a function
		// literal assigned inside another function); the EdgeMemberOf
		// lookup below detects that. A top-level function has none.
	default:
		return "", ""
	}

	// Primary path: the EdgeMemberOf edge records the structural
	// owner directly.
	if g != nil {
		for _, e := range g.GetOutEdges(n.ID) {
			if e.Kind != graph.EdgeMemberOf {
				continue
			}
			if owner := g.GetNode(e.To); owner != nil {
				return owner.ID, owner.Name
			}
			// The edge target may not be resolvable to a node (an
			// unresolved owner); still surface the ID.
			return e.To, graph.EnclosingShortName(e.To)
		}
	}

	// Fallback: derive the owner from the ID convention. This
	// covers method / field / enum-member / closure even when no
	// EdgeMemberOf edge was materialised.
	if ownerID, ownerName := graph.EnclosingFromID(n.ID, n.Kind); ownerName != "" {
		return ownerID, ownerName
	}
	return "", ""
}

const (
	localizationFileNodeLimit    = 1_024
	localizationFileRequestLimit = 4_096
)

var localizationFileIndexKinds = []graph.NodeKind{
	graph.KindFile, graph.KindFunction, graph.KindMethod, graph.KindClosure,
	graph.KindMacro, graph.KindType, graph.KindInterface,
}

// buildFileSymbolIndexForPaths builds one bounded fileSymbolIndex per file
// path. Compatibility callers without a request scope still use the same typed
// bounded projection; there is deliberately no GetFileNodes fallback.
func (s *Server) buildFileSymbolIndexForPaths(paths map[string]struct{}) map[string]*fileSymbolIndex {
	return s.buildFileSymbolIndexForPathsContext(context.Background(), paths)
}

func (s *Server) buildFileSymbolIndexForPathsContext(ctx context.Context, paths map[string]struct{}) map[string]*fileSymbolIndex {
	return s.buildFileSymbolIndexForPathsScopedContext(ctx, paths, query.QueryOptions{})
}

func (s *Server) buildFileSymbolIndexForPathsScopedContext(
	ctx context.Context,
	paths map[string]struct{},
	opts query.QueryOptions,
) map[string]*fileSymbolIndex {
	ordered := make([]string, 0, len(paths))
	for path := range paths {
		ordered = append(ordered, path)
	}
	sort.Strings(ordered)
	return s.buildFileSymbolIndexForOrderedPathsScopedContext(ctx, ordered, opts)
}

// buildFileSymbolIndexForOrderedPathsScopedContext preserves caller priority,
// applies request/session scope before each storage cap, and shares one strict
// node budget across the request. Saturated and unavailable paths retain an
// explicit marker so an exact lookup cannot fall through to a compatibility
// alias and misattribute an omitted narrower declaration.
func (s *Server) buildFileSymbolIndexForOrderedPathsScopedContext(
	ctx context.Context,
	paths []string,
	opts query.QueryOptions,
) map[string]*fileSymbolIndex {
	return s.buildFileSymbolIndexForOrderedPathsScopedReaderContext(
		ctx, s.readerFor(ctx), paths, opts,
	)
}

func (s *Server) buildFileSymbolIndexForOrderedPathsScopedReaderContext(
	ctx context.Context,
	reader graph.Reader,
	paths []string,
	opts query.QueryOptions,
) map[string]*fileSymbolIndex {
	if len(paths) == 0 {
		return nil
	}
	bounded, ok := reader.(graph.BoundedFileNodeReader)
	if reader == nil || !ok || ctx.Err() != nil {
		return saturatedFileSymbolIndexes(paths)
	}

	scope := s.localizationNodeScopeWithTests(ctx, opts, false, localizationFileIndexKinds...)
	out := make(map[string]*fileSymbolIndex, len(paths))
	budget := localizationFileBudgetFor(ctx)
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, duplicate := out[path]; duplicate {
			continue
		}
		if ctx.Err() != nil {
			return saturateMissingFileSymbolIndexes(out, paths)
		}
		limit := budget.reserve(localizationFileNodeLimit)
		if limit <= 0 {
			out[path] = &fileSymbolIndex{saturated: true}
			continue
		}
		page, err := bounded.FindFileNodesBounded(ctx, path, scope, limit)
		if err != nil || ctx.Err() != nil {
			return saturateMissingFileSymbolIndexes(out, paths)
		}
		consumed := page.Total
		if len(page.Nodes) > consumed {
			consumed = len(page.Nodes)
		}
		budget.finish(limit, consumed)
		if page.Truncated {
			out[path] = &fileSymbolIndex{saturated: true}
			continue
		}

		idx := &fileSymbolIndex{}
		for _, node := range page.Nodes {
			if node == nil {
				continue
			}
			if node.Kind == graph.KindFile {
				if idx.fileNode == nil || node.ID < idx.fileNode.ID {
					idx.fileNode = node
				}
				continue
			}
			idx.add(node)
		}
		if len(idx.syms) == 0 && idx.fileNode == nil {
			continue
		}
		idx.finalise()
		out[path] = idx
		for _, node := range page.Nodes {
			if node != nil && node.FilePath != "" {
				if _, exists := out[node.FilePath]; !exists {
					out[node.FilePath] = idx
				}
			}
		}
	}
	return out
}

func saturatedFileSymbolIndexes(paths []string) map[string]*fileSymbolIndex {
	return saturateMissingFileSymbolIndexes(make(map[string]*fileSymbolIndex, len(paths)), paths)
}

func saturateMissingFileSymbolIndexes(
	out map[string]*fileSymbolIndex,
	paths []string,
) map[string]*fileSymbolIndex {
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, complete := out[path]; !complete {
			out[path] = &fileSymbolIndex{saturated: true}
		}
	}
	return out
}
