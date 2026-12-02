package indexer

import (
	"context"
	"errors"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/pathkey"
)

// bareRootOutcome is what a configured bare repository root resolved to: the
// worktree indexed in its place, or why it is skipped.
type bareRootOutcome struct {
	worktree string
	skip     error
}

// errBareRootServedElsewhere reports a bare root whose HEAD worktree is itself
// a configured repository: indexing it twice would build two graphs of one
// checkout.
var errBareRootServedElsewhere = errors.New("bare repository root maps to a worktree that is configured on its own")

// mapConfiguredBareRoots replaces each configured entry whose path is a bare
// repository root (`repo/` of `git clone --bare <url> repo/.git`) with an
// entry for the worktree on the repository's HEAD branch.
//
// Releases before this mapping let `gortex init` and `gortex track` register
// such a root. A bare root is nobody's working copy, and the disk walks skip
// the repository's own worktrees, so indexed as configured it would become an
// empty graph without a word; before that skip, it indexed every worktree. The
// config file is left as written: the mapping happens each time the daemon
// reads it.
//
// The mapped entry takes the worktree's own prefix, as tracking the worktree
// directly would. An entry is dropped, with a warning, when no single worktree can stand in
// for the root (none on HEAD's branch and several to choose from, or none at
// all), or when the HEAD worktree is configured as an entry of its own. Each
// outcome is logged once per root and outcome.
func (mi *MultiIndexer) mapConfiguredBareRoots(ctx context.Context, entries []config.RepoEntry) []config.RepoEntry {
	var out []config.RepoEntry
	for i, entry := range entries {
		if !IsBareRepoRoot(entry.Path) {
			if out != nil {
				out = append(out, entry)
			}
			continue
		}
		if out == nil {
			out = append(make([]config.RepoEntry, 0, len(entries)), entries[:i]...)
		}
		key := absRepoRoot(entry.Path)
		res, err := ResolveBareRootWorktree(ctx, entry.Path)
		if err != nil {
			mi.noteBareRoot(key, bareRootOutcome{skip: err})
			continue
		}
		if res == nil { // no longer bare between the two reads
			out = append(out, entry)
			continue
		}
		if configuredElsewhere(entries, i, res.Worktree) {
			mi.noteBareRoot(key, bareRootOutcome{worktree: res.Worktree, skip: errBareRootServedElsewhere})
			continue
		}
		// The worktree is indexed under its own prefix, exactly as
		// `gortex track <worktree>` would: the bare entry still owns its
		// prefix in the config, so reusing it for another root is a
		// collision, and an explicit name on it names the bare path.
		mapped := entry
		mapped.Name = ""
		mapped.Path = res.Worktree
		mi.noteBareRoot(key, bareRootOutcome{worktree: res.Worktree})
		out = append(out, mapped)
	}
	if out == nil {
		return entries
	}
	return out
}

// configuredElsewhere reports whether a configured entry other than entries[self]
// names worktree.
func configuredElsewhere(entries []config.RepoEntry, self int, worktree string) bool {
	for j, other := range entries {
		if j == self {
			continue
		}
		if pathkey.SamePathIdentity(absRepoRoot(other.Path), absRepoRoot(worktree)) || sameDirectory(other.Path, worktree) {
			return true
		}
	}
	return false
}

// noteBareRoot records how a configured bare root was resolved and logs the
// outcome the first time it is seen (or when it changes).
func (mi *MultiIndexer) noteBareRoot(key string, outcome bareRootOutcome) {
	prev, loaded := mi.bareRoots.Swap(key, outcome)
	if loaded {
		if p, ok := prev.(bareRootOutcome); ok && p.worktree == outcome.worktree && errorText(p.skip) == errorText(outcome.skip) {
			return
		}
	}
	if mi.logger == nil {
		return
	}
	switch {
	case errors.Is(outcome.skip, errBareRootServedElsewhere):
		mi.logger.Warn("configured repository is a bare git repository whose HEAD worktree is configured on its own; skipping the bare entry",
			zap.String("path", key), zap.String("worktree", outcome.worktree))
	case outcome.skip != nil:
		mi.logger.Warn("configured repository is a bare git repository with no single worktree to index; skipping it",
			zap.String("path", key), zap.Error(outcome.skip))
	default:
		mi.logger.Warn("configured repository is a bare git repository; indexing its HEAD worktree instead",
			zap.String("path", key), zap.String("worktree", outcome.worktree))
	}
}

// bareRootOutcomeFor returns the recorded resolution of a configured bare
// root, if any.
func (mi *MultiIndexer) bareRootOutcomeFor(root string) (bareRootOutcome, bool) {
	v, ok := mi.bareRoots.Load(root)
	if !ok {
		return bareRootOutcome{}, false
	}
	outcome, ok := v.(bareRootOutcome)
	return outcome, ok
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
