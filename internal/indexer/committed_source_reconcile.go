package indexer

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/pathguard"
)

// AdmitsSourcePath reports whether absPath lies in this Indexer's tracked
// tree: inside its root, not excluded by the layered or per-folder ignore
// rules, not reached through a link that leaves the root, and not inside a
// nested checkout of the same Git family. These are the containment checks
// the watcher makes before it issues a mutation ticket, without needing a
// started watcher, so an edit that gets no ticket can tell an unwatched but
// tracked path from one this repository never indexes. The language check is
// left out on purpose: files outside the parsed languages can still carry
// graph nodes, and their reconcile stays bounded.
func (idx *Indexer) AdmitsSourcePath(absPath string) bool {
	if idx == nil {
		return false
	}
	root := idx.RootPath()
	if root == "" || absPath == "" {
		return false
	}
	rel, err := filepath.Rel(root, absPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	if idx.shouldExclude(absPath, root, false) {
		return false
	}
	if !pathguard.RealPathEscapes(absPath, root) {
		return true
	}
	// A committed deletion leaves no leaf to resolve. Its parent must still
	// belong to this tree; an existing but broken link is not a deletion.
	_, err = os.Lstat(absPath)
	return errors.Is(err, os.ErrNotExist) && !pathguard.RealPathEscapes(filepath.Dir(absPath), root)
}

// CommittedFileReconcileResult reports one accepted source edit. Its identity
// is independent of watcher generations and is never the batch IndexResult.
type CommittedFileReconcileResult struct {
	Reindexed  bool
	Superseded bool
	Err        error
}

type repositorySourceEditWaiter struct {
	owner   *Indexer
	path    string
	blobSHA string
	done    chan CommittedFileReconcileResult
}

// EnqueueCommittedFileReconcile admits a committed file to the existing
// reconciliation of its exact tracked owner. The returned channel always
// delivers one result for accepted work, even if the request context ends.
func (mi *MultiIndexer) EnqueueCommittedFileReconcile(ctx context.Context, prefix string, owner *Indexer, absPath, blobSHA string) (<-chan CommittedFileReconcileResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if owner == nil || !filepath.IsAbs(absPath) || len(blobSHA) != 40 {
		return nil, errors.New("committed file reconcile requires an exact owner, absolute path and Git blob SHA")
	}
	if _, err := hex.DecodeString(blobSHA); err != nil {
		return nil, err
	}
	mi.mu.RLock()
	meta := mi.repos[prefix]
	current := mi.indexers[prefix] == owner
	mi.mu.RUnlock()
	if meta == nil || !current {
		return nil, errRepositoryMutationCoordinatorClosed
	}
	root := meta.RootPath
	path, err := canonicalRepositoryMutationPath(root, absPath)
	if err != nil {
		return nil, err
	}
	if err := validateRepositoryMutationRegularFile(root, path); err != nil {
		return nil, err
	}
	if owner.inFamilyCheckout(absPath, root, false) || !owner.admitScopedWalkFile(root, absPath) {
		return nil, errors.New("committed file reconcile path is excluded or unsupported")
	}
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	lane := owner.attachedRepositoryMutationCoordinator()
	meta = mi.repos[prefix]
	if lane == nil || meta == nil || mi.indexers[prefix] != owner || meta.RootPath != root ||
		mi.bestRepoPrefixForPathLocked(absPath) != prefix {
		return nil, errRepositoryMutationCoordinatorClosed
	}
	edit := &repositorySourceEditWaiter{owner: owner, path: path, blobSHA: blobSHA, done: make(chan CommittedFileReconcileResult, 1)}
	if err := lane.enqueueReconcile(ctx, []string{path}, &repositoryMutationWaiter{sourceEdit: edit}); err != nil {
		return nil, err
	}
	return edit.done, nil
}

type repositorySourceEditBatch struct {
	reads  *repositorySourceEditReads
	latest map[string]*repositorySourceEditWaiter
}

func captureRepositorySourceEditBatch(waiters []*repositoryMutationWaiter) repositorySourceEditBatch {
	var batch repositorySourceEditBatch
	for _, waiter := range waiters {
		edit := waiter.sourceEdit
		if edit == nil {
			continue
		}
		if batch.reads == nil {
			batch.reads = &repositorySourceEditReads{owner: edit.owner, files: make(map[string]repositorySourceEditRead)}
			batch.latest = make(map[string]*repositorySourceEditWaiter)
		}
		if batch.reads.owner != edit.owner {
			return repositorySourceEditBatch{} // A mixed-owner drain cannot prove either owner.
		}
		if _, tracked := batch.latest[edit.path]; !tracked && len(batch.latest) == repositoryMutationPathCap {
			continue
		}
		batch.latest[edit.path] = edit
		batch.reads.files[edit.path] = repositorySourceEditRead{}
	}
	return batch
}

func (b repositorySourceEditBatch) result(edit *repositorySourceEditWaiter, outcome repositoryMutationOutcome) CommittedFileReconcileResult {
	if outcome.err != nil {
		return CommittedFileReconcileResult{Err: outcome.err}
	}
	if outcome.result == nil {
		return CommittedFileReconcileResult{}
	}
	if err := outcome.result.resolutionErr; err != nil {
		return CommittedFileReconcileResult{Err: err}
	}
	current := b.latest[edit.path]
	if current == nil || outcome.result.FullRetrack {
		return CommittedFileReconcileResult{}
	}
	if current != edit {
		return CommittedFileReconcileResult{Superseded: true}
	}
	if b.reads.tailErr != nil {
		return CommittedFileReconcileResult{Err: b.reads.tailErr}
	}
	proof := b.reads.files[edit.path]
	if proof.appliedBlob == "" {
		return CommittedFileReconcileResult{}
	}
	if proof.appliedBlob != edit.blobSHA {
		return CommittedFileReconcileResult{Superseded: true}
	}
	return CommittedFileReconcileResult{Reindexed: true}
}
