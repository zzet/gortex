package query

import (
	"context"
	"reflect"
	"sort"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// ViewLayerSource is one generation of a composed view's stack as candidate
// enumeration sees it.
//
// The composed reader answers every node and edge question for the whole
// stack, but it cannot answer a full-text one: a text index is a corpus, each
// generation carries its own rows, and a handle only ever matches the
// generation it is pinned to. So a search over a composed view enumerates
// candidates from every corpus in the stack — the indexed corpus through the
// engine's ordinary search provider, and one of these per generation on top of
// it — and composes the results the same way the reader composes rows.
//
// Layer is not the corpus's twin, it is the corpus's ownership claim: which
// paths the generation replaced or deleted and which identities it speaks for.
// It is the contract the composed reader itself applies, so masking a lower
// corpus's hits asks the same question the reader asks of a lower row.
type ViewLayerSource struct {
	// Search enumerates candidates from this generation alone.
	Search search.Backend
	// Layer is what this generation hides from everything below it.
	Layer graph.OverlayLayerReader
}

// WithViewLayers returns a clone that reads through the composed view reader r
// and enumerates candidates across every generation stacked in it.
//
// An empty layer slice is the base request: the clone is exactly what
// WithReader returns, and every search it serves takes the base path with no
// per-generation work at all.
func (e *Engine) WithViewLayers(r graph.Reader, layers []ViewLayerSource) *Engine {
	clone := e.WithReader(r)
	if clone == nil || len(layers) == 0 {
		return clone
	}
	clone.viewLayers = layers
	for _, source := range layers {
		if source.Layer != nil {
			clone.layers = append(clone.layers, source.Layer)
		}
	}
	return clone
}

// viewLayersActive reports whether this engine enumerates candidates across a
// composed view's stack rather than the base corpus alone.
func (e *Engine) viewLayersActive() bool { return len(e.viewLayers) > 0 }

// requestViewTextBatch asks one capable layer backend to search all non-nil
// peers in a single Store operation. The returned slices are copied into the
// original layer positions so nil layers and duplicate generations preserve
// their identities without sharing mutable slice storage.
//
// handled=false is reserved for an unsupported or mixed backend family. A
// capable backend treats a failed runtime read as handled so the caller
// can stop before attempting the sequential fallback.
func requestViewTextBatch(
	ctx context.Context,
	layers []ViewLayerSource,
	query string,
	limit int,
) ([][]search.SearchResult, bool) {
	results, handled, _ := requestViewTextBatchErr(ctx, layers, query, nil, limit, nil)
	return results, handled
}

// requestViewTextBatchErr is requestViewTextBatch narrowed to repoAllow. A
// non-nil settled is shown the exact-name hits of the store's generations,
// aligned with layers; when it returns true they are not searched by full text.
func requestViewTextBatchErr(
	ctx context.Context,
	layers []ViewLayerSource,
	query string,
	repoAllow []string,
	limit int,
	settled func(exact [][]search.SearchResult) bool,
) ([][]search.SearchResult, bool, error) {
	aligned := make([][]search.SearchResult, len(layers))
	peers := make([]search.Backend, 0, len(layers))
	positions := make([]int, 0, len(layers))
	var sequential []int
	for i, layer := range layers {
		if layer.Search == nil {
			continue
		}
		_, hasLegacyBatch := layer.Search.(search.ContextViewBatchSearcherBackend)
		_, hasErrorBatch := layer.Search.(search.ContextViewBatchSearchErrorBackend)
		if !hasLegacyBatch && !hasErrorBatch {
			sequential = append(sequential, i)
			continue
		}
		peers = append(peers, layer.Search)
		positions = append(positions, i)
	}
	if len(peers) == 0 {
		if len(sequential) != 0 {
			return nil, false, nil
		}
		return aligned, true, nil
	}
	var batched [][]search.SearchResult
	var handled bool
	if batcher, ok := peers[0].(search.ContextViewBatchExactFirstBackend); ok && settled != nil {
		var err error
		batched, handled, err = batcher.SearchViewBatchExactFirstErr(ctx, query, repoAllow, peers, limit, func(exact [][]search.SearchResult) bool {
			byLayer := make([][]search.SearchResult, len(layers))
			for i, hits := range exact {
				byLayer[positions[i]] = hits
			}
			return settled(byLayer)
		})
		if err != nil {
			return nil, true, err
		}
	} else if batcher, ok := peers[0].(search.ContextViewBatchSearchErrorBackend); ok {
		var err error
		batched, handled, err = batcher.SearchViewBatchContextErr(ctx, query, repoAllow, peers, limit)
		if err != nil {
			return nil, true, err
		}
	} else if batcher, ok := peers[0].(search.ContextViewBatchSearcherBackend); ok {
		batched, handled = batcher.SearchViewBatchContext(ctx, query, repoAllow, peers, limit)
	}
	if !handled {
		return nil, false, nil
	}
	if ctx.Err() != nil || len(batched) != len(peers) {
		return aligned, true, ctx.Err()
	}
	for i, results := range batched {
		aligned[positions[i]] = append([]search.SearchResult(nil), results...)
	}
	// Immutable pending-name corpora do not implement the store batch. They
	// must not disable batching/ranking of the persisted generations beside
	// them, and still occupy their original positions in the composed stack.
	for _, position := range sequential {
		if ctx.Err() != nil {
			return aligned, true, nil
		}
		results, err := requestTextSearchErr(ctx, layers[position].Search, query, limit)
		if err != nil {
			return nil, true, err
		}
		aligned[position] = results
	}
	return aligned, true, nil
}

// viewTextCandidates enumerates the text channel across the whole stack and
// returns one merged ranked list.
//
// base is what the engine's ordinary search provider returned for the indexed
// corpus; it enters the merge as the bottom source, and each generation in the
// stack is queried on its own handle above it. The three composition rules run
// before the merge: a candidate a higher generation speaks for is dropped, an
// identity two generations both returned is kept only from the higher one, and
// what survives is ordered by score when every source scores against the same
// table (mergeScoredSources), by rank position otherwise. Payload correctness
// is not this function's job — every surviving id is materialised through the
// composed reader by the caller, which also drops whatever the view hides that
// ownership alone did not catch.
func (e *Engine) viewTextCandidates(
	query string,
	limit int,
	base []search.SearchResult,
	refillBase func(int) []search.SearchResult,
) []search.SearchResult {
	return e.viewTextCandidatesContext(context.Background(), query, limit, base, refillBase)
}

// viewTextCandidatesContext enumerates the text channel across a composed
// view's stack. Store-backed corpora sharing one symbol table are merged by
// score; any corpus scoring on its own scale (such as a pending projection or
// an unscored base) is rank-merged against that score-merged list.
// Cancellation is terminal: once a source or refill observes it, no
// lower-priority source is queried.
func (e *Engine) viewTextCandidatesContext(
	ctx context.Context,
	query string,
	limit int,
	base []search.SearchResult,
	refillBase func(int) []search.SearchResult,
) []search.SearchResult {
	var refill func(int) ([]search.SearchResult, error)
	if refillBase != nil {
		refill = func(limit int) ([]search.SearchResult, error) { return refillBase(limit), nil }
	}
	results, _ := e.viewTextCandidatesContextErr(ctx, query, limit, base, refill, viewTextScope{})
	return results
}

// viewTextScope is what the caller knows about a composed-view text query
// that the corpora's answers do not show.
type viewTextScope struct {
	// repoAllow holds the request's repositories, empty for all of them. The
	// indexed corpus was searched narrowed to it, and so are the generations.
	repoAllow []string
	// baseUnscoped: repoAllow is non-empty, yet the indexed corpus was
	// searched without it (a base backend lacking scoped bundles).
	baseUnscoped bool
	// baseUnscored: the indexed corpus's hits came from a lane whose scores
	// are not the table's own, such as a fused text and vector answer.
	baseUnscored bool
}

func (e *Engine) viewTextCandidatesContextErr(
	ctx context.Context,
	query string,
	limit int,
	base []search.SearchResult,
	refillBase func(int) ([]search.SearchResult, error),
	scope viewTextScope,
) ([]search.SearchResult, error) {
	ctx = liveRequestContext(ctx)
	if ctx.Err() != nil || limit <= 0 {
		return nil, ctx.Err()
	}

	fetch := limit
	if len(base) > fetch {
		fetch = len(base)
	}
	raw := make([][]search.SearchResult, len(e.viewLayers)+1)
	exhausted := make([]bool, len(raw))
	fullText := make([]bool, len(raw))
	raw[0] = base
	exhausted[0] = refillBase == nil || len(base) < fetch
	for i, layer := range e.viewLayers {
		if layer.Search == nil {
			exhausted[i+1] = true
		}
	}
	scored, sharedCores := e.viewScoredCorpora(scope.baseUnscored && len(base) > 0)
	// The exact-name rule needs every corpus scored against the same table,
	// searched under the same scope, and every mask that later hides a hit.
	// The batch searches the generations under the scope of the indexed
	// corpus, so no exact hit is out of scope unless the base corpus itself
	// fell back to an unscoped search. A mask the stack does not carry (an
	// editor buffer over the view) hides a hit only at materialisation, after
	// the rule has acted on it.
	exactTier := sharedCores && allViewCorporaScored(scored) && (!scope.baseUnscoped || len(base) == 0) && !e.layersBeyondView()
	// A visible exact hit anywhere in the stack drops every full-text hit, so
	// the generations are asked for exact names before any of them is ranked.
	var exactSettles func([][]search.SearchResult) bool
	if exactTier {
		exactSettles = func(exact [][]search.SearchResult) bool {
			hits := append([][]search.SearchResult{base}, exact...)
			visible := append([][]search.SearchResult(nil), hits...)
			e.composeViewSources(visible)
			return keepExactNameTier(hits, visible)
		}
	}
	batched, handled, err := requestViewTextBatchErr(ctx, e.viewLayers, query, scope.repoAllow, fetch, exactSettles)
	if err != nil {
		return nil, err
	}
	if !handled {
		// Layers read one by one are rank-merged.
		sharedCores, exactTier = false, false
	}
	if handled {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for i, layer := range e.viewLayers {
			if layer.Search == nil {
				continue
			}
			raw[i+1] = batched[i]
			exhausted[i+1] = len(raw[i+1]) < fetch
		}
	} else {
		for i, layer := range e.viewLayers {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if layer.Search == nil {
				continue
			}
			raw[i+1], err = requestTextSearchErr(ctx, layer.Search, query, fetch)
			if err != nil {
				return nil, err
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			exhausted[i+1] = len(raw[i+1]) < fetch
		}
	}

	// viewSourceBackend is the backend that answered source i: the indexed
	// corpus's own backend for source 0, each generation's handle above it.
	viewSourceBackend := func(source int) search.Backend {
		if source == 0 {
			if e.viewExcludesBase {
				return nil
			}
			return e.getSearch()
		}
		return e.viewLayers[source-1].Search
	}

	// fallThrough re-reads a corpus that answered with the exact-name tier but
	// whose exact hits a generation above it masks. A fresh index of the
	// composed tree has no symbol of that name, so it falls through to the
	// full-text tier; the short circuit here never read those fuzzy hits, and
	// without this the view would lose them. It runs only under exactTier,
	// which is off during an edit (a pending corpus), when the indexed corpus
	// fell back to an unscoped search, and when an editor buffer sits above
	// the view. Every re-read keeps the request's repositories.
	fallThrough := func(fetch int) error {
		if !exactTier {
			return nil
		}
		hasExact := false
		for i := range raw {
			if !fullText[i] && exactNameAnswer(raw[i]) {
				hasExact = true
				break
			}
		}
		if !hasExact {
			return nil
		}
		composed := append([][]search.SearchResult(nil), raw...)
		e.composeViewSources(composed)
		for i := range composed {
			if len(composed[i]) > 0 && exactNameAnswer(raw[i]) {
				return nil // the exact-name tier still answers for the view
			}
		}
		for i := range raw {
			if fullText[i] || !exactNameAnswer(raw[i]) {
				continue
			}
			// Mark before the read so an unsupported backend is not retried.
			fullText[i] = true
			results, handled, err := requestFullTextTierErr(ctx, viewSourceBackend(i), query, scope.repoAllow, fetch)
			if err != nil {
				return err
			}
			if !handled {
				continue
			}
			raw[i] = results
			exhausted[i] = len(raw[i]) < fetch
		}
		return nil
	}

	// complete reports that merged already holds the view's whole answer
	// within limit, so no source needs a deeper read. Otherwise deepen marks the
	// sources to read deeper: all that have more, except those with no unread hit
	// that can score above the page's lowest entry. Ties are not read.
	deepen := make([]bool, len(raw))
	compose := func() (sources [][]search.SearchResult, merged []search.SearchResult, complete bool) {
		sources = append([][]search.SearchResult(nil), raw...)
		e.composeViewSources(sources)
		for i := range deepen {
			deepen[i] = !exhausted[i]
		}
		if !sharedCores {
			merged = MergeRankedSources(sources, func(r search.SearchResult) string { return r.ID })
			return sources, merged, len(merged) >= limit
		}
		// An exact answer is taken as complete. Each corpus returns at most
		// fetch exact hits, so a name with more declarations than that whose
		// first hits are masked can come back short.
		if exactTier && keepExactNameTier(raw, sources) {
			merged, _, _ = mergeViewSources(sources, scored, limit)
			return sources, merged, true
		}
		merged, floor, floorKnown := mergeViewSources(sources, scored, limit)
		if len(merged) >= limit {
			for i, hits := range raw {
				if scored[i] && !exactNameAnswer(hits) && scoredSourceFinal(hits, floor, floorKnown) {
					deepen[i] = false
				}
			}
		}
		return sources, merged, viewMergeComplete(raw, exhausted, scored, merged, limit, floor, floorKnown)
	}
	finish := func(sources [][]search.SearchResult, merged []search.SearchResult) []search.SearchResult {
		RecordViewSearchSources(viewmetrics.CorpusSymbol, sources)
		if len(merged) > limit {
			merged = merged[:limit]
		}
		return merged
	}

	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err := fallThrough(fetch); err != nil {
			return nil, err
		}
		sources, merged, complete := compose()
		if complete {
			return finish(sources, merged), nil
		}

		nextFetch := fetch * 2
		if nextFetch <= fetch {
			return finish(sources, merged), nil
		}
		active := false
		grew := false
		if deepen[0] {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			active = true
			previous := len(raw[0])
			if fullText[0] {
				results, handled, err := requestFullTextTierErr(ctx, viewSourceBackend(0), query, scope.repoAllow, nextFetch)
				if err != nil {
					return nil, err
				}
				if !handled {
					exhausted[0] = true
				} else {
					raw[0] = results
				}
			} else {
				raw[0], err = refillBase(nextFetch)
				if err != nil {
					return nil, err
				}
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if len(raw[0]) > previous {
				grew = true
			}
			if !exhausted[0] {
				exhausted[0] = len(raw[0]) < nextFetch || len(raw[0]) <= previous
			}
		}

		pendingLayers := make([]ViewLayerSource, len(e.viewLayers))
		pending := false
		pendingFullText := false
		for i, layer := range e.viewLayers {
			if !deepen[i+1] || layer.Search == nil {
				continue
			}
			if fullText[i+1] {
				pendingFullText = true
				active = true
				continue
			}
			pendingLayers[i] = layer
			pending = true
			active = true
		}
		if pendingFullText {
			for i, layer := range e.viewLayers {
				if !deepen[i+1] || layer.Search == nil || !fullText[i+1] {
					continue
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				previous := len(raw[i+1])
				results, handled, err := requestFullTextTierErr(ctx, layer.Search, query, scope.repoAllow, nextFetch)
				if err != nil {
					return nil, err
				}
				if !handled {
					exhausted[i+1] = true
					continue
				}
				raw[i+1] = results
				if len(raw[i+1]) > previous {
					grew = true
				}
				exhausted[i+1] = len(raw[i+1]) < nextFetch || len(raw[i+1]) <= previous
			}
		}
		if pending {
			batched, handled, err := requestViewTextBatchErr(ctx, pendingLayers, query, scope.repoAllow, nextFetch, nil)
			if err != nil {
				return nil, err
			}
			if handled {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				for i, layer := range pendingLayers {
					if layer.Search == nil {
						continue
					}
					previous := len(raw[i+1])
					raw[i+1] = batched[i]
					if len(raw[i+1]) > previous {
						grew = true
					}
					exhausted[i+1] = len(raw[i+1]) < nextFetch || len(raw[i+1]) <= previous
				}
			} else {
				for i, layer := range pendingLayers {
					if layer.Search == nil {
						continue
					}
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					previous := len(raw[i+1])
					raw[i+1], err = requestTextSearchErr(ctx, layer.Search, query, nextFetch)
					if err != nil {
						return nil, err
					}
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if len(raw[i+1]) > previous {
						grew = true
					}
					exhausted[i+1] = len(raw[i+1]) < nextFetch || len(raw[i+1]) <= previous
				}
			}
		}
		if !active {
			return finish(sources, merged), nil
		}
		fetch = nextFetch
		if !grew {
			// Use the most recent answers even when a backend could not grow;
			// then stop rather than reissuing the same capped query forever.
			sources, merged, _ = compose()
			return finish(sources, merged), nil
		}
	}
}

// viewScoredCorpora reports, for each source of the composed stack (the
// indexed corpus first, then each layer), whether its scores can be compared
// with the other store-backed corpora's. They search the symbol table of one
// store core, so bm25 reads the same table statistics for all of them. They
// are not the scores a fresh index of the composed tree would give: the shared
// table also counts masked rows and other checkouts' generations. A
// pending-name corpus scores on its own scale, so it is left out of the score
// merge and rank-merged with the store's merged list instead.
func (e *Engine) viewScoredCorpora(baseUnscored bool) (scored []bool, sharedCore bool) {
	scored = make([]bool, len(e.viewLayers)+1)
	var core search.Backend
	accept := func(backend search.Backend) bool {
		if backend == nil {
			return false
		}
		if core == nil {
			if !search.SymbolSearchCoresShared(backend) {
				return false
			}
			core = backend
			return true
		}
		return search.SymbolSearchCoresShared(core, backend)
	}
	if e.viewExcludesBase {
		scored[0] = true
	} else if !baseUnscored {
		scored[0] = accept(e.getSearch())
	}
	for i, layer := range e.viewLayers {
		if layer.Search == nil {
			scored[i+1] = true
			continue
		}
		scored[i+1] = accept(layer.Search)
	}
	return scored, core != nil
}

// allViewCorporaScored reports whether every source in the stack takes part in
// the score merge.
func allViewCorporaScored(scored []bool) bool {
	for _, ok := range scored {
		if !ok {
			return false
		}
	}
	return true
}

// mergeViewSources orders composed sources: the store-backed corpora are
// merged by score into one list, and any corpus that scores on its own scale
// is rank-merged with that list. A stack of store-backed corpora alone is the
// plain score merge.
//
// floor is the score at the limit-th entry of the score-merged list, when it
// reaches that far; only score-comparable hits can be compared against it.
func mergeViewSources(sources [][]search.SearchResult, scored []bool, limit int) (merged []search.SearchResult, floor float64, floorKnown bool) {
	var shared, ranked [][]search.SearchResult
	for i, source := range sources {
		if i < len(scored) && scored[i] {
			shared = append(shared, source)
			continue
		}
		ranked = append(ranked, source)
	}
	id := func(r search.SearchResult) string { return r.ID }
	if len(ranked) == 0 {
		merged = mergeScoredSources(sources)
		if len(merged) >= limit {
			floor, floorKnown = merged[limit-1].Score, true
		}
		return merged, floor, floorKnown
	}
	if len(shared) == 0 {
		return MergeRankedSources(ranked, id), 0, false
	}
	sharedMerged := mergeScoredSources(shared)
	if len(sharedMerged) >= limit {
		floor, floorKnown = sharedMerged[limit-1].Score, true
	}
	if len(sharedMerged) == 0 {
		return MergeRankedSources(ranked, id), floor, floorKnown
	}
	return MergeRankedSources(append([][]search.SearchResult{sharedMerged}, ranked...), id), floor, floorKnown
}

// layersBeyondView reports whether the engine hides rows through an ownership
// layer that is not one of the stack's own generations.
func (e *Engine) layersBeyondView() bool {
	for _, layer := range e.layers {
		if layer == nil {
			continue
		}
		known := false
		for _, source := range e.viewLayers {
			if sameLayer(source.Layer, layer) {
				known = true
				break
			}
		}
		if !known {
			return true
		}
	}
	return false
}

func sameLayer(a, b graph.OverlayLayerReader) bool {
	if a == nil || b == nil {
		return false
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	return ta == tb && ta.Comparable() && a == b
}

// exactNameAnswer reports whether a corpus answered with its exact-name tier:
// every hit carries the store's fixed exact-name score.
func exactNameAnswer(hits []search.SearchResult) bool {
	if len(hits) == 0 {
		return false
	}
	for _, hit := range hits {
		if hit.Score != graph.SymbolExactNameScore {
			return false
		}
	}
	return true
}

// keepExactNameTier applies the store's exact-name rule to the whole view: a
// single index holding a symbol of the queried name answers with its exact
// hits alone. raw is what each corpus returned, sources what survived
// composition. When an exact hit survives anywhere, every source that answered
// with full-text hits instead is emptied, and keepExactNameTier reports true.
func keepExactNameTier(raw, sources [][]search.SearchResult) bool {
	exact := false
	for i := range sources {
		if len(sources[i]) > 0 && exactNameAnswer(raw[i]) {
			exact = true
			break
		}
	}
	if !exact {
		return false
	}
	for i := range sources {
		if !exactNameAnswer(raw[i]) {
			sources[i] = nil
		}
	}
	return true
}

// mergeScoredSources merges composed sources whose scores are comparable:
// higher score first, equal scores by node id, the order each corpus already
// returns its own hits in. It is a k-way merge that keeps every source's own
// order.
func mergeScoredSources(sources [][]search.SearchResult) []search.SearchResult {
	total := 0
	for _, source := range sources {
		total += len(source)
	}
	if total == 0 {
		return nil
	}
	out := make([]search.SearchResult, 0, total)
	heads := make([]int, len(sources))
	for len(out) < total {
		best := -1
		for i, source := range sources {
			if heads[i] >= len(source) {
				continue
			}
			if best < 0 {
				best = i
				continue
			}
			hit, lead := source[heads[i]], sources[best][heads[best]]
			if hit.Score > lead.Score || (hit.Score == lead.Score && hit.ID < lead.ID) {
				best = i
			}
		}
		out = append(out, sources[best][heads[best]])
		heads[best]++
	}
	return out
}

// viewMergeComplete reports whether the first limit entries of the merged
// order are final: no score-merged source that could return more full-text
// hits has a hit beyond its last one that could still score above the
// limit-th entry of the score merge. Masking can drop most of a corpus's page,
// so a full merged page alone does not prove it. A rank-merged corpus's page
// is already final at its rank positions, so its scores are never compared.
//
// The comparison is strict on purpose: an unread hit that ties the limit-th
// entry and sorts before it by id can be cut. Reading on ties would re-read
// every untouched query, whose corpus's last hit is the floor itself.
func viewMergeComplete(raw [][]search.SearchResult, exhausted []bool, scored []bool, merged []search.SearchResult, limit int, floor float64, floorKnown bool) bool {
	if len(merged) < limit {
		return false
	}
	for i, hits := range raw {
		if exhausted[i] || len(hits) == 0 || exactNameAnswer(hits) {
			continue
		}
		if i >= len(scored) || !scored[i] {
			continue
		}
		if !scoredSourceFinal(hits, floor, floorKnown) {
			return false
		}
	}
	return true
}

// scoredSourceFinal reports whether no unread hit of a score-merged source can
// score above the limit-th entry. An unread hit that ties it is not read.
func scoredSourceFinal(hits []search.SearchResult, floor float64, floorKnown bool) bool {
	return floorKnown && len(hits) > 0 && hits[len(hits)-1].Score <= floor
}

// requestFullTextTierErr asks backend for its full-text symbol tier alone.
// handled=false means the backend cannot serve it; the caller leaves the
// source as it was.
func requestFullTextTierErr(ctx context.Context, backend search.Backend, query string, repoAllow []string, limit int) ([]search.SearchResult, bool, error) {
	ctx = liveRequestContext(ctx)
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if backend == nil {
		return nil, false, nil
	}
	searcher, ok := backend.(search.ContextFullTextSymbolSearchBackend)
	if !ok {
		return nil, false, nil
	}
	return searcher.SearchFullTextContextErr(ctx, query, repoAllow, limit)
}

// viewBaseTextRefillContext repeats only the indexed corpus's text lane at a
// deeper width. Bundle search is preferred because it preserves repository
// narrowing and never wakes the vector channel merely to refill masked BM25
// candidates.
func viewBaseTextRefillContext(ctx context.Context, backend search.Backend, query string, repoAllow []string) func(int) []search.SearchResult {
	refill := viewBaseTextRefillContextErr(ctx, backend, query, repoAllow)
	return func(limit int) []search.SearchResult {
		results, _ := refill(limit)
		return results
	}
}

func viewBaseTextRefillContextErr(ctx context.Context, backend search.Backend, query string, repoAllow []string) func(int) ([]search.SearchResult, error) {
	ctx = liveRequestContext(ctx)
	return func(limit int) ([]search.SearchResult, error) {
		if backend == nil || limit <= 0 || ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if len(repoAllow) > 0 {
			answer := requestScopedSymbolBundles(ctx, backend, query, repoAllow, limit)
			if answer.err != nil {
				return nil, answer.err
			}
			if answer.failed || ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if answer.authoritative {
				return viewBundleResults(answer.bundles), nil
			}
		}
		answer := requestSymbolBundles(ctx, backend, query, limit)
		if answer.err != nil {
			return nil, answer.err
		}
		if answer.failed || ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if answer.authoritative {
			return viewBundleResults(answer.bundles), nil
		}
		text, _, _, err := requestSearchChannelsErr(ctx, backend, query, limit)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return text, err
	}
}

func viewBundleResults(bundles []search.SymbolBundle) []search.SearchResult {
	out := make([]search.SearchResult, 0, len(bundles))
	for _, bundle := range bundles {
		if bundle.Node == nil {
			continue
		}
		out = append(out, search.SearchResult{ID: bundle.Node.ID, Score: bundle.Score})
	}
	return out
}

// RecordViewSearchSources counts one composite search and how many of the
// stack's corpora survived composition with something to contribute.
//
// The pair is what makes "which layers served a query" answerable: the query
// counter is the denominator, the source counter the numerator, and their
// ratio says whether a routed view's generations are actually being read or
// whether every answer is coming out of the indexed corpus underneath them.
// Neither carries a stack position — a per-layer label would be a generation
// id by another name — so this counts contributing sources, not which ones.
func RecordViewSearchSources[T any](corpus string, sources [][]T) {
	viewmetrics.Count(viewmetrics.SearchQueryTotal, corpus)
	contributing := 0
	for _, source := range sources {
		if len(source) > 0 {
			contributing++
		}
	}
	if contributing > 0 {
		viewmetrics.Add(viewmetrics.SearchSourceTotal, int64(contributing), corpus)
	}
}

// composeViewSources applies masking and cross-source dedup to the per-source
// hit lists, rewriting each source in place with what survives.
//
// Masking is the reader's own ownership predicate: a generation speaks for an
// identity when it claims the identity's file — under either ownership mode,
// so a deletion hides the row as surely as a replacement — or when it carries
// or tombstoned the identity itself. A hit from a corpus below a generation
// that speaks for its identity is a row the view does not expose, and it is
// dropped before it can cost a candidate slot or a rank position.
//
// Dedup then keeps one occurrence per identity, from the highest source that
// returned it. In practice masking has already settled it — a generation whose
// corpus returned an id necessarily carries a node under that id, so the lower
// occurrence is masked — but the rule is stated here rather than inferred,
// because it is what makes the merge below order-independent.
func (e *Engine) composeViewSources(sources [][]search.SearchResult) {
	for i := range sources {
		if len(sources[i]) == 0 {
			continue
		}
		kept := make([]search.SearchResult, 0, len(sources[i]))
		for _, hit := range sources[i] {
			if hit.ID == "" || e.hiddenAboveSource(i, hit.ID) {
				continue
			}
			kept = append(kept, hit)
		}
		sources[i] = kept
	}
	// Highest source first, so the first occurrence of an id is the one to
	// keep and every lower repeat of it is dropped.
	seen := make(map[string]struct{})
	for i := len(sources) - 1; i >= 0; i-- {
		kept := make([]search.SearchResult, 0, len(sources[i]))
		for _, hit := range sources[i] {
			if _, dup := seen[hit.ID]; dup {
				continue
			}
			seen[hit.ID] = struct{}{}
			kept = append(kept, hit)
		}
		sources[i] = kept
	}
}

// hiddenAboveSource reports whether any generation above source speaks for an
// identity. Source 0 is the indexed corpus and source k>0 is viewLayers[k-1],
// so the generations above source k are viewLayers[k:].
func (e *Engine) hiddenAboveSource(source int, id string) bool {
	for i := source; i < len(e.viewLayers); i++ {
		layer := e.viewLayers[i].Layer
		if layer == nil {
			continue
		}
		if layer.CoversNodeID(id) || layer.OwnsNodeIdentity(id) {
			return true
		}
	}
	return false
}

// MergeRankedSources interleaves per-source ranked lists into one order.
//
// # The ranking policy, and why it is this one
//
// Each source is a different corpus. A generation's BM25 score is computed
// against the handful of files that generation re-derived, the indexed
// corpus's against a whole repository — the same document scores differently
// in each, and the difference is a property of the corpus statistics, not of
// the document's relevance. Comparing the two numbers, or rescaling one onto
// the other, would be inventing a comparison the data does not support.
//
// So the scores are not compared at all. What is compared is each hit's rank
// position inside its own source, which is the one quantity every corpus
// expresses on the same scale: "the best answer this corpus has" means the
// same thing whether the corpus holds four files or forty thousand. The
// sources are interleaved by that position. Equal-rank hits are ordered by
// logical identity when one is available, a deterministic tie-break that does
// not grant either the indexed corpus or an overlay a blanket priority.
//
// Duplicate ownership is decided separately from relevance: the highest source
// carrying an identity supplies that identity's payload, at that source's own
// rank. This is the only overlay priority the merge applies.
//
// This is the policy for sources that do not share one scoring table. The
// store's generations do share one, so a symbol search over a stack of them
// merges by score instead (mergeScoredSources); this merge remains for a stack
// that mixes in a corpus scoring on its own scale, and for content search.
//
// id extracts the identity a duplicate is recognised by; pass nil, or return
// "", to keep every entry. Ranking within one source is preserved.
func MergeRankedSources[T any](sources [][]T, id func(T) string) []T {
	total := 0
	for _, source := range sources {
		total += len(source)
	}
	if total == 0 {
		return nil
	}

	// A later source is a higher layer. Resolve duplicate ownership before
	// ranking so a lower copy cannot win merely because it ranked earlier in
	// its own stale corpus.
	var owner map[string]int
	if id != nil {
		owner = make(map[string]int, total)
		for source, items := range sources {
			for _, item := range items {
				if key := id(item); key != "" {
					owner[key] = source
				}
			}
		}
	}

	type entry struct {
		item    T
		key     string
		rank    int
		source  int
		ordinal int
	}
	entries := make([]entry, 0, total)
	ordinal := 0
	for source, items := range sources {
		for rank, item := range items {
			key := ""
			if id != nil {
				key = id(item)
				if key != "" && owner[key] != source {
					ordinal++
					continue
				}
			}
			entries = append(entries, entry{
				item: item, key: key, rank: rank, source: source, ordinal: ordinal,
			})
			ordinal++
		}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].rank != entries[j].rank {
			return entries[i].rank < entries[j].rank
		}
		if entries[i].key != "" && entries[j].key != "" && entries[i].key != entries[j].key {
			return entries[i].key < entries[j].key
		}
		return entries[i].ordinal < entries[j].ordinal
	})

	out := make([]T, 0, len(entries))
	var seen map[string]struct{}
	if id != nil {
		seen = make(map[string]struct{}, len(entries))
	}
	for _, candidate := range entries {
		if candidate.key != "" {
			if _, duplicate := seen[candidate.key]; duplicate {
				continue
			}
			seen[candidate.key] = struct{}{}
		}
		out = append(out, candidate.item)
	}
	return out
}
