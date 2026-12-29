package mcp

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

type projectionSearchName struct{ id, name, qualified string }

// Built with the immutable file layer, never by a reader or a second parse.
// Rank is local to this name corpus; the engine's existing ranked-source
// merge keeps it separate from the base corpus's BM25 scores.
type projectionNameSearch struct {
	names        []projectionSearchName
	chargedBytes int64
}

func newProjectionNameSearch(nodes []*graph.Node) *projectionNameSearch {
	out := &projectionNameSearch{names: make([]projectionSearchName, 0, len(nodes))}
	for _, node := range nodes {
		if node == nil || node.Kind == graph.KindFile || node.Kind == graph.KindImport || graph.IsRustAttribute(node) {
			continue
		}
		out.names = append(out.names, projectionSearchName{node.ID, strings.ToLower(node.Name), strings.ToLower(node.QualName)})
	}
	// Include the cache pointer/header and full backing capacity. Double
	// array/string bytes plus small-allocation slack conservatively cover
	// allocator rounding; already-lowercase shared strings are overcharged.
	out.chargedBytes = int64(unsafe.Sizeof(out)) + int64(unsafe.Sizeof(*out)) + 2*int64(cap(out.names))*int64(unsafe.Sizeof(projectionSearchName{}))
	for _, name := range out.names {
		for _, text := range []string{name.name, name.qualified} {
			if text != "" {
				out.chargedBytes += 2*int64(len(text)) + 16
			}
		}
	}
	return out
}

func (*projectionNameSearch) Add(string, ...string) {}
func (*projectionNameSearch) Remove(string)         {}
func (*projectionNameSearch) Close()                {}
func (s *projectionNameSearch) Count() int          { return len(s.names) }
func (s *projectionNameSearch) Search(q string, limit int) []search.SearchResult {
	return s.SearchContext(context.Background(), q, limit)
}

func (s *projectionNameSearch) SearchContext(ctx context.Context, q string, limit int) []search.SearchResult {
	if ctx.Err() != nil || limit <= 0 {
		return nil
	}
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return nil
	}
	terms := search.TokenizeQuery(q)
	var hits []search.SearchResult
	for _, name := range s.names {
		if ctx.Err() != nil {
			return nil
		}
		score := 0.0
		switch {
		case name.name == q || name.qualified == q:
			score = 3
		case strings.HasPrefix(name.name, q) || strings.HasPrefix(name.qualified, q):
			score = 2
		case strings.Contains(name.name, q) || strings.Contains(name.qualified, q):
			score = 1
		default:
			for _, term := range terms {
				if strings.Contains(name.name, term) || strings.Contains(name.qualified, term) {
					score += 0.25 / float64(max(1, len(terms)))
				}
			}
		}
		if score > 0 {
			hits = append(hits, search.SearchResult{ID: name.id, Score: score})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].ID < hits[j].ID
	})
	return hits[:min(limit, len(hits))]
}

type pendingSearchKey struct{}

type pendingSearchSnapshot struct{ candidates []query.ViewLayerSource }

type pendingSymbolCaptureKey struct{}

// A capture belongs to one registered tools/call, never to a reusable caller
// context. It certifies only the immutable pending layers selected by that
// call; canonical, route, cursor and cancellation gates remain independent.
type pendingSymbolCapture struct {
	mu           sync.RWMutex
	facts        *requestProjectionFacts
	entries      map[string]*projectionEntry
	bindingFacts *requestProjectionFacts
	rebindUsed   bool
	disabled     bool
}

func withPendingSymbolCapture(ctx context.Context, tool string) context.Context {
	if tool != "search_symbols" {
		return ctx
	}
	return context.WithValue(ctx, pendingSymbolCaptureKey{}, &pendingSymbolCapture{})
}

