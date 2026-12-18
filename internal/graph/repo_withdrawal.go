package graph

import (
	"reflect"
	"strings"
)

// RepoWithdrawalController marks repository prefixes as withdrawn from unscoped
// serving reads from the moment a repository begins removal until its rows are
// gone. Withdrawals are reference-counted per prefix so overlapping lifecycle
// and teardown paths do not release each other's exclusion early.
type RepoWithdrawalController interface {
	// WithdrawRepoPrefix excludes prefix from filtered serving reads until the
	// returned release function is called. Calling release more than once is a
	// no-op.
	//
	// Withdrawing an empty prefix (an unprefixed single-repo repository) is an
	// intentional no-op and returns a no-op release function: single-repo stores
	// have no sibling repositories to isolate during teardown, and empty
	// repo_prefix is shared with unowned synthetic/global rows.
	WithdrawRepoPrefix(prefix string) (release func())
}

// RepoWithdrawalObserver exposes read-only withdrawal state and a monotonic
// change epoch for caches and text-search fan-out layers.
type RepoWithdrawalObserver interface {
	IsRepoWithdrawn(prefix string) bool
	WithdrawnRepoPrefixes() []string
	WithdrawnRepoEpoch() uint64
}

// WithdrawnRepoFilterer derives a non-owning Store handle that excludes
// withdrawn repositories from base-corpus reads. Raw store handles (used by
// indexers, resolvers, DeltaWriter, and teardown/untrack planners) stay
// unfiltered by construction; serving entrypoints opt in through this helper.
type WithdrawnRepoFilterer interface {
	WithWithdrawnRepoFilter() Store
}

// WithdrawnRepoFilteredReader derives a non-owning Reader handle that excludes
// withdrawn repositories from base-corpus reads.
type WithdrawnRepoFilteredReader interface {
	WithWithdrawnRepoFilterReader() Reader
}

// UnfilteredStoreReader returns a Store handle that ignores withdrawn-prefix
// filtering. Reserved for internal teardown/restub planning and physical
// storage verification.
type UnfilteredStoreReader interface {
	UnfilteredStore() Store
}

// WithdrawnReposAllowingReader derives a Reader handle that still sees the
// named withdrawn prefixes, allowing a serving request admitted before
// withdrawal began to finish over a coherent corpus.
type WithdrawnReposAllowingReader interface {
	AllowingWithdrawnRepos(prefixes ...string) Reader
}

// WithdrawnReposAllowingStore derives a Store handle that still sees the named
// withdrawn prefixes while remaining filtered for any other withdrawn repos.
type WithdrawnReposAllowingStore interface {
	AllowingWithdrawnStore(prefixes ...string) Store
}

// WithdrawRepoPrefix withdraws prefix on target if it implements
// RepoWithdrawalController, returning an idempotent release function.
func WithdrawRepoPrefix(target any, prefix string) func() {
	if target == nil || prefix == "" {
		return func() {}
	}
	ctrl, ok := target.(RepoWithdrawalController)
	if !ok {
		return func() {}
	}
	release := ctrl.WithdrawRepoPrefix(prefix)
	if release == nil {
		return func() {}
	}
	return release
}

// IsRepoWithdrawn reports whether target has prefix currently withdrawn.
func IsRepoWithdrawn(target any, prefix string) bool {
	if target == nil || prefix == "" {
		return false
	}
	obs, ok := target.(RepoWithdrawalObserver)
	if !ok {
		return false
	}
	return obs.IsRepoWithdrawn(prefix)
}

// WithdrawnRepoPrefixes returns the sorted list of withdrawn prefixes currently
// active on target, or nil when none are withdrawn or target does not track
// withdrawals.
func WithdrawnRepoPrefixes(target any) []string {
	if target == nil {
		return nil
	}
	obs, ok := target.(RepoWithdrawalObserver)
	if !ok {
		return nil
	}
	return obs.WithdrawnRepoPrefixes()
}

// WithdrawnRepoEpoch returns the monotonic withdrawal change epoch of target,
// or 0 if target does not track withdrawn repositories.
func WithdrawnRepoEpoch(target any) uint64 {
	if target == nil {
		return 0
	}
	obs, ok := target.(RepoWithdrawalObserver)
	if !ok {
		return 0
	}
	return obs.WithdrawnRepoEpoch()
}

func sameConcreteType(a, b any) bool {
	return reflect.TypeOf(a) == reflect.TypeOf(b)
}

// WithWithdrawnRepoFilter returns a Store handle that excludes withdrawn
// repositories from base-corpus reads when supported, or store unchanged
// otherwise. Serving entrypoints (MCP, HTTP, daemon query probes) opt in via
// this helper so internal write-planning handles stay raw by construction.
//
// Checking sameConcreteType prevents Go struct-embedding method promotion on
// decorator structs (e.g. test/instrumentation wrappers embedding *Store) from
// silently stripping the outer wrapper.
func WithWithdrawnRepoFilter(store Store) Store {
	if store == nil {
		return nil
	}
	if f, ok := store.(WithdrawnRepoFilterer); ok {
		if filtered := f.WithWithdrawnRepoFilter(); filtered != nil && sameConcreteType(store, filtered) {
			return filtered
		}
	}
	return store
}

