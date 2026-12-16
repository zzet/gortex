package graph

import "strings"

// RepoWithdrawalController marks repository prefixes as withdrawn from unscoped
// reads from the moment a repository begins removal until its rows are gone.
// Withdrawals are reference-counted per prefix so overlapping lifecycle and
// teardown paths do not release each other's exclusion early.
type RepoWithdrawalController interface {
	// WithdrawRepoPrefix excludes prefix from unscoped reads until the returned
	// release function is called. Calling release more than once is a no-op.
	// An empty prefix is a no-op and returns a no-op release function.
	WithdrawRepoPrefix(prefix string) (release func())
}

// RepoWithdrawalObserver exposes read-only withdrawal state and a monotonic
// change epoch for caches and text-search fan-out layers.
type RepoWithdrawalObserver interface {
	IsRepoWithdrawn(prefix string) bool
	WithdrawnRepoPrefixes() []string
	WithdrawnRepoEpoch() uint64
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

// UnfilteredStore returns an unfiltered view of store when supported, or store
// unchanged otherwise.
func UnfilteredStore(store Store) Store {
	if store == nil {
		return nil
	}
	if u, ok := store.(UnfilteredStoreReader); ok {
		if raw := u.UnfilteredStore(); raw != nil {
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
		if allowed := a.AllowingWithdrawnRepos(prefixes...); allowed != nil {
			return allowed
		}
	}
	return r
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
