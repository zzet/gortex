package indexer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reconcile"
)

// WorktreeFolderRefusal returns the reason a discovered linked worktree may
// not be served from root, or "". The filesystem root, a drive root, the home
// directory and every folder above it are refused. A folder the user tracks is
// allowed by the rule for tracked folders: the allow_broad_root opt-in, or a
// git work tree that holds the home directory. Hidden folders under home are
// not refused, since coding agents keep their worktrees there.
func WorktreeFolderRefusal(cfg *config.ConfigManager, root string) string {
	reason := AgentUnsafeRootReason(root)
	if reason == "" || cfg == nil {
		return reason
	}
	entry := cfg.Global().FindRepoByPath(root)
	if entry != nil && (entry.AllowBroadRoot || UnsafeIndexRootReason(root) == "") {
		return ""
	}
	return reason
}

// verifiedWorktreeFolders remembers the folders verifyLinkedFolder accepted. A
// request asks several times, so an accepted folder is only looked at again
// while its .git file and its worktree entry are the same files as before.
var verifiedWorktreeFolders sync.Map // verifiedFolderKey -> [2]os.FileInfo

type verifiedFolderKey struct{ home, root, gitDir string }

func verifyLinkedFolder(cfg *config.ConfigManager, root, gitDir string) error {
	home, _ := os.UserHomeDir()
	key := verifiedFolderKey{home, root, gitDir}
	marker, markerErr := os.Lstat(filepath.Join(root, ".git"))
	entry, entryErr := os.Lstat(gitDir)
	sampled := markerErr == nil && entryErr == nil
	if known, ok := verifiedWorktreeFolders.Load(key); ok && sampled {
		if was := known.([2]os.FileInfo); unchangedFile(was[0], marker) && os.SameFile(was[1], entry) {
			return nil
		}
	}
	verifiedWorktreeFolders.Delete(key)
	if err := gitstate.VerifyWorktreeLink(root, gitDir); err != nil {
		return err
	}
	if reason := WorktreeFolderRefusal(cfg, root); reason != "" {
		return fmt.Errorf("%w: %s", reconcile.ErrRootRefused, reason)
	}
	// An opt-in can be withdrawn, so a folder that needs one is not kept. The
	// comparison of a sample with itself makes Windows read the file identity
	// now and not at the next comparison.
	if sampled && AgentUnsafeRootReason(root) == "" && os.SameFile(marker, marker) && os.SameFile(entry, entry) {
		verifiedWorktreeFolders.Store(key, [2]os.FileInfo{marker, entry})
	}
	return nil
}

func unchangedFile(was, now os.FileInfo) bool {
	return os.SameFile(was, now) && was.Mode() == now.Mode() && was.Size() == now.Size() && was.ModTime().Equal(now.ModTime())
}

// VerifyCheckoutFolder checks that a stored checkout may still be read, indexed
// and watched at its folder. The folder of an automatic linked worktree has to
// name the worktree entry the row describes and must not be too broad. The
// main checkout has no entry; its folder has to hold the repository. A
// dedicated linked worktree is a folder the user tracks and is not checked. A
// folder that does not exist has nothing to read and passes, so a drive that is
// away keeps its own handling.
func VerifyCheckoutFolder(cfg *config.ConfigManager, checkout store_sqlite.Checkout) error {
	var err error
	if checkout.EffectiveMode != store_sqlite.CheckoutModeDedicated {
		// Ahead of the missing folder: such a root can be missing for the file
		// system and still name a folder once it is cleaned.
		if err = gitstate.VerifyRootSpelling(checkout.RootPath); err != nil {
			return err
		}
	}
	switch {
	case checkout.AdminName == gitstate.MainAdminName:
		if checkout.GitDir != "" {
			err = gitstate.VerifyMainFolder(checkout.RootPath, checkout.GitDir)
		}
		if !errors.Is(err, gitstate.ErrWorktreeNotLinked) {
			return nil
		}
	case checkout.EffectiveMode == store_sqlite.CheckoutModeDedicated:
		return nil
	default:
		err = verifyLinkedFolder(cfg, checkout.RootPath, checkout.GitDir)
	}
	if err != nil && !errors.Is(err, reconcile.ErrRootRefused) && !dirExists(checkout.RootPath) {
		return nil
	}
	return err
}
