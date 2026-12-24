package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/pathkey"
)

func physicalBatchLease(ctx context.Context) (*indexer.CheckoutMutation, indexer.CheckoutBatchProof, bool) {
	if m := checkoutMutationFromContext(ctx); m != nil {
		if lease, ok := m.mutation.(*indexer.CheckoutMutation); ok {
			proof, ok := lease.PhysicalBatchAuthority()
			return lease, proof, ok
		}
	}
	return nil, indexer.CheckoutBatchProof{}, false
}

// A recovery lease carries no request view. Bind it only to the journal
// frontier, never to the tracked-root set, and revoke even derived contexts.
type physicalBatchScopeKey struct{}
type physicalBatchScope struct {
	journal  *physicalBatchJournal
	files    []batchTransactionFile
	recovery bool
	released atomic.Bool
}

func bindPhysicalBatch(ctx context.Context, p *physicalBatchJournal, files []batchTransactionFile, recovery bool) (context.Context, func()) {
	scope := &physicalBatchScope{journal: p, files: files, recovery: recovery}
	return context.WithValue(ctx, physicalBatchScopeKey{}, scope), func() { scope.released.Store(true) }
}

func (b *physicalBatchScope) member(path string) (int, bool) {
	i := sort.Search(len(b.files), func(i int) bool { return b.files[i].Path >= path })
	return i, i < len(b.files) && b.files[i].Path == path && !b.released.Load()
}

func (b *physicalBatchScope) guardRecoveryPath(ctx context.Context, path string, remove bool) error {
	_, member := b.member(path)
	if remove || !member || !mutationPathAdmitted(ctx, pathkey.MutationKey(path)) {
		return fmt.Errorf("%w: not a held physical recovery target", errMutationNotApplied)
	}
	lease, proof, ok := physicalBatchLease(ctx)
	if !ok || !lease.PhysicalBatchRecovery() || proof != b.journal.Proof {
		return fmt.Errorf("%w: missing checkout recovery authority", errMutationNotApplied)
	}
	if err := guardCheckoutMutationPath(ctx, path); err != nil {
		return err
	}
	resolved, err := pathguard.EvalLinks(path)
	if err != nil {
		return err
	}
	if !pathContainedIn(path, proof.Root) || !pathContainedIn(resolved, proof.Root) {
		return fmt.Errorf("%w: outside recovered checkout", errPathEscape)
	}
	return nil
}

func (p *physicalBatchJournal) validateLease(ctx context.Context) error {
	lease, proof, ok := physicalBatchLease(ctx)
	if !ok || proof != p.Proof {
		return fmt.Errorf("%w: physical batch lease mismatch", indexer.ErrPhysicalBatchConflict)
	}
	return lease.ValidatePhysicalBatch(ctx)
}

func physicalConflict(err error) error {
	return fmt.Errorf("%w: %w", indexer.ErrPhysicalBatchConflict, err)
}

// Authorize the complete read set together, before opening any member. A
// fresh walk belongs to each proof, including both sides of Prepare and the
// durable authorization. The subsequent rooted snapshots still prove every
// named parent, leaf, identity and hash. Writers always walk independently.
func (s *Server) guardPhysicalBatchReadSet(ctx context.Context, files []batchTransactionFile) error {
	var walk gitMetadataWalk
	for _, f := range files {
		if err := s.guardPhysicalBatchPath(ctx, f.Path, &walk); err != nil {
			return physicalConflict(err)
		}
	}
	return nil
}

