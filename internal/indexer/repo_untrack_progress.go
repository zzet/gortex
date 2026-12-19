package indexer

import (
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/pathkey"
)

// repoUntrackProgress starts with the registered node and edge estimates.
// Committed chunk counts keep it current without counting the corpus again.
type repoUntrackProgress struct {
	phase atomic.Pointer[string]
	rows  atomic.Int64
}

func (p *repoUntrackProgress) setPhase(phase string) {
	p.phase.Store(&phase)
}

func (p *repoUntrackProgress) chunk(phase string, deleted int) {
	p.setPhase(phase)
	p.rows.Add(-int64(deleted))
}

func (p *repoUntrackProgress) payloadPurged() {
	p.rows.Store(0)
}

// UntrackProgress reports the phase and estimated payload rows remaining for
// a durably withdrawn repository.
func (r RepoLoad) UntrackProgress() (phase string, rows int, ok bool) {
	p := r.untrack
	if r.State != RepoLoadUntracking || p == nil {
		return "", 0, false
	}
	return *p.phase.Load(), int(max(0, p.rows.Load())), true
}

func (mi *MultiIndexer) beginRepoUntrackProgress(meta *RepoMetadata) *repoUntrackProgress {
	progress := &repoUntrackProgress{}
	progress.setPhase("draining")
	progress.rows.Store(int64(meta.NodeCount) + int64(meta.EdgeCount))
	mi.repoLoads.update(func(records []RepoLoad) ([]RepoLoad, bool) {
		i, ok := findRepoLoadRecord(records, meta.RootPath)
		record := RepoLoad{Root: meta.RootPath, Prefix: meta.RepoPrefix, key: pathkey.IdentityKey(meta.RootPath)}
		if ok {
			record = records[i]
		}
		record.State, record.Since, record.untrack = RepoLoadUntracking, time.Now(), progress
		if !ok {
			return append(records, record), true
		}
		records[i] = record
		return records, true
	})
	return progress
}

func (mi *MultiIndexer) forgetRepoUntrackProgress(root string, progress *repoUntrackProgress) {
	mi.repoLoads.update(func(records []RepoLoad) ([]RepoLoad, bool) {
		i, ok := findRepoLoadRecord(records, root)
		if !ok || records[i].untrack != progress {
			return records, false
		}
		return slices.Delete(records, i, i+1), true
	})
}

// RepoUntracks returns the current withdrawals without probing the registry
// or scanning the graph. The records share their live progress cells.
func (mi *MultiIndexer) RepoUntracks() []RepoLoad {
	if mi == nil {
		return nil
	}
	return slices.Clone(mi.repoLoads.load().untracking)
}

// withdrawnUntrackFor accepts only the captured prefix or exact root.
// A contained path cannot select an already-withdrawn repository.
func (mi *MultiIndexer) withdrawnUntrackFor(target string) *repositoryUntrackState {
	mi.mu.RLock()
	if state := mi.pendingRepositoryUntracks[target]; state != nil && state.withdrawal != nil {
		mi.mu.RUnlock()
		return state
	}
	var candidates []*repositoryUntrackState
	if filepath.IsAbs(target) {
		for _, state := range mi.pendingRepositoryUntracks {
			if state.withdrawal != nil {
				candidates = append(candidates, state)
			}
		}
	}
	mi.mu.RUnlock()

	// Case-folded path comparisons can consult the filesystem. The retry
	// validates the returned continuation again against the current owner.
	for _, state := range candidates {
		if pathkey.SamePathIdentity(target, state.metadata.RootPath) {
			return state
		}
	}
	return nil
}
