package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"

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

// mapBareRootEntry is the one place a repository entry naming a bare
// repository root (`repo/` of `git clone --bare <url> repo/.git`) becomes an
// entry for the worktree on the repository's HEAD branch. Warmup and the
// lifecycle sweeps (ResolveConfiguredRepos), registration (reload, control
// track, MCP track) and reload's tracked-root matching all go through it.
//
// The mapped entry keeps the bare entry's prefix — its explicit `name:`, or
// the bare directory's name — so the repository keeps its symbol IDs,
// sessions and scoping, and two bare-layout repositories whose HEAD worktrees
// are both `main/` never collide. Registration accepts the worktree under
// that prefix (configuredPrefixCollisionBefore treats the bare entry as the
// worktree's configured owner), and the config file is left as written.
//
// mapped is false, with entry unchanged, for anything that is not a bare root.
// err is non-nil when no single worktree can stand in for the root; the caller
// keeps whatever the prefix already holds and retries on its next pass.
func (mi *MultiIndexer) mapBareRootEntry(ctx context.Context, entry config.RepoEntry) (out config.RepoEntry, mapped bool, err error) {
	if !IsBareRepoRoot(entry.Path) {
		return entry, false, nil
	}
	key := absRepoRoot(entry.Path)
	res, err := ResolveBareRootWorktree(ctx, entry.Path)
	if err != nil {
		mi.noteBareRoot(key, bareRootOutcome{skip: err})
		return entry, false, err
	}
	if res == nil { // no longer bare between the two reads
		return entry, false, nil
	}
	out = entry
	out.Name = config.ResolvePrefix(entry)
	out.Path = res.Worktree
	mi.noteBareRoot(key, bareRootOutcome{worktree: res.Worktree})
	return out, true, nil
}

// mapConfiguredBareRoots applies mapBareRootEntry to a configured repository
// list. An entry that cannot be mapped is left out of this pass (its prefix
// and corpus are kept; see KeepConfiguredPrefix), and so is a bare entry whose
// HEAD worktree is configured on its own. Each outcome is logged once per
// root and outcome.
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
		mapped, ok, err := mi.mapBareRootEntry(ctx, entry)
		if err != nil {
			continue
		}
		if ok && configuredElsewhere(entries, i, mapped.Path) {
			mi.noteBareRoot(absRepoRoot(entry.Path), bareRootOutcome{worktree: mapped.Path, skip: errBareRootServedElsewhere})
			continue
		}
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
		if samePathOrDirectory(other.Path, worktree) {
			return true
		}
	}
	return false
}

func samePathOrDirectory(a, b string) bool {
	return pathkey.SamePathIdentity(absRepoRoot(a), absRepoRoot(b)) || sameDirectory(a, b)
}

// KeepConfiguredPrefix reports whether startup orphan maintenance must keep a
// configured entry's prefix. Only a bare entry whose HEAD worktree is served
// by an entry of its own gives its prefix up: the corpus there is what an
// older release indexed at the bare root (every worktree at once), and the
// checkout it held is served elsewhere. A bare entry whose mapping failed —
// several worktrees and none on HEAD's branch after a checkout or bisect in
// main/, or a failed `git worktree list` — keeps its prefix and its corpus
// until a later pass maps it.
func (mi *MultiIndexer) KeepConfiguredPrefix(entry config.RepoEntry) bool {
	outcome, ok := mi.bareRootOutcomeFor(absRepoRoot(entry.Path))
	return !ok || !errors.Is(outcome.skip, errBareRootServedElsewhere)
}

// servesConfiguredBareRoot reports whether root is the worktree a bare entry
// that IS in the configuration was last mapped to. Tracking such a worktree
// must not add it to the configuration: the bare entry already stands for it.
// A bare root that reached registration without a config entry (an explicit
// track) is persisted as usual.
func (mi *MultiIndexer) servesConfiguredBareRoot(root string) bool {
	bare, ok := mi.bareRootServedBy(root)
	if !ok || mi.configMgr == nil {
		return false
	}
	return mi.configMgr.Global().FindRepoByPath(bare) != nil
}

