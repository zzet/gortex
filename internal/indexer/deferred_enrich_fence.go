package indexer

import "github.com/zzet/gortex/internal/semantic"

func (idx *Indexer) deferredEnrichFence() *semantic.ApplyFence {
	idx.enrichFenceMu.Lock()
	defer idx.enrichFenceMu.Unlock()
	if idx.enrichFence == nil {
		idx.enrichFence = semantic.NewApplyFence()
	}
	return idx.enrichFence
}

// withdrawDeferredEnrichment stops this indexer's deferred semantic enrichment
// from writing before its repository is purged. That enrichment runs outside
// the repository lane, so draining the lane does not wait for it. Withdrawing
// cancels its compute and waits only for a write of this repository already
// in flight, never for the compute; every later write of the pass is refused,
// and a pass that has not started yet does not run.
func (idx *Indexer) withdrawDeferredEnrichment() {
	if idx == nil {
		return
	}
	idx.deferredEnrichFence().Withdraw()
}

// reopenDeferredEnrichment undoes a withdrawal whose teardown did not commit,
// so the repository, still tracked, enriches again. The withdrawn pass stays
// cancelled; it left its pending marker set, so a later pass redoes its work.
func (idx *Indexer) reopenDeferredEnrichment() {
	if idx == nil {
		return
	}
	idx.enrichFenceMu.Lock()
	defer idx.enrichFenceMu.Unlock()
	if idx.enrichFence != nil && idx.enrichFence.Withdrawn() {
		idx.enrichFence = semantic.NewApplyFence()
	}
}
