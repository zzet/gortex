package indexer

import (
	"context"
	"fmt"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
)

// PrepareStartupOrphanWaiter replays a Seed registration skipped on restart.
// A nonnil release also protects the ensuing cold index admission against
// another equivalent-prefix startup purge.
func (l *CheckoutLifecycle) PrepareStartupOrphanWaiter(ctx context.Context, entry config.RepoEntry) (func(), error) {
	if l == nil || l.cfgMgr == nil {
		return nil, nil
	}
	key := absRepoRoot(entry.Path)
	expected, waiting := l.startupOrphanWaiters.Load(key)
	if !waiting {
		return nil, nil
	}
	prefix := EffectiveRepoPrefix(l.cfgMgr, entry)
	if prefix != expected.(string) {
		return nil, fmt.Errorf("startup orphan waiter: %w", errPrefixOwnerChanged)
	}
	release, err := l.mi.reserveStartupPrefix(prefix, false)
	if err != nil {
		return nil, err
	}
	transferred := false
	defer func() {
		if !transferred {
			release()
		}
	}()
	if l.mi.startupOrphanPending(prefix) || l.RepositoryAdmissionClosed(prefix) {
		return nil, ErrStartupOrphanPending
	}
	// Neither the startup snapshot nor the old corpus authorizes catalog
	// registration. Resolve current config and owner inside the exact lane.
	err = l.mi.repositoryMutationCoordinator(prefix).runExclusive(ctx, func() error {
		if current, pending := l.startupOrphanWaiters.Load(key); !pending || current != expected {
			return nil
		}
		root := pathkey.CanonicalPath(entry.Path)
		for _, fresh := range l.mi.ResolveConfiguredRepos(ctx, l.cfgMgr.Global().ReposSnapshot()) {
			if fresh.Name != prefix || !pathkey.SamePathIdentity(pathkey.CanonicalPath(fresh.Path), root) {
				continue
			}
			ownership, err := l.mi.observePrefixOwnership(ctx, prefix, root)
			if err != nil {
				return err
			}
			if ownership.registeredPrefix != "" && ownership.registeredPrefix != prefix {
				return errPrefixOwnerChanged
			}
			if err := l.repairLegacyConfiguredBinding(ctx, fresh); err != nil {
				return err
			}
			if _, err := l.recordCheckout(ctx, prefix, root, store_sqlite.IntentSourceConfig, true); err != nil {
				return err
			}
			l.startupOrphanWaiters.CompareAndDelete(key, expected)
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return errPrefixOwnerChanged
	})
	if err != nil {
		return nil, fmt.Errorf("startup orphan waiter: %w", err)
	}
	transferred = true
	return release, nil
}
