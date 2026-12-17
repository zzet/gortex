package graph

import (
	"fmt"
	"sort"
	"strings"
)

// RepoWorkKind names one kind of durable "work outstanding" record a store
// keeps per repository. A record says the repository's graph is not yet what
// its freshness row (RepoIndexState) claims, so a restart must not trust the
// census alone. Later kinds of outstanding work reuse the same table.
type RepoWorkKind string

const (
	// RepoWorkRetrack: a whole-repository replacement of generation zero
	// started and has not published. Written before the first destructive
	// write; removed in the transaction that writes the freshness row.
	RepoWorkRetrack RepoWorkKind = "retrack_in_progress"
	// RepoWorkDeferredPasses: the replacement published, but passes a batch
	// (warmup) index defers have not run yet. Passes lists them; each is
	// removed when it completes and the record goes with the last one.
	RepoWorkDeferredPasses RepoWorkKind = "deferred_passes_pending"
	// RepoWorkGlobalPasses: the workspace-wide passes owe a run. It is the
	// one record keyed by the empty repository prefix; Passes lists the
	// repository prefixes whose changes they still have to cover.
	RepoWorkGlobalPasses RepoWorkKind = "global_passes_pending"
	// RepoWorkRestamp: the repository's workspace or project changed and the
	// full re-index that re-stamps its nodes with the new names has not
	// succeeded yet. Written when the re-stamp starts, ended when it
	// succeeds or when a later check finds the stored names already match.
	// Phase tells a re-stamp that is queued or running from one whose
	// retries ran out (RestampPhaseFailed).
	RepoWorkRestamp RepoWorkKind = "restamp_pending"
)

// Phases of a RepoWorkRestamp record.
const (
	// RestampPhaseRunning: the re-stamp is queued, running or between
	// retries.
	RestampPhaseRunning = "running"
	// RestampPhaseFailed: every retry failed and nothing is running. A
	// daemon reload or restart starts the re-stamp again.
	RestampPhaseFailed = "failed"
)

// Phases of a RepoWorkRetrack record. They decide how a restart recovers.
const (
	// RetrackPhaseReplace: an existing repository was being replaced. Its
	// rows may be partly evicted, so only a full re-track recovers it.
	RetrackPhaseReplace = "replace"
	// RetrackPhaseFirstIndex: a first index was writing a repository the
	// store had never published. A direct-to-disk first index records file
	// mtimes as it goes, so a restart resumes it rather than starting over.
	RetrackPhaseFirstIndex = "first_index"
)

// GlobalPassesPhaseWorkspace marks a RepoWorkGlobalPasses record whose
// passes must cover the whole workspace: the warmup that wrote it could not
// name the changed repositories. Its Passes is then empty.
const GlobalPassesPhaseWorkspace = "workspace"

// Passes a RepoWorkDeferredPasses record can name.
const (
	DeferredPassResolve   = "resolve"
	DeferredPassContracts = "contracts"
	DeferredPassEnrich    = "enrich"
)

// RepoWorkRecoveryLimit bounds automatic recovery from one record: after this
// many recoveries that were started and neither finished nor cancelled, the
// daemon stops recovering the repository on its own and reports it instead.
const RepoWorkRecoveryLimit = 3

// RepoWork is one durable work-outstanding record of generation zero.
type RepoWork struct {
	RepoPrefix string
	Kind       RepoWorkKind
	// Phase is set for RepoWorkRetrack records.
	Phase string
	// Passes is sorted and free of duplicates.
	Passes    []string
	StartedAt int64 // unix seconds
	// Attempts counts automatic recoveries started from this record that
	// neither published nor stopped on a cancellation.
	Attempts int
}

// HasPass reports whether the record still owes pass.
func (w RepoWork) HasPass(pass string) bool {
	for _, p := range w.Passes {
		if p == pass {
			return true
		}
	}
	return false
}

// RecoveryExhausted reports whether automatic recovery from this record has
// stopped. A re-stamp record is not bounded by recovery attempts: its
// failure is RestampFailed.
func (w RepoWork) RecoveryExhausted() bool {
	return w.Kind != RepoWorkRestamp && w.Attempts >= RepoWorkRecoveryLimit
}

// RestampFailed reports whether the record is a re-stamp whose retries ran
// out.
func (w RepoWork) RestampFailed() bool {
	return w.Kind == RepoWorkRestamp && w.Phase == RestampPhaseFailed
}