// The IO helper verifies identities on opened handles. Also check the named
// entry here, before any read or stage, and never redirect the checked name
// through a newly introduced parent link.
func (s *Server) guardPhysicalBatchPath(ctx context.Context, path string, walk *gitMetadataWalk) error {
	dir := filepath.Dir(path)
	key, resolved := pathkey.MutationKeyAndRoot(path, dir)
	if !mutationPathAdmitted(ctx, key) {
		return errors.New("physical batch path is not locked")
	}
	if err := s.guardPhysicalBatchLocation(ctx, path, dir, resolved, walk); err != nil {
		return err
	}
	parent, err := pathguard.EvalLinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	if !pathkey.EqualPaths(parent, filepath.Dir(path)) {
		return fmt.Errorf("physical batch parent redirected: %s", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || pathguard.IsLink(path, info) {
		return fmt.Errorf("physical batch requires a regular non-link file: %s", path)
	}
	return nil
}

// The lock key just resolved the parent. For a plain existing leaf with that
// exact spelling the entry, resolved and lenient paths coincide. This proof
// lasts for one check only: re-read configuration every time and still
// recheck the named parent and leaf after the policy checks. Junctions, aliases
// and recovery retain the general confinement path.
func (s *Server) guardPhysicalBatchLocation(ctx context.Context, path, dir, resolved string, walk *gitMetadataWalk) error {
	state := checkoutMutationFromContext(ctx)
	scope, _ := ctx.Value(physicalBatchScopeKey{}).(*physicalBatchScope)
	if resolved == dir && filepath.IsAbs(path) && path == filepath.Clean(path) &&
		state != nil && state.mutation != nil && filepath.IsAbs(state.root) && (scope == nil || !scope.recovery) {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			if err := guardCheckoutMutationResolvedPath(state.root, path, path); err != nil {
				return err
			}
			// A bound view contributes its root unconditionally to guardRepoRootSet.
			if requestViewPathRoot(ctx).root != resolved {
				roots, known := s.guardRepoRootsForWalk(ctx, walk)
				if err := refuseUnrootedNetworkPath(roots, known, path); err != nil {
					return err
				}
				if err := s.guardResolvedPathWithinRoots(ctx, roots, known, path, path); err != nil {
					return err
				}
			}
			if IsOperatorRole(ctx) {
				return nil
			}
			return guardResolvedWriteTarget(ctx, path, writeGuardPath{clean: path, resolved: path, lenient: path, entry: path, walk: walk})
		}
	}
	if err := guardCheckoutMutationPath(ctx, path); err != nil {
		return err
	}
	if err := s.guardMutationWithinRepo(ctx, path, false); err != nil {
		return err
	}
	return guardGitMetadataMutationWalk(ctx, path, walk)
}

// A legal state is F* O* or, after durable rollback intent, F* R* O* with
// F+R exactly Installed. Each identity is unique in the validated envelope,
// so matching the whole sequence also excludes newly aliased targets. A power
// loss can persist different directories out of order. Such a non-prefix is
// a conflict with backups retained, never permission to guess a rollback set.
func (s *Server) physicalPrefix(ctx context.Context, p *physicalBatchJournal, files []batchTransactionFile) (int, error) {
	if err := p.validateLease(ctx); err != nil {
		return 0, err
	}
	if err := s.guardPhysicalBatchReadSet(ctx, files); err != nil {
		return 0, err
	}
	var dirs physicalBatchDirCache
	defer dirs.close()
	prefix := 0
	for i, f := range files {
		e := p.Entries[i]
		dir, err := dirs.open(f.Path, e.Original.Parent)
		if err != nil {
			return 0, physicalConflict(err)
		}
		snap, err := dir.snapshot(filepath.Base(f.Path), physicalBatchInspect)
		if err != nil {
			return 0, physicalConflict(err)
		}
		if err := dir.checkParent(e.Original.Parent); err != nil {
			return 0, physicalConflict(err)
		}
		id := physicalBatchID{File: snap.id, Parent: dir.identity}
		hash, mode := snap.hash, snap.info.Mode().Perm()
		if id.Parent != e.Original.Parent || mode != f.Mode {
			return 0, physicalConflict(fmt.Errorf("physical batch parent or mode changed: %s", f.RelativePath))
		}
		switch {
		case p.Phase != physicalPrepared && i == prefix && (p.Phase != physicalRollingBack || i < p.Installed) && id.File == e.Forward.Identity && hash == f.AfterSHA256:
			prefix++
		case i < p.Installed && id.File == e.Restore.Identity && hash == f.BeforeSHA256:
		case i >= p.Installed && id.File == e.Original.File && hash == f.BeforeSHA256:
		default:
			return 0, physicalConflict(fmt.Errorf("unknown physical batch entry or impossible replacement order: %s", f.RelativePath))
		}
	}
	return prefix, nil
}

func (s *Server) requirePhysicalPrefix(ctx context.Context, p *physicalBatchJournal, files []batchTransactionFile, want int) error {
	prefix, err := s.physicalPrefix(ctx, p, files)
	if err != nil {
		return err
	}
	if prefix != want {
		return physicalConflict(fmt.Errorf("physical batch replacement prefix changed: got %d, want %d", prefix, want))
	}
	return nil
}

// The full cryptographic check belongs to each durability boundary. A retry
// rechecks both names being renamed and compares fresh alias observations,
// without rehashing every unrelated file in the transaction.
func (s *Server) guardPhysicalAttempt(ctx context.Context, b *physicalBatchScope, i int, stage physicalBatchStage) error {
	if err := b.journal.validateLease(ctx); err != nil {
		return err
	}
	path := b.files[i].Path
	if err := s.guardPhysicalBatchPath(ctx, path, nil); err != nil {
		return physicalConflict(err)
	}
	target, err := os.Lstat(path)
	if err != nil {
		return physicalConflict(err)
	}
	source, err := os.Lstat(filepath.Join(filepath.Dir(path), stage.Name))
	if err != nil {
		return physicalConflict(err)
	}
	for j, f := range b.files {
		if j == i {
			continue
		}
		other, err := os.Lstat(f.Path)
		if err != nil {
			return physicalConflict(err)
		}
		if !other.Mode().IsRegular() || pathguard.IsLink(f.Path, other) || os.SameFile(target, other) || os.SameFile(source, other) {
			return physicalConflict(fmt.Errorf("physical batch alias or link: %s", f.RelativePath))
		}
	}
	return nil
}

func (s *Server) commitPhysicalBatchFile(ctx context.Context, b *physicalBatchScope, op sourceMutationOperation, path string, data []byte, mode os.FileMode) error {
	i, ok := b.member(path)
	if !ok || mode != b.files[i].Mode {
		return fmt.Errorf("%w: invalid physical batch member", errMutationNotApplied)
	}
	p, f := b.journal, b.files[i]
	e := p.Entries[i]
	before, after, stage, expected := f.BeforeSHA256, f.AfterSHA256, e.Forward, e.Original
	step := "before_replace"
	switch {
	case op.kind == batchForwardWrite && p.Phase == physicalAuthorized && !b.recovery:
	case op.kind == batchRestoreWrite && p.Phase == physicalRollingBack && i < p.Installed:
		before, after, stage, expected.File = f.AfterSHA256, f.BeforeSHA256, e.Restore, e.Forward.Identity
		step = "before_restore"
	default:
		return fmt.Errorf("%w: unauthorized physical batch replacement", errMutationNotApplied)
	}
	install := func(string, []byte, os.FileMode) error {
		return installPhysicalBatchFile(path, stage, expected, before, after, mode, func() error {
			s.physicalStep(step, path)
			return s.guardPhysicalAttempt(ctx, b, i, stage)
		})
	}
	if op.kind == batchRestoreWrite {
		return install(path, nil, mode)
	}
	return s.writeAcknowledgedBatchFile(ctx, s.observedBatchFileWriter(op.observation, install), path, data, mode)
}
