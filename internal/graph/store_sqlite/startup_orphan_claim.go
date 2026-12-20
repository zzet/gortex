package store_sqlite

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// StartupOrphanPending reads the same durable work mirror restored by Open.
func (s *Store) StartupOrphanPending(prefix string) bool {
	for _, work := range s.AllRepoWork() {
		if work.Kind == graph.RepoWorkStartupOrphan && strings.EqualFold(work.RepoPrefix, prefix) {
			return true
		}
	}
	return false
}

// ClaimStartupOrphan persists the startup fence. The caller must own prefix
// admission and confirm fresh config and owner absence before a new claim.
func (s *Store) ClaimStartupOrphan(ctx context.Context, prefix string) (err error) {
	if s.viewGen != baseViewGeneration || prefix == "" {
		return fmt.Errorf("store_sqlite: invalid startup orphan claim for %q", prefix)
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	if s.bulkWindowOpen.Load() {
		return fmt.Errorf("%w: bulk window active", ErrStartupOrphanDeferred)
	}
	if _, ok := s.repoWorkGet(prefix, graph.RepoWorkStartupOrphan); ok {
		return nil
	}
	if s.StartupOrphanPending(prefix) {
		return fmt.Errorf("%w: equivalent prefix already claimed", ErrStartupOrphanDeferred)
	}
	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return err
	}
	defer owner.finish(&err)
	if err := rejectBareOwnerPrefixRemoval(ctx, owner.tx, prefix); err != nil {
		return err
	}
	work := graph.RepoWork{RepoPrefix: prefix, Kind: graph.RepoWorkStartupOrphan, StartedAt: time.Now().Unix()}
	if _, err := owner.tx.ExecContext(ctx, `
INSERT INTO repo_work_outstanding (view_gen, repo_prefix, kind, started_at)
VALUES (?, ?, ?, ?)`, baseViewGeneration, prefix, string(work.Kind), work.StartedAt); err != nil {
		return err
	}
	if err := owner.commit(ctx); err != nil {
		return err
	}
	s.repoWorkPut(work)
	return nil
}
