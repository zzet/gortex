package indexer

import (
	"context"
	"path/filepath"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// orderDefaultBranchFirst moves every configured checkout that has its
// family's default branch checked out ahead of the rest, keeping the relative
// order otherwise.
//
// The first dedicated graph a new family admits becomes its primary, and a
// later one never takes the role over on its own. When one pass admits several
// checkouts of a family nobody has tracked before (a boot over a fresh
// catalog, a reload that adds them together), configuration order would
// otherwise decide which branch every automatic worktree composes over. This
// makes the default branch — the bare repository's HEAD, or origin/HEAD —
// win that first admission. A family with one configured checkout, or whose
// default branch the ref files do not name, keeps configuration order. So does
// a checkout that shares its name with another entry: the first one registered
// takes the name, and that must stay the configuration's choice.
//
// Only small marker and ref files are read; no git process runs.
func orderDefaultBranchFirst(entries []config.RepoEntry) []config.RepoEntry {
	if len(entries) < 2 {
		return entries
	}
	type probe struct{ head, common string }
	probes := make([]probe, len(entries))
	members := make(map[string]int, len(entries))
	named := make(map[string]int, len(entries))
	for i, entry := range entries {
		named[config.ResolvePrefix(entry)]++
		head, common := gitstate.CheckoutHEADRef(entry.Path)
		if common == "" && gitstate.IsBareGitDir(entry.Path) {
			// A configured bare repository is tracked as the worktree of its
			// HEAD branch.
			head, common = gitstate.DefaultBranchRef(entry.Path), entry.Path
		}
		if common == "" {
			continue
		}
		// A linked worktree's marker names the common directory with its
		// symlinks resolved; the main checkout's path may not be.
		if resolved, err := filepath.EvalSymlinks(common); err == nil {
			common = resolved
		}
		probes[i] = probe{head: head, common: filepath.Clean(common)}
		members[probes[i].common]++
	}
	defaults := make(map[string]string)
	preferred := make([]bool, len(entries))
	reorder := false
	for i, p := range probes {
		if p.head == "" || members[p.common] < 2 || named[config.ResolvePrefix(entries[i])] > 1 {
			continue
		}
		defaultRef, known := defaults[p.common]
		if !known {
			defaultRef = gitstate.DefaultBranchRef(p.common)
			defaults[p.common] = defaultRef
		}
		if defaultRef != "" && p.head == defaultRef {
			preferred[i], reorder = true, true
		}
	}
	if !reorder {
		return entries
	}
	out := make([]config.RepoEntry, 0, len(entries))
	for i := range entries {
		if preferred[i] {
			out = append(out, entries[i])
		}
	}
	for i := range entries {
		if !preferred[i] {
			out = append(out, entries[i])
		}
	}
	return out
}

// describePrimaryBranch fills the overview's default-branch fields: the
// family's default branch, the branch the primary corpus's own checkout is
// on, and whether the two differ. They stay empty when the family has no
// primary or its default branch is not known.
//
// The overview otherwise reports only what the catalog holds; the default
// branch is the one exception, read from two small ref files in the common
// directory (no git process, no working copy is touched).
func (l *CheckoutLifecycle) describePrimaryBranch(
	ctx context.Context, family store_sqlite.RepositoryFamily, primaryOwner string, out *FamilyOverview,
) error {
	if out.PrimaryGraphID == "" || primaryOwner == "" {
		return nil
	}
	defaultRef := gitstate.DefaultBranchRef(family.CommonDirIdentity)
	if defaultRef == "" {
		return nil
	}
	owner, found, err := l.catalog.GetCheckout(ctx, primaryOwner)
	if err != nil || !found {
		return err
	}
	out.DefaultBranch = gitstate.ShortBranchName(defaultRef)
	out.PrimaryBranch = gitstate.ShortBranchName(owner.HeadRef)
	out.PrimaryOffDefaultBranch = owner.HeadRef != defaultRef
	return nil
}
