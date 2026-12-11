package indexer

import (
	"sort"
	"sync/atomic"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// A re-stamp (the full re-index that gives a repository's nodes the
// workspace and project names its current grant says) is tracked in memory by
// slugReconciler, which only the daemon can see. The durable
// graph.RepoWorkRestamp record mirrors it into the store, so a reader with no
// daemon connection (`gortex repos`) can tell a repository being re-stamped,
// or whose re-stamp gave up, from a fresh one:
//
//   - reconcileSlugAssignments begins the record, phase running, before it
//     re-indexes a repository, and ends it when that re-index succeeds;
//   - scheduleSlugReconcile sets phase failed on the records still held when
//     its retries run out, and a later pass sets them back to running;
//   - staleSlugRepos ends a record left by an earlier process (killed during a
//     re-stamp, or stopped after one failed) once it finds the stored names
//     already match the grant.
//
// The record is a status signal only: a store that refuses the write is
// logged and the re-stamp goes on.

// restampReindexHook, when set, replaces the re-index a re-stamp runs. Test
// seam; production leaves it unset.
var restampReindexHook atomic.Pointer[func(prefix string) error]

// restampReindex runs the full re-index that re-stamps one repository.
func (mi *MultiIndexer) restampReindex(prefix string) error {
	if hook := restampReindexHook.Load(); hook != nil {
		return (*hook)(prefix)
	}
	_, err := mi.IndexRepo(prefix)
	return err
}

// restampWorkStore returns the store's work-outstanding capability, or nil.
func (mi *MultiIndexer) restampWorkStore() graph.RepoWorkStore {
	if mi == nil || mi.graph == nil {
		return nil
	}
	ws, _ := mi.graph.(graph.RepoWorkStore)
	return ws
}

// beginRestampWork records that prefix is being re-stamped. A record already
// held keeps its start time; a failed one goes back to running.
func (mi *MultiIndexer) beginRestampWork(prefix string) {
	ws := mi.restampWorkStore()
	if ws == nil || prefix == "" {
		return
	}
	if err := ws.BeginRepoWork(graph.RepoWork{
		RepoPrefix: prefix,
		Kind:       graph.RepoWorkRestamp,
		Phase:      graph.RestampPhaseRunning,
	}); err != nil && mi.logger != nil {
		mi.logger.Warn("recording a re-stamp start failed", zap.String("repo", prefix), zap.Error(err))
	}
}

// endRestampWork removes prefix's re-stamp record, if it holds one.
func (mi *MultiIndexer) endRestampWork(prefix string) {
	ws := mi.restampWorkStore()
	if ws == nil || prefix == "" {
		return
	}
	if _, ok := graph.FindRepoWork(ws.RepoWork(prefix), graph.RepoWorkRestamp); !ok {
		return
	}
	if err := ws.EndRepoWork(prefix, graph.RepoWorkRestamp); err != nil && mi.logger != nil {
		mi.logger.Warn("clearing a re-stamp record failed", zap.String("repo", prefix), zap.Error(err))
	}
}

// failRestampWork marks the re-stamp record of every repository still pending
// as failed: the retries ran out and nothing is running. It never creates a
// record, so a repository untracked in the meantime (whose records went with
// it) gets none back.
func (mi *MultiIndexer) failRestampWork() {
	ws := mi.restampWorkStore()
	if ws == nil {
		return
	}
	for _, prefix := range mi.slugRec.pendingPrefixes() {
		row, ok := graph.FindRepoWork(ws.RepoWork(prefix), graph.RepoWorkRestamp)
		if !ok || row.RestampFailed() {
			continue
		}
		row.Phase = graph.RestampPhaseFailed
		if err := ws.BeginRepoWork(row); err != nil && mi.logger != nil {
			mi.logger.Warn("recording a failed re-stamp failed", zap.String("repo", prefix), zap.Error(err))
		}
	}
}

// pendingPrefixes returns the repositories whose re-stamp has not succeeded,
// sorted.
func (r *slugReconciler) pendingPrefixes() []string {
	r.mu.Lock()
	out := make([]string, 0, len(r.pending))
	for prefix, pending := range r.pending {
		if pending {
			out = append(out, prefix)
		}
	}
	r.mu.Unlock()
	sort.Strings(out)
	return out
}