// Mark a container only when it is created under this registered search.
// Freshness capture can allocate it before the facade reaches the search leaf.
func notePendingSearchBindingFacts(ctx context.Context, facts *requestProjectionFacts) {
	if capture, _ := ctx.Value(pendingSymbolCaptureKey{}).(*pendingSymbolCapture); capture != nil {
		capture.mu.Lock()
		if capture.bindingFacts == nil {
			capture.bindingFacts = facts
		}
		capture.mu.Unlock()
	}
}

func claimPendingSearchRebind(ctx context.Context) *requestProjectionFacts {
	capture, _ := ctx.Value(pendingSymbolCaptureKey{}).(*pendingSymbolCapture)
	facts, _ := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	view := requestViewFromContext(ctx)
	// A pinned checkout or editor overlay cannot borrow a new canonical
	// publication by retrying inside the existing selected view.
	if capture == nil || facts == nil || view.routed() || view.readsOwnCheckout() || OverlayViewFromContext(ctx) != nil {
		return nil
	}
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if capture.bindingFacts != facts || capture.rebindUsed || capture.entries != nil || capture.disabled {
		return nil
	}
	facts.mu.RLock()
	defer facts.mu.RUnlock()
	if len(facts.entries)+len(facts.deferredFiles)+len(facts.storeBusyFiles) != 0 {
		return nil
	}
	capture.rebindUsed = true
	return facts
}

func sealPendingSymbolCapture(ctx context.Context) {
	capture, _ := ctx.Value(pendingSymbolCaptureKey{}).(*pendingSymbolCapture)
	facts, _ := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	if capture == nil || facts == nil {
		return
	}
	facts.mu.RLock()
	entries := maps.Clone(facts.entries)
	facts.mu.RUnlock()
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if !capture.disabled && capture.entries == nil && len(entries) > 0 {
		capture.facts, capture.entries = facts, entries
	}
}

// Literal recovery reads a separate mutable text lane, so its answer keeps
// the existing strict final projection validation even within symbol search.
func disablePendingSymbolCapture(ctx context.Context) {
	capture, _ := ctx.Value(pendingSymbolCaptureKey{}).(*pendingSymbolCapture)
	if capture == nil {
		return
	}
	capture.mu.Lock()
	capture.disabled = true
	capture.facts, capture.entries = nil, nil
	capture.mu.Unlock()
}

