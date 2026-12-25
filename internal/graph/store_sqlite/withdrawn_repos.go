package store_sqlite

import (
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

var (
	_ graph.RepoWithdrawalController     = (*Store)(nil)
	_ graph.RepoWithdrawalObserver       = (*Store)(nil)
	_ graph.WithdrawnRepoFilterer        = (*Store)(nil)
	_ graph.WithdrawnRepoFilteredReader  = (*Store)(nil)
	_ graph.UnfilteredStoreReader        = (*Store)(nil)
	_ graph.WithdrawnReposAllowingReader = (*Store)(nil)
	_ graph.WithdrawnReposAllowingStore  = (*Store)(nil)
)

type withdrawnRepoSet struct {
	set  map[string]struct{}
	list []string
}

func (w *withdrawnRepoSet) has(prefix string) bool {
	if w == nil || prefix == "" {
		return false
	}
	_, ok := w.set[prefix]
	return ok
}

// cacheKey returns a deterministic, collision-free string naming the exact set
// of prefixes in w, or "" when w is empty.
func (w *withdrawnRepoSet) cacheKey() string {
	if w == nil || len(w.list) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, p := range w.list {
		if i > 0 {
			sb.WriteByte(';')
		}
		sb.WriteString(strconv.Itoa(len(p)))
		sb.WriteByte(':')
		sb.WriteString(p)
	}
	return sb.String()
}

// spliceWithdrawnSQL replaces the single occurrence of anchor in query with
// replacement and panics loudly if anchor is empty, missing, or occurs more
// than once, preventing a future SQL edit from silently dropping or misplacing
// a withdrawn-repository predicate.
func spliceWithdrawnSQL(query, anchor, replacement string) string {
	if anchor == "" {
		panic("store_sqlite: empty withdrawn-repo SQL anchor in query: " + query)
	}
	idx := strings.Index(query, anchor)
	if idx < 0 {
		panic("store_sqlite: missing withdrawn-repo SQL anchor " + strconv.Quote(anchor) + " in query: " + query)
	}
	if strings.Contains(query[idx+len(anchor):], anchor) {
		panic("store_sqlite: duplicate withdrawn-repo SQL anchor " + strconv.Quote(anchor) + " in query: " + query)
	}
	return query[:idx] + replacement + query[idx+len(anchor):]
}

func (w *withdrawnRepoSet) nodeExcluded(n *graph.Node) bool {
	return w != nil && n != nil && w.has(n.RepoPrefix)
}

func (w *withdrawnRepoSet) idExcludedFallback(id string) bool {
	if w == nil || id == "" {
		return false
	}
	for _, p := range w.list {
		if graph.IDHasRepoPrefix(id, p) {
			return true
		}
	}
	return false
}

// filterRepos removes withdrawn prefixes from repos. When repos was non-empty
// and every requested prefix is withdrawn, allExcluded is true so callers
// return empty instead of falling back to an unscoped scan.
func (w *withdrawnRepoSet) filterRepos(repos []string) (kept []string, allExcluded bool) {
	if w == nil || len(repos) == 0 {
		return repos, false
	}
	kept = make([]string, 0, len(repos))
	for _, r := range repos {
		if !w.has(r) {
			kept = append(kept, r)
		}
	}
	if len(kept) == 0 {
		return nil, true
	}
	return kept, false
}

// notInSQL builds `<col> NOT IN (?, ...)` for all prefixes in w.
func (w *withdrawnRepoSet) notInSQL(col string) (string, []any) {
	var sb strings.Builder
	sb.WriteString(col)
	sb.WriteString(" NOT IN (")
	args := make([]any, len(w.list))
	for i, p := range w.list {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('?')
		args[i] = p
	}
	sb.WriteByte(')')
	return sb.String(), args
}

// edgeEndpointNotWithdrawnSQL returns a SQL predicate that is true iff the
// endpoint node ID col does not belong to any withdrawn repository in genExpr.
//
// When the endpoint exists in nodes(id, view_gen), its authoritative
// repo_prefix column decides membership (so unprefixed single-repo rows with
// repo_prefix = ” whose file_path happens to start with "<prefix>/" are never
// falsely excluded, and non-path-prefixed contract nodes owned by the departing
// repo are excluded accurately).
//
// When the endpoint node row is absent (e.g., already drained during chunked
// removal or an unresolved/stdlib/builtin sentinel without a node row), only
// the ID string is available; the COALESCE fallback matches exact "<prefix>/"
// (ASCII '/'..<'0') and "<prefix>::" (ASCII ':'..<';') range bounds so prefix
// collisions ("app" vs "app-v2") and external targets ("external-call::...")
// stay exact. Note: an edge pointing at a non-path-prefixed node whose node row
// was already deleted cannot be attributed to a repo by ID alone, so physical
// removal drains incident edges alongside or before deleting such node rows.
func (w *withdrawnRepoSet) edgeEndpointNotWithdrawnSQL(col, genExpr string) (string, []any) {
	if genExpr == "view_gen" {
		// Unqualified "view_gen" inside the correlated subquery against nodes _wn
		// would resolve to _wn.view_gen (self-shadowing). Withdrawal filtering
		// only applies to baseViewGeneration (0), so pin to literal 0 to let
		// SQLite seek the (id, view_gen) primary key directly.
		genExpr = "0"
	}
	var sb strings.Builder
	args := make([]any, 0, len(w.list)*5)
	sb.WriteString("COALESCE((SELECT COALESCE(_wn.repo_prefix, '') IN (")
	for i, p := range w.list {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('?')
		args = append(args, p)
	}
	sb.WriteString(") FROM nodes _wn WHERE _wn.id = ")
	sb.WriteString(col)
	sb.WriteString(" AND _wn.view_gen = ")
	sb.WriteString(genExpr)
	sb.WriteString("), (")
	for i, p := range w.list {
		if i > 0 {
			sb.WriteString(" OR ")
		}
		sb.WriteString("(")
		sb.WriteString(col)
		sb.WriteString(" >= ? AND ")
		sb.WriteString(col)
		sb.WriteString(" < ?) OR (")
		sb.WriteString(col)
		sb.WriteString(" >= ? AND ")
		sb.WriteString(col)
		sb.WriteString(" < ?)")
		args = append(args, p+"/", p+"0", p+"::", p+":;")
	}
	sb.WriteString(")) = 0")
	return sb.String(), args
}

// edgeEndpointKeyNotWithdrawnSQL returns a SQL predicate that is true iff the
// symbol_ids key column keyCol does not resolve to an endpoint belonging to
// any withdrawn repository in baseViewGeneration (0).
//
// It resolves keyCol once via a correlated primary-key lookup into symbol_ids
// (never joining symbol_ids or nodes into the outer FROM clause, so SQLite
// drives the outer query from edges' key indexes) and applies the same
// authoritative nodes.repo_prefix + exact range-bound fallback semantics as
// edgeEndpointNotWithdrawnSQL.
func (w *withdrawnRepoSet) edgeEndpointKeyNotWithdrawnSQL(keyCol string) (string, []any) {
	var sb strings.Builder
	args := make([]any, 0, len(w.list)*5)
	sb.WriteString("COALESCE((SELECT COALESCE((SELECT COALESCE(_wn.repo_prefix, '') IN (")
	for i, p := range w.list {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('?')
		args = append(args, p)
	}
	sb.WriteString(") FROM nodes _wn WHERE _wn.id = _ws.text AND _wn.view_gen = 0), (")
	for i, p := range w.list {
		if i > 0 {
			sb.WriteString(" OR ")
		}
		sb.WriteString("(_ws.text >= ? AND _ws.text < ?) OR (_ws.text >= ? AND _ws.text < ?)")
		args = append(args, p+"/", p+"0", p+"::", p+":;")
	}
	sb.WriteString(")) FROM symbol_ids _ws WHERE _ws.key = ")
	sb.WriteString(keyCol)
	sb.WriteString("), 0) = 0")
	return sb.String(), args
}

// edgeKeyNotWithdrawnSQL builds a SQL predicate excluding edges whose
// fromKeyCol or toKeyCol resolves to a withdrawn repository in
// baseViewGeneration (0).
func (w *withdrawnRepoSet) edgeKeyNotWithdrawnSQL(fromKeyCol, toKeyCol string) (string, []any) {
	fromSQL, fromArgs := w.edgeEndpointKeyNotWithdrawnSQL(fromKeyCol)
	toSQL, toArgs := w.edgeEndpointKeyNotWithdrawnSQL(toKeyCol)
	args := make([]any, 0, len(fromArgs)+len(toArgs))
	args = append(args, fromArgs...)
	args = append(args, toArgs...)
	return "(" + fromSQL + " AND " + toSQL + ")", args
}

// filePathNotWithdrawnSQL returns a SQL predicate that is true iff file path
// col does not belong to any withdrawn repository in genExpr. When a node with
// that file_path exists in nodes, its authoritative repo_prefix decides; when
// absent (already drained), exact "<prefix>/" range bounds decide.
func (w *withdrawnRepoSet) filePathNotWithdrawnSQL(col, genExpr string) (string, []any) {
	if genExpr == "view_gen" {
		genExpr = "0"
	}
	var sb strings.Builder
	args := make([]any, 0, len(w.list)*3)
	sb.WriteString("COALESCE((SELECT COALESCE(_wn.repo_prefix, '') IN (")
	for i, p := range w.list {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('?')
		args = append(args, p)
	}
	sb.WriteString(") FROM nodes _wn WHERE _wn.file_path = ")
	sb.WriteString(col)
	sb.WriteString(" AND _wn.view_gen = ")
	sb.WriteString(genExpr)
	sb.WriteString(" LIMIT 1), (")
	for i, p := range w.list {
		if i > 0 {
			sb.WriteString(" OR ")
		}
		sb.WriteString("(")
		sb.WriteString(col)
		sb.WriteString(" >= ? AND ")
		sb.WriteString(col)
		sb.WriteString(" < ?)")
		args = append(args, p+"/", p+"0")
	}
	sb.WriteString(")) = 0")
	return sb.String(), args
}

// WithdrawRepoPrefix marks prefix as withdrawn from filtered base-corpus reads
// until the returned release function is invoked. Withdrawals are refcounted
// per prefix and the release function is idempotent.
//
// Withdrawing an empty prefix (an unprefixed single-repo repository) is an
// intentional no-op: single-repo stores have no peer repositories to isolate
// during removal, and empty repo_prefix is shared with unowned global rows.
func (s *Store) WithdrawRepoPrefix(prefix string) func() {
	if s.coreless() || prefix == "" {
		return func() {}
	}
	s.withdrawnMu.Lock()
	if s.withdrawnCounts == nil {
		s.withdrawnCounts = make(map[string]int)
	}
	s.withdrawnCounts[prefix]++
	if s.withdrawnCounts[prefix] == 1 {
		s.rebuildWithdrawnLocked()
	}
	s.withdrawnMu.Unlock()

	return sync.OnceFunc(func() {
		s.withdrawnMu.Lock()
		defer s.withdrawnMu.Unlock()
		count := s.withdrawnCounts[prefix]
		if count <= 1 {
			delete(s.withdrawnCounts, prefix)
			s.rebuildWithdrawnLocked()
		} else {
			s.withdrawnCounts[prefix] = count - 1
		}
	})
}

func (s *Store) rebuildWithdrawnLocked() {
	if len(s.withdrawnCounts) == 0 {
		s.withdrawn.Store(nil)
	} else {
		list := make([]string, 0, len(s.withdrawnCounts))
		set := make(map[string]struct{}, len(s.withdrawnCounts))
		for p := range s.withdrawnCounts {
			list = append(list, p)
			set[p] = struct{}{}
		}
		slices.Sort(list)
		s.withdrawn.Store(&withdrawnRepoSet{set: set, list: list})
	}
	s.withdrawnEpoch.Add(1)
	if s.bundles != nil {
		s.bundles.clearBase()
	}
}

// registeredWithdrawn returns the store core's currently withdrawn prefixes
// (minus any prefixes exempted on this handle via AllowingWithdrawn),
// independent of whether SQL filtering is opted in on this handle.
func (s *Store) registeredWithdrawn() *withdrawnRepoSet {
	if s.coreless() {
		return nil
	}
	w := s.withdrawn.Load()
	if w == nil || len(w.list) == 0 {
		return nil
	}
	if len(s.allowedWithdrawn) == 0 {
		return w
	}
	kept := make([]string, 0, len(w.list))
	for _, p := range w.list {
		if _, ok := s.allowedWithdrawn[p]; !ok {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	if len(kept) == len(w.list) {
		return w
	}
	set := make(map[string]struct{}, len(kept))
	for _, p := range kept {
		set[p] = struct{}{}
	}
	return &withdrawnRepoSet{set: set, list: kept}
}

// effectiveWithdrawn returns the active withdrawn-prefix set for this handle,
// or nil on the lock-free fast path when this handle is unfiltered or no
// base-corpus prefix is excluded.
func (s *Store) effectiveWithdrawn() *withdrawnRepoSet {
	if s.coreless() {
		return nil
	}
	return s.effectiveWithdrawnFor(s.viewGen)
}

// effectiveWithdrawnFor returns the active withdrawn-prefix set for an
// explicit payload view generation (only baseViewGeneration on opt-in filtered
// serving handles is affected).
func (s *Store) effectiveWithdrawnFor(viewGen int64) *withdrawnRepoSet {
	if s.coreless() || viewGen != baseViewGeneration || !s.filterWithdrawn {
		return nil
	}
	return s.registeredWithdrawn()
}

// IsRepoWithdrawn reports whether prefix is currently withdrawn in this store
// (respecting any AllowingWithdrawn exemptions on this handle).
func (s *Store) IsRepoWithdrawn(prefix string) bool {
	w := s.registeredWithdrawn()
	return w != nil && w.has(prefix)
}

// WithdrawnRepoPrefixes returns the sorted list of withdrawn prefixes active
// in this store (respecting any AllowingWithdrawn exemptions on this handle).
func (s *Store) WithdrawnRepoPrefixes() []string {
	w := s.registeredWithdrawn()
	if w == nil {
		return nil
	}
	return slices.Clone(w.list)
}

// WithdrawnRepoEpoch returns a monotonic counter incremented whenever the
// store's withdrawn-prefix set changes.
func (s *Store) WithdrawnRepoEpoch() uint64 {
	if s.coreless() {
		return 0
	}
	return s.withdrawnEpoch.Load()
}

// WithWithdrawnFilter returns a non-owning handle over the same store core
// that excludes withdrawn repositories from base-corpus reads.
func (s *Store) WithWithdrawnFilter() *Store {
	if s.coreless() || s.filterWithdrawn {
		return s
	}
	copyHandle := *s
	copyHandle.ownsCore = false
	copyHandle.filterWithdrawn = true
	return &copyHandle
}

// IsWithdrawnFiltered reports whether this handle opts into withdrawn-repo
// SQL filtering for base-corpus serving reads.
func (s *Store) IsWithdrawnFiltered() bool {
	return s != nil && s.filterWithdrawn
}

// WithWithdrawnRepoFilter implements graph.WithdrawnRepoFilterer.
func (s *Store) WithWithdrawnRepoFilter() graph.Store {
	return s.WithWithdrawnFilter()
}

// WithWithdrawnRepoFilterReader implements graph.WithdrawnRepoFilteredReader.
func (s *Store) WithWithdrawnRepoFilterReader() graph.Reader {
	return s.WithWithdrawnFilter()
}

// Unfiltered returns a non-owning handle over the same store that bypasses
// withdrawn-prefix filtering. Reserved for internal teardown/restub planning
// and physical-storage verification.
func (s *Store) Unfiltered() *Store {
	if s.coreless() {
		return s
	}
	copyHandle := *s
	copyHandle.ownsCore = false
	copyHandle.filterWithdrawn = false
	copyHandle.allowedWithdrawn = nil
	return &copyHandle
}

// SharesCore reports whether s and other are handles over the same open
// database core (ignoring handle-local options such as withdrawn filtering).
func (s *Store) SharesCore(other *Store) bool {
	return s != nil && other != nil && !s.coreless() && s.storeCore == other.storeCore
}

// StoreCoreKey returns a comparable identity for the open database core
// independent of handle-local withdrawal filtering or allowances, or nil for a
// coreless handle. Callers caching filtered results MUST partition by
// EffectiveWithdrawnKey alongside this core key.
func (s *Store) StoreCoreKey() any {
	if s == nil || s.coreless() {
		return nil
	}
	return s.storeCore
}

// EffectiveWithdrawnKey returns a deterministic key describing the exact set
// of repository prefixes currently excluded by this handle, or "" when this
// handle excludes no prefixes (steady state, raw handle, derived generation, or
// all currently withdrawn prefixes allowed via AllowingWithdrawn).
func (s *Store) EffectiveWithdrawnKey() string {
	return s.effectiveWithdrawn().cacheKey()
}

// HasAllowedWithdrawn reports whether this handle carries per-request
// AllowingWithdrawn exemptions (admitted before withdrawal began).
func (s *Store) HasAllowedWithdrawn() bool {
	return s != nil && len(s.allowedWithdrawn) > 0
}

// UnfilteredStore implements graph.UnfilteredStoreReader.
func (s *Store) UnfilteredStore() graph.Store {
	return s.Unfiltered()
}

// AllowingWithdrawn returns a non-owning handle that still reads rows from the
// specified withdrawn prefixes (for requests admitted before withdrawal began).
func (s *Store) AllowingWithdrawn(prefixes ...string) *Store {
	if s.coreless() || len(prefixes) == 0 {
		return s
	}
	merged := make(map[string]struct{}, len(s.allowedWithdrawn)+len(prefixes))
	for p := range s.allowedWithdrawn {
		merged[p] = struct{}{}
	}
	added := false
	for _, p := range prefixes {
		if p != "" {
			merged[p] = struct{}{}
			added = true
		}
	}
	if !added {
		return s
	}
	copyHandle := *s
	copyHandle.ownsCore = false
	copyHandle.allowedWithdrawn = merged
	return &copyHandle
}

// AllowingWithdrawnRepos implements graph.WithdrawnReposAllowingReader.
func (s *Store) AllowingWithdrawnRepos(prefixes ...string) graph.Reader {
	return s.AllowingWithdrawn(prefixes...)
}

// AllowingWithdrawnStore implements graph.WithdrawnReposAllowingStore.
func (s *Store) AllowingWithdrawnStore(prefixes ...string) graph.Store {
	return s.AllowingWithdrawn(prefixes...)
}
