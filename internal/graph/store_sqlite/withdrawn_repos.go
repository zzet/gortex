package store_sqlite

import (
	"slices"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

var (
	_ graph.RepoWithdrawalController     = (*Store)(nil)
	_ graph.RepoWithdrawalObserver       = (*Store)(nil)
	_ graph.UnfilteredStoreReader        = (*Store)(nil)
	_ graph.WithdrawnReposAllowingReader = (*Store)(nil)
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
// falsely excluded). When the endpoint node row is absent (e.g., already
// drained during chunked removal or an unresolved/stdlib/builtin sentinel), it
// falls back to exact "<prefix>/" and "<prefix>::" range bounds so prefix
// collisions ("app" vs "app-v2") and external targets ("external-call::...")
// stay exact.
func (w *withdrawnRepoSet) edgeEndpointNotWithdrawnSQL(col, genExpr string) (string, []any) {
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

// edgeNotWithdrawnSQL builds a SQL predicate excluding edges whose fromCol or
// toCol belongs to a withdrawn repository.
func (w *withdrawnRepoSet) edgeNotWithdrawnSQL(fromCol, toCol, genExpr string) (string, []any) {
	fromSQL, fromArgs := w.edgeEndpointNotWithdrawnSQL(fromCol, genExpr)
	toSQL, toArgs := w.edgeEndpointNotWithdrawnSQL(toCol, genExpr)
	args := make([]any, 0, len(fromArgs)+len(toArgs))
	args = append(args, fromArgs...)
	args = append(args, toArgs...)
	return "(" + fromSQL + " AND " + toSQL + ")", args
}

// WithdrawRepoPrefix marks prefix as withdrawn from unscoped base-corpus reads
// until the returned release function is invoked. Withdrawals are refcounted
// per prefix and the release function is idempotent.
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

// effectiveWithdrawn returns the active withdrawn-prefix set for this handle,
// or nil on the lock-free fast path when no base-corpus prefix is excluded.
func (s *Store) effectiveWithdrawn() *withdrawnRepoSet {
	if s.coreless() {
		return nil
	}
	return s.effectiveWithdrawnFor(s.viewGen)
}

// effectiveWithdrawnFor returns the active withdrawn-prefix set for an
// explicit payload view generation (only baseViewGeneration is affected).
func (s *Store) effectiveWithdrawnFor(viewGen int64) *withdrawnRepoSet {
	if s.coreless() || viewGen != baseViewGeneration || s.ignoreWithdrawn {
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

// IsRepoWithdrawn reports whether prefix is excluded on this handle.
func (s *Store) IsRepoWithdrawn(prefix string) bool {
	w := s.effectiveWithdrawn()
	return w != nil && w.has(prefix)
}

// WithdrawnRepoPrefixes returns the sorted list of withdrawn prefixes active
// on this handle.
func (s *Store) WithdrawnRepoPrefixes() []string {
	w := s.effectiveWithdrawn()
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

// Unfiltered returns a non-owning handle over the same store that bypasses
// withdrawn-prefix filtering. Reserved for internal teardown/restub planning
// and physical-storage verification.
func (s *Store) Unfiltered() *Store {
	if s.coreless() {
		return s
	}
	copyHandle := *s
	copyHandle.ownsCore = false
	copyHandle.ignoreWithdrawn = true
	copyHandle.allowedWithdrawn = nil
	return &copyHandle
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