func validateSymbolResponseProjections(ctx context.Context, tool string) error {
	if tool != "search_symbols" {
		return validateRequestProjections(ctx)
	}
	capture, _ := ctx.Value(pendingSymbolCaptureKey{}).(*pendingSymbolCapture)
	facts, _ := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	if capture == nil || facts == nil {
		return validateRequestProjections(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	capture.mu.RLock()
	defer capture.mu.RUnlock()
	if capture.facts != facts || len(capture.entries) == 0 {
		return validateRequestProjections(ctx)
	}
	facts.mu.RLock()
	defer facts.mu.RUnlock()
	if !maps.Equal(capture.entries, facts.entries) {
		return projectionSuperseded
	}
	// Later publications may invalidate shared old facts without changing
	// this answer's already selected immutable nodes and canonical mask.
	return ctx.Err()
}

func requestSearchCandidates(ctx context.Context) []query.ViewLayerSource {
	if snapshot, _ := ctx.Value(pendingSearchKey{}).(*pendingSearchSnapshot); snapshot != nil {
		return snapshot.candidates
	}
	return requestViewFromContext(ctx).candidateLayers()
}

// A concurrent checked reader may win the same-byte refresh before this
// search retains any owner. Borrow only that exact immutable successor, never
// a newer physical execution or a historical owner's facts. This is selection
// under the existing refresh deadline, not another parse or response attempt.
func checkedPendingSearchCOWSuccessor(ctx context.Context, expected *projectionEntry) *projectionEntry {
	if expected == nil || ctx.Err() != nil {
		return nil
	}
	current := pendingFileProjections.snap.Load().entries[expected.key]
	if current == nil || current == expected || !liveProjectionForAcknowledgement(current) {
		return nil
	}
	// Stat above stays outside the registry mutex. Bind that observation to
	// the exact live pointer and event revision before accepting its witness.
	pendingFileProjections.mu.Lock()
	defer pendingFileProjections.mu.Unlock()
	versionChecked := expected.sourceCommitSeq != 0 || expected.commitSeq == 0 && expected.readVersionChecked
	if ctx.Err() != nil || pendingFileProjections.snap.Load().entries[expected.key] != current ||
		current.commitSeq != 0 || !current.readVersionChecked || !versionChecked ||
		current.sourceCommitSeq != expected.sourceCommitSeq || current.sourceEvents != 0 ||
		current.suspect.Load() || current.checkedRetired.Load() || current.tombstone || expected.tombstone ||
		current.key != expected.key || current.absPath != expected.absPath || current.graphPath != expected.graphPath || current.repoPrefix != expected.repoPrefix ||
		current.layer == nil || current.layer != expected.layer || current.names != expected.names || current.fileView != expected.fileView ||
		current.hash != expected.hash || current.rawHash != expected.rawHash || current.contentSHA256 != expected.contentSHA256 || !current.disk.matches(expected.disk) {
		return nil
	}
	return current
}

// Seal one registry snapshot only after the request has selected its view.
// Prefix equality alone is insufficient: another daemon or linked checkout
// can publish the same graph path from a different physical source root.
func (s *Server) bindPendingSearch(ctx context.Context) (context.Context, error) {
	if requestReadsCommittedTree(ctx) {
		return ctx, nil
	}
	if ctx.Value(pendingSearchKey{}) != nil {
		if err := validateRequestProjections(ctx); err != nil {
			return ctx, annotateSearchRefusal(ctx, searchRefusalBindReentry, err)
		}
		return ctx, nil
	}
	if err := validateRequestProjections(ctx); err != nil {
		return ctx, annotateSearchRefusal(ctx, searchRefusalBindInherited, err)
	}
	snapshot := pendingFileProjections.snap.Load()
	if len(snapshot.entries) == 0 {
		return ctx, nil
	}
	refreshDeadline := projectedReadDeadline(ctx, time.Now())
	if original, ok := ctx.Value(projectedSourceDeadlineKey{}).(time.Time); ok && original.Before(refreshDeadline) {
		refreshDeadline = original
	}
	var owned *requestProjectionFacts
	// Local ACK deliberately exposes the in-flight publication window. Keep
	// its search path single-pass rather than competing with the publisher
	// for another round of metadata and projection checks.
	if !s.sourceAckPolicy(ctx).local() {
		owned = claimPendingSearchRebind(ctx)
	}
	selected, err, retry := s.bindPendingSearchSnapshot(ctx, snapshot, pendingSearchBindPass{deadline: refreshDeadline, allowRebind: owned != nil})
	if !retry || ctx.Err() != nil || !time.Now().Before(refreshDeadline) {
		return selected, err
	}
	// Only the registered search's initially empty facts were retained by
	// this failed bind. Nothing has been sealed, ranked or sent. Discard its
	// tentative facts before selecting the current owners under the same budget.
	owned.mu.Lock()
	clear(owned.entries)
	clear(owned.deferredFiles)
	clear(owned.storeBusyFiles)
	owned.mu.Unlock()
	ctx = context.WithValue(ctx, projectedSourceDeadlineKey{}, refreshDeadline)
	selected, err, _ = s.bindPendingSearchSnapshot(ctx, pendingFileProjections.snap.Load(), pendingSearchBindPass{deadline: refreshDeadline, rebound: true})
	return selected, err
}

type pendingSearchBindPass struct {
	deadline    time.Time
	metadata    searchCanonicalMetadataReader
	allowRebind bool
	rebound     bool
}

func (p pendingSearchBindPass) canRebind(ctx context.Context, unretained *projectionEntry) bool {
	if !p.allowRebind || p.metadata == nil || ctx.Err() != nil || !time.Now().Before(p.deadline) {
		return false
	}
	var retired []*projectionEntry
	if unretained != nil {
		if !checkedSearchCanonicalHandoff(unretained) {
			return false
		}
		retired = append(retired, unretained)
	}
	// Previously borrowed files must either remain live or have their own
	// checked equivalent transition. Any retired ones also need to agree
	// with this search's canonical store, not merely a different reader.
	if (unretained == nil || validateRequestProjections(ctx) != nil) && !checkedProjectionChange(ctx) {
		return false
	}
	facts := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	facts.mu.RLock()
	for _, entry := range facts.entries {
		if entry != unretained && entry.checkedRetired.Load() {
			retired = append(retired, entry)
		}
	}
	facts.mu.RUnlock()
	return len(retired) != 0 && searchCanonicalHandoffsCurrent(ctx, p.deadline, p.metadata, retired)
}

// A disappearing pointer alone is not proof. Another owner or a suspect
// entry still refuses; the selected live canonical store must also agree
// before an unretained projection can be omitted from this search.
func checkedSearchCanonicalHandoff(entry *projectionEntry) bool {
	if !entry.checkedRetired.Load() {
		return false
	}
	pendingFileProjections.mu.Lock()
	defer pendingFileProjections.mu.Unlock()
	return pendingFileProjections.snap.Load().entries[entry.key] == nil && !entry.suspect.Load()
}

type searchCanonicalMetadataReader interface {
	graph.Reader
	FileMetasByPathsContext(context.Context, string, []string) (map[string]graph.FileMetaRow, error)
}

func searchCanonicalHandoffsCurrent(ctx context.Context, deadline time.Time, reader searchCanonicalMetadataReader, entries []*projectionEntry) bool {
	if len(entries) == 0 {
		return true
	}
	// Retirement can also have been proved through a selected checkout. A
	// live canonical search checks its own store before dropping any mask.
	proofCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	byRepo := make(map[string][]*projectionEntry)
	for _, entry := range entries {
		if entry.tombstone || entry.hash == "" {
			return false
		}
		byRepo[entry.repoPrefix] = append(byRepo[entry.repoPrefix], entry)
	}
	paths := make([]string, 0, len(entries))
	for repo, group := range byRepo {
		paths = paths[:0]
		for _, entry := range group {
			paths = append(paths, entry.graphPath)
		}
		matchesHashes := func() bool {
			rows, err := reader.FileMetasByPathsContext(proofCtx, repo, paths)
			if err != nil {
				return false
			}
			for _, entry := range group {
				if row, ok := rows[entry.graphPath]; !ok || row.ContentHash != entry.hash {
					return false
				}
			}
			return true
		}
		if !matchesHashes() {
			return false
		}
		// Matching bytes do not prove this store accepted the same symbols.
		// Require the same hash/node/hash evidence as checked retirement.
		nodes, err := graph.ContractFileNodesContext(proofCtx, reader, repo, paths)
		if err != nil {
			return false
		}
		for _, entry := range group {
			if len(indexer.DiffProjectedNodes(entry.layer.FileNodes(entry.graphPath), nodes[entry.graphPath])) != 0 {
				return false
			}
		}
		if !matchesHashes() {
			return false
		}
	}
	if proofCtx.Err() != nil {
		return false
	}
	pendingFileProjections.mu.Lock()
	defer pendingFileProjections.mu.Unlock()
	current := pendingFileProjections.snap.Load()
	for _, entry := range entries {
		if current.entries[entry.key] != nil || entry.suspect.Load() {
			return false
		}
	}
	return true
}

func (s *Server) bindPendingSearchSnapshot(ctx context.Context, snapshot *projectionSnapshot, pass pendingSearchBindPass) (context.Context, error, bool) {
	if len(snapshot.entries) == 0 {
		return ctx, nil, false
	}
	refreshDeadline := pass.deadline
	var refreshCtx context.Context
	// Initial binding has not borrowed this key yet. A checked reader can
	// replace its pointer at either ownership check below without changing
	// the immutable search view. Select only that independently checked COW
	// successor, under this same absolute allowance; never restart selection
	// or replace facts the request has already retained.
	checkedSuccessor := func(expected *projectionEntry) *projectionEntry {
		if refreshCtx != nil {
			return checkedPendingSearchCOWSuccessor(refreshCtx, expected)
		}
		ctx = context.WithValue(ctx, projectedSourceDeadlineKey{}, refreshDeadline)
		checkedCtx, cancel := context.WithDeadline(ctx, refreshDeadline)
		defer cancel()
		current := checkedPendingSearchCOWSuccessor(checkedCtx, expected)
		if checkedCtx.Err() != nil {
			return nil
		}
		return current
	}
	keys := make([]string, 0, len(snapshot.entries))
	for key := range snapshot.entries {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	view := requestViewFromContext(ctx)
	var layers []graph.OverlayLayerReader
	var sources []query.ViewLayerSource
	var handedOff []*projectionEntry
	var pathKeys pathkey.MutationKeyBatch
	mutationKey := pathkey.MutationKey
	if len(keys) > 2 { // Reuse and revalidation save a resolution only from the third sibling onward.
		mutationKey = pathKeys.Key
	}
	pass.metadata, _ = s.graph.(searchCanonicalMetadataReader)
	handoff := func(entry *projectionEntry) bool {
		if (!pass.allowRebind && !pass.rebound) || pass.metadata == nil || entry.tombstone || entry.hash == "" || !checkedSearchCanonicalHandoff(entry) {
			return false
		}
		// The key has not entered the request's retained facts. Canonical
		// lookup will see the checked replacement without an overlay mask.
		handedOff = append(handedOff, entry)
		return true
	}
	canRebind := func(entry *projectionEntry) bool {
		return pass.canRebind(ctx, entry) && searchCanonicalHandoffsCurrent(ctx, refreshDeadline, pass.metadata, handedOff)
	}
	// A linked worktree's entry outlives the publication of its save. Once the
	// file changes without a new entry (a later save whose own projection was
	// refused, a write outside Gortex), no search can bind that entry again.
	// The selected view then answers for the file, as it does for every file
	// without an entry. A withdrawn working tree can lack the newer bytes, so
	// an answer from it is labelled.
	leaveToView := func(entry *projectionEntry) bool {
		if !view.routed() || ctx.Err() != nil || !entry.outdated() {
			return false
		}
		if view.kind == requestViewKindWorktreePending {
			ctx = withRequestProjectionFacts(ctx)
			markRequestProjectionDeferred(ctx, entry.graphPath, "external_write")
		}
		return true
	}
	putBack := len(keys) // keys from here on have been put back
	for i := 0; i < len(keys); i++ {
		key := keys[i]
		if err := ctx.Err(); err != nil {
			return ctx, err, false
		}
		if pass.rebound && !time.Now().Before(refreshDeadline) {
			return ctx, annotateSearchRefusal(ctx, searchRefusalBindSnapshot, projectionSuperseded), false
		}
		entry := snapshot.entries[key]
		idx, rel := s.indexerForRelCtx(ctx, entry.graphPath)
		if idx == nil || idx.RepoPrefix() != entry.repoPrefix {
			continue
		}
		root := idx.RootPath()
		if view.routed() {
			root = view.viewRoot
		}
		if root == "" || mutationKey(filepath.Join(root, filepath.FromSlash(rel))) != entry.key {
			continue
		}
		if pendingFileProjections.snap.Load().entries[key] != entry {
			if handoff(entry) {
				continue
			}
			if current := checkedSuccessor(entry); current != nil {
				entry = current
			} else {
				return ctx, annotateSearchRefusal(ctx, searchRefusalBindSnapshot, projectionSuperseded), canRebind(entry)
			}
		}
		if entry.suspect.Load() {
			if i < putBack && view.routed() && entry.outdated() {
				// Parsing the changed file can spend the whole allowance.
				// Entries that only need their bytes checked go first.
				keys = append(keys, key)
				continue
			}
			// Legacy lookup consumes an old pointer's invalidation on equal
			// bytes. Reuse the existing bounded COW path instead: old readers
			// stay invalid, and this request borrows only its checked successor.
			if refreshCtx == nil {
				ctx = context.WithValue(ctx, projectedSourceDeadlineKey{}, refreshDeadline)
				var cancel context.CancelFunc
				refreshCtx, cancel = context.WithDeadline(ctx, refreshDeadline)
				defer cancel() // initialized at most once for the entire selection
			}
			current, err := s.projectCurrentTrackedFile(refreshCtx, ctx, entry.absPath, entry.graphPath, rel)
			if errors.Is(err, projectionSuperseded) {
				if successor := checkedPendingSearchCOWSuccessor(refreshCtx, entry); successor != nil {
					current, err = successor, nil
				}
			}
			if err != nil {
				if leaveToView(entry) {
					continue
				}
				return ctx, annotateSearchRefreshRefusal(ctx, refreshCtx, current, err), errors.Is(err, projectionSuperseded) && canRebind(entry)
			}
			if current == nil {
				continue // the existing helper checked actual canonical content
			}
			entry = current
		}
		borrowed, err := retainRequestProjection(ctx, entry)
		if errors.Is(err, projectionSuperseded) {
			if handoff(entry) {
				continue
			}
			if current := checkedSuccessor(entry); current != nil {
				borrowed, err = retainRequestProjection(ctx, current)
				if err == nil {
					entry = current
				}
			}
		}
		if err != nil {
			if leaveToView(entry) {
				continue
			}
			return ctx, annotateSearchRefusal(ctx, searchRefusalBindRetain, err), errors.Is(err, projectionSuperseded) && canRebind(entry)
		}
		ctx = borrowed
		layers = append(layers, entry.layer)
		var backend search.Backend
		if entry.names != nil {
			backend = entry.names
		}
		sources = append(sources, query.ViewLayerSource{Search: backend, Layer: entry.layer})
	}
	if !pathKeys.Validate() {
		return ctx, annotateSearchRefusal(ctx, searchRefusalBindFinal, projectionSuperseded), false
	}
	if err := validateRequestProjections(ctx); err != nil {
		return ctx, annotateSearchRefusal(ctx, searchRefusalBindFinal, err), errors.Is(err, projectionSuperseded) && canRebind(nil)
	}
	if !searchCanonicalHandoffsCurrent(ctx, refreshDeadline, pass.metadata, handedOff) || (pass.rebound && !time.Now().Before(refreshDeadline)) {
		return ctx, annotateSearchRefusal(ctx, searchRefusalBindFinal, projectionSuperseded), false
	}
	if len(layers) == 0 {
		return ctx, nil, false
	}
	layers = append(layers, requestProjectionLayers(ctx)...)
	candidates := append([]query.ViewLayerSource(nil), view.candidateLayers()...)
	candidates = append(candidates, sources...)
	ctx = context.WithValue(ctx, pendingSearchKey{}, &pendingSearchSnapshot{candidates: candidates})
	ctx = context.WithValue(ctx, requestProjectionKey{}, layers)
	if editor := OverlayViewFromContext(ctx); editor != nil {
		ctx = WithOverlayView(ctx, graph.NewOverlaidViewWithLayer(s.requestBaseReader(ctx), editor.LayerReader()))
	}
	sealPendingSymbolCapture(ctx)
	return ctx, nil, false
}