// WithWithdrawnRepoFilterReader returns a Reader handle that excludes withdrawn
// repositories from base-corpus reads when supported, or r unchanged otherwise.
func WithWithdrawnRepoFilterReader(r Reader) Reader {
	if r == nil {
		return nil
	}
	if f, ok := r.(WithdrawnRepoFilteredReader); ok {
		if filtered := f.WithWithdrawnRepoFilterReader(); filtered != nil && sameConcreteType(r, filtered) {
			return filtered
		}
	}
	if f, ok := r.(WithdrawnRepoFilterer); ok {
		if filtered := f.WithWithdrawnRepoFilter(); filtered != nil && sameConcreteType(r, filtered) {
			return filtered
		}
	}
	return r
}

// WithWithdrawnRepoFilterSymbolSearcher returns a SymbolSearcher handle that
// excludes withdrawn repositories from base-corpus reads when supported, or s
// unchanged otherwise.
func WithWithdrawnRepoFilterSymbolSearcher(s SymbolSearcher) SymbolSearcher {
	if s == nil {
		return nil
	}
	if f, ok := s.(WithdrawnRepoFilterer); ok {
		if filtered, ok := f.WithWithdrawnRepoFilter().(SymbolSearcher); ok && filtered != nil && sameConcreteType(s, filtered) {
			return filtered
		}
	}
	return s
}

// WithWithdrawnRepoFilterVectorSearcher returns a VectorSearcher handle that
// excludes withdrawn repositories from base-corpus reads when supported, or s
// unchanged otherwise.
func WithWithdrawnRepoFilterVectorSearcher(s VectorSearcher) VectorSearcher {
	if s == nil {
		return nil
	}
	if f, ok := s.(WithdrawnRepoFilterer); ok {
		if filtered, ok := f.WithWithdrawnRepoFilter().(VectorSearcher); ok && filtered != nil && sameConcreteType(s, filtered) {
			return filtered
		}
	}
	return s
}

// UnfilteredStore returns an unfiltered view of store when supported, or store
// unchanged otherwise.
func UnfilteredStore(store Store) Store {
	if store == nil {
		return nil
	}
	if u, ok := store.(UnfilteredStoreReader); ok {
		if raw := u.UnfilteredStore(); raw != nil && sameConcreteType(store, raw) {
			return raw
		}
	}
	return store
}

// AllowingWithdrawnReader returns a Reader that allows reads of the specified
// withdrawn prefixes when supported, or r unchanged otherwise.
func AllowingWithdrawnReader(r Reader, prefixes ...string) Reader {
	if r == nil || len(prefixes) == 0 {
		return r
	}
	if a, ok := r.(WithdrawnReposAllowingReader); ok {
		if allowed := a.AllowingWithdrawnRepos(prefixes...); allowed != nil && sameConcreteType(r, allowed) {
			return allowed
		}
	}
	return r
}

// AllowingWithdrawnStore returns a Store that allows reads of the specified
// withdrawn prefixes when supported, or store unchanged otherwise.
func AllowingWithdrawnStore(store Store, prefixes ...string) Store {
	if store == nil || len(prefixes) == 0 {
		return store
	}
	if a, ok := store.(WithdrawnReposAllowingStore); ok {
		if allowed := a.AllowingWithdrawnStore(prefixes...); allowed != nil && sameConcreteType(store, allowed) {
			return allowed
		}
	}
	return store
}

// AllowingWithdrawnSymbolSearcher returns a SymbolSearcher that allows reads of
// the specified withdrawn prefixes when supported, or s unchanged otherwise.
func AllowingWithdrawnSymbolSearcher(s SymbolSearcher, prefixes ...string) SymbolSearcher {
	if s == nil || len(prefixes) == 0 {
		return s
	}
	if a, ok := s.(WithdrawnReposAllowingReader); ok {
		if allowed, ok := a.AllowingWithdrawnRepos(prefixes...).(SymbolSearcher); ok && allowed != nil && sameConcreteType(s, allowed) {
			return allowed
		}
	}
	return s
}

// AllowingWithdrawnVectorSearcher returns a VectorSearcher that allows reads of
// the specified withdrawn prefixes when supported, or s unchanged otherwise.
func AllowingWithdrawnVectorSearcher(s VectorSearcher, prefixes ...string) VectorSearcher {
	if s == nil || len(prefixes) == 0 {
		return s
	}
	if a, ok := s.(WithdrawnReposAllowingReader); ok {
		if allowed, ok := a.AllowingWithdrawnRepos(prefixes...).(VectorSearcher); ok && allowed != nil && sameConcreteType(s, allowed) {
			return allowed
		}
	}
	return s
}

// IDHasRepoPrefix reports whether a graph node or sentinel ID syntactically
// belongs to repoPrefix on a path ("<prefix>/...") or sentinel ("<prefix>::...")
// boundary. Used only as a fallback when no hydrated node row exists; whenever
// a node row exists its RepoPrefix field is authoritative.
func IDHasRepoPrefix(id, repoPrefix string) bool {
	if id == "" || repoPrefix == "" || len(id) <= len(repoPrefix) {
		return false
	}
	if !strings.HasPrefix(id, repoPrefix) {
		return false
	}
	rest := id[len(repoPrefix):]
	return rest[0] == '/' || strings.HasPrefix(rest, "::")
}