// Summary is the one-line status text for the record, as daemon status,
// index_health and `gortex repos` show it.
func (w RepoWork) Summary() string {
	if w.RecoveryExhausted() {
		if w.Kind == RepoWorkGlobalPasses {
			return fmt.Sprintf("workspace passes stopped after %d unfinished attempts; the next startup that changes a repository runs them for the repositories it changed", w.Attempts)
		}
		return fmt.Sprintf("automatic recovery stopped after %d unfinished attempts; queries may be incomplete until index_repository runs", w.Attempts)
	}
	switch w.Kind {
	case RepoWorkRetrack:
		if w.Phase == RetrackPhaseFirstIndex {
			return "recovering: interrupted first index"
		}
		return "recovering: interrupted re-track"
	case RepoWorkDeferredPasses:
		return "deferred passes pending: [" + strings.Join(w.Passes, ", ") + "]"
	case RepoWorkRestamp:
		if w.RestampFailed() {
			return "re-stamp after a workspace or project change failed; fix the cause in the daemon log, then run gortex daemon reload or restart the daemon"
		}
		return "re-stamping after a workspace or project change"
	case RepoWorkGlobalPasses:
		if w.Phase == GlobalPassesPhaseWorkspace || len(w.Passes) == 0 {
			return "workspace passes pending for the whole workspace"
		}
		if len(w.Passes) == 1 {
			return "workspace passes pending for 1 repository"
		}
		return fmt.Sprintf("workspace passes pending for %d repositories", len(w.Passes))
	}
	return "work outstanding: " + string(w.Kind)
}

// FindRepoWork returns the record of kind among rows.
func FindRepoWork(rows []RepoWork, kind RepoWorkKind) (RepoWork, bool) {
	for _, w := range rows {
		if w.Kind == kind {
			return w, true
		}
	}
	return RepoWork{}, false
}

// NormalizeRepoWorkPasses returns passes sorted, without duplicates or empty
// names, as a fresh slice. A nil result means no pass.
func NormalizeRepoWorkPasses(passes []string) []string {
	if len(passes) == 0 {
		return nil
	}
	out := make([]string, 0, len(passes))
	seen := make(map[string]struct{}, len(passes))
	for _, p := range passes {
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

// RepoWorkStore is the optional capability of a durable store that keeps
// work-outstanding records for generation zero. Backends without durable
// state do not implement it; callers type-assert and skip, as they do for
// RepoIndexStateWriter.
//
// Reads come from an in-memory mirror the store keeps in step with every
// write, purge and rekey, so a status path never queries SQL for them.
type RepoWorkStore interface {
	// BeginRepoWork upserts the record of work.Kind for work.RepoPrefix. An
	// existing record keeps its StartedAt and Attempts; Phase and Passes are
	// replaced. A zero StartedAt means now.
	BeginRepoWork(work RepoWork) error
	// RepoWork returns the records held for one repository.
	RepoWork(repoPrefix string) []RepoWork
	// AllRepoWork returns every record, ordered by prefix and kind.
	AllRepoWork() []RepoWork
	// ClearRepoWorkPasses removes passes from the record of kind and deletes
	// the record when none remains. A missing record is not an error.
	ClearRepoWorkPasses(repoPrefix string, kind RepoWorkKind, passes ...string) error
	// EndRepoWork deletes the record of kind. A missing record is not an
	// error.
	EndRepoWork(repoPrefix string, kind RepoWorkKind) error
	// SetRepoWorkAttempts records the recovery count of an existing record.
	// It never creates one.
	SetRepoWorkAttempts(repoPrefix string, kind RepoWorkKind, attempts int) error
	// ResetRepoWorkAttempts zeroes the recovery count of every record of one
	// repository; an explicit index request calls it as it starts.
	ResetRepoWorkAttempts(repoPrefix string) error
	// PublishRepoIndexState writes the freshness row and, in the same
	// transaction, ends the repository's re-track record and replaces its
	// deferred-passes record with deferredPasses. It never creates a
	// re-track record, and records deferred passes only when the re-track
	// record it ends still existed, so a repository untracked while it was
	// being indexed gets no record back.
	PublishRepoIndexState(state RepoIndexState, deferredPasses []string) error
}