// recordTrackedRepo adds a registered repository to the in-memory global
// configuration — the one place both registration routes (a full track and a
// warm reconcile) do so. A worktree that a configured bare repository root
// stands for is skipped: the config keeps the bare entry as written, and
// adding the worktree would both rewrite the user's file on the next save and
// bump the repository-list revision, which makes any prefix preparation
// running in parallel fail with a configuration-changed error.
func (mi *MultiIndexer) recordTrackedRepo(entry config.RepoEntry) {
	if mi.configMgr == nil || mi.servesConfiguredBareRoot(entry.Path) {
		return
	}
	if err := mi.configMgr.Global().AddRepo(entry); err != nil {
		mi.logger.Warn("failed to add repo to config", zap.Error(err))
	}
}

// bareRootServedBy returns the configured bare root last mapped to worktree.
func (mi *MultiIndexer) bareRootServedBy(worktree string) (string, bool) {
	bare := ""
	mi.bareRoots.Range(func(k, v any) bool {
		if outcome, ok := v.(bareRootOutcome); ok && outcome.skip == nil && samePathOrDirectory(outcome.worktree, worktree) {
			bare = k.(string)
			return false
		}
		return true
	})
	return bare, bare != ""
}

// bareRootMapsTo reports whether bare is a bare repository root whose HEAD
// worktree is root, preferring the last recorded mapping over running git.
func (mi *MultiIndexer) bareRootMapsTo(ctx context.Context, bare, root string) bool {
	if !IsBareRepoRoot(bare) {
		return false
	}
	worktree := ""
	if outcome, ok := mi.bareRootOutcomeFor(absRepoRoot(bare)); ok && outcome.skip == nil {
		worktree = outcome.worktree
	} else if res, err := ResolveBareRootWorktree(ctx, bare); err == nil && res != nil {
		worktree = res.Worktree
	}
	return worktree != "" && samePathOrDirectory(worktree, root)
}

// BareRootCorpusRelocated reports whether entry — a configured bare root
// mapped to its HEAD worktree — still has a persisted corpus rooted at the bare
// directory, as an older release indexed it (every worktree, paths such as
// `main/internal/x.go`). The prefix then needs one full re-index in place,
// which replaces the stale rows, rather than an incremental reconcile against
// file keys that no longer name anything under the new root.
//
// It samples the persisted file keys and counts how many name a file under
// the worktree versus under the bare directory.
func (mi *MultiIndexer) BareRootCorpusRelocated(entry config.RepoEntry, prior map[string]int64) bool {
	if len(prior) == 0 {
		return false
	}
	bare, ok := mi.bareRootServedBy(entry.Path)
	if !ok {
		return false
	}
	keys := make([]string, 0, len(prior))
	for k := range prior {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	const sample = 64
	if len(keys) > sample {
		step := len(keys) / sample
		picked := make([]string, 0, sample)
		for i := 0; i < len(keys) && len(picked) < sample; i += step {
			picked = append(picked, keys[i])
		}
		keys = picked
	}
	underWorktree, underBare := 0, 0
	for _, k := range keys {
		rel := filepath.FromSlash(k)
		if fileExists(filepath.Join(entry.Path, rel)) {
			underWorktree++
		}
		if fileExists(filepath.Join(bare, rel)) {
			underBare++
		}
	}
	return underBare > underWorktree
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// noteBareRoot records how a configured bare root was resolved and logs the
// outcome the first time it is seen (or when it changes).
func (mi *MultiIndexer) noteBareRoot(key string, outcome bareRootOutcome) {
	prev, loaded := mi.bareRoots.Swap(key, outcome)
	if mi.configMgr != nil {
		old, _ := prev.(bareRootOutcome)
		current := outcome.worktree
		if outcome.skip != nil {
			current = ""
		}
		mi.configMgr.SetMappedWorktree(key, old.worktree, current)
	}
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
		mi.logger.Warn("configured repository is a bare git repository with no single worktree to index; keeping its existing index and retrying later",
			zap.String("path", key), zap.Error(outcome.skip))
	default:
		mi.logger.Warn("configured repository is a bare git repository; indexing its HEAD worktree under the same prefix",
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
