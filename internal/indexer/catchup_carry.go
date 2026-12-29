package indexer

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/resolver"
)

// A saved file's body is applied and its relations are caught up under the
// repository lane. A steady stream of edits used to keep every hold for the
// whole tail, although a newer edit had already made most of it stale. A
// watcher hold may instead stop at a stage boundary and leave the rest of the
// tail here, on the Indexer, in one of two states:
//
//   - pending: the body is applied and its resolver has not started. The next
//     apply joins it, and the merged catch-up is the one a single larger batch
//     would have run: the first pre-edit evidence of each file wins. Another
//     resolve may have tried a caller meanwhile (another repository's save, a
//     forced re-resolve) and dropped its restub mark, which the evidence relies
//     on to retry it. A pending catch-up holds a complete receipt, so the name
//     pass still retries every reference to a name its bodies declared, and an
//     incomplete merged receipt resolves the whole repository.
//   - active: the catch-up has started and still owes later stages. It
//     finishes before the next body is applied, so its stages see the graph
//     they were planned for.
//
// A pending catch-up older than catchupForceAfter also starts before the next
// apply, so newer edits postpone it for a bounded time only. The read of its
// callers' imports (readCallerImports) postpones it too, with a limit of its own.
//
// While either exists, the files' tickets stay open and report their
// relations as pending, impact lookups that may cross the repository report
// theirs as pending too (reach.ParkRepoTopology), and the repository holds a
// durable owed-resolve record (work_outstanding.go), so a restart resolves it
// again. A full index finishes the work first, and closing the Indexer fails
// what is left, so no ticket outlives its Indexer. The works are
// guarded by the repository lane; mu guards the pointers, the landings and
// the landed bodies, which a watcher also reads without the lane.
const (
	// catchupHoldBudget is how long a watcher hold may run before the next
	// stage boundary releases the lane.
	catchupHoldBudget = 500 * time.Millisecond
	// catchupForceAfter bounds how long after a save newer edits may postpone
	// its apply and its catch-up. Its remaining stages then land over the next few holds,
	// about five seconds after the save.
	catchupForceAfter = 3 * time.Second
)

var (
	// errCatchupYielded reports a hold that released the lane at a stage
	// boundary. Nothing failed; the caller queues for the lane again.
	errCatchupYielded = errors.New("relation catch-up yielded the repository lane")
	// errCatchupDetached reports an edit whose body landed and whose ticket
	// the parked catch-up completes.
	errCatchupDetached = fmt.Errorf("relation catch-up parked: %w", errMutationSuperseded)
	// errCatchupInterrupted reports a catch-up a storage panic cut short. Its
	// files are queued for a full resolution retry, so the watcher retries it.
	errCatchupInterrupted = fmt.Errorf("relation catch-up interrupted: %w", resolver.ErrReindexWriteRefused)
	// errCatchupAbandoned reports an edit whose Indexer closed first.
	errCatchupAbandoned = errors.New("repository closed before the edit's relations caught up")
)

// catchupHold is one watcher hold's permission to park its catch-up. A nil
// hold runs everything to the end, as every other caller does.
type catchupHold struct {
	began      time.Time
	budget     time.Duration
	stopped    reindexStop
	forceAfter time.Duration
	// newer reports a queued edit of path past generation.
	newer func(path string, generation uint64) bool
	// landing is the edit this hold applies.
	landing *catchupLanding
}

func (h *catchupHold) spent() bool {
	return h != nil && time.Since(h.began) >= h.budget
}

// overtaken reports whether a newer edit of the file this hold just applied
// is already queued.
func (h *catchupHold) overtaken() bool {
	return h != nil && h.landing != nil && h.newer(h.landing.path, h.landing.generation)
}

// catchupLanding is one applied edit whose ticket waits for the catch-up.
// Its attempt stays attached while the edit is current and completes the
// ticket itself; a detached landing is completed by whoever finishes it.
type catchupLanding struct {
	watcher     *Watcher
	idx         *Indexer
	path        string
	generation  uint64
	publication *pointPublicationAttempt
	// callers is set when the relations are to start only after the attempt
	// has read the imports of the file's callers, and closed when it has.
	callers chan struct{}
	// guard compares the file's resolved edges with their pre-edit counts.
	guard func()

	// Guarded by the Indexer's catchup.mu.
	parked   bool
	detached bool
	finished bool
	fanout   DerivedFanoutCompleteness
	err      error
}

// catchupWork is what one catch-up needs, from one apply or several.
type catchupWork struct {
	result  *IndexResult
	receipt *graph.MutationReceipt
	batch   *reparsePendingEnrichmentBatch
	mode    incrementalPathMode
	since   time.Time
	start   func(*catchupWork) *catchupRun
	// bodies are the landed point edits by path, with the newest generation.
	bodies      map[string]uint64
	landed      []*catchupLanding
	onRelations []func(refused bool)
	fanout      DerivedFanoutCompleteness
	// parked is set once a hold left the work behind; its bodies' edges then
	// moved in an earlier hold.
	parked       bool
	goModChanged bool
	wholeRepo    bool // the pass named no paths
	// callerReads are the reads the resolver waits for, until callersUntil at
	// most. Neither changes once the work is on the Indexer.
	callerReads  []<-chan struct{}
	callersUntil time.Time
}

// openCallerRead returns a read this work still waits for, or nil.
func (work *catchupWork) openCallerRead() <-chan struct{} {
	if work == nil || !time.Now().Before(work.callersUntil) {
		return nil
	}
	for _, read := range work.callerReads {
		select {
		case <-read:
		default:
			return read
		}
	}
	return nil
}

// catchupRun is one started catch-up and the stages it still owes.
type catchupRun struct {
	work            *catchupWork
	steps           []func()
	finish          func() error
	frontier        []string // nil when edges outside the frontier may have moved
	topologyChanged bool
}

// catchupTopology accumulates what one hold changed for the reachability gate.
type catchupTopology struct {
	changed  bool
	unknown  bool
	frontier []string
}

func (t *catchupTopology) add(changed bool, frontier []string) {
	if !changed {
		return
	}
	t.changed = true
	if frontier == nil {
		t.unknown = true
		return
	}
	t.frontier = appendUniqueSorted(t.frontier, frontier...)
}

func (t *catchupTopology) repoFrontier() []string {
	if t.unknown {
		return nil
	}
	return t.frontier
}

type catchupCarry struct {
	mu      sync.Mutex
	pending *catchupWork
	active  *catchupRun

	// recordMu keeps the durable owed-resolve record and owed together: a
	// workspace-wide resolve clears the record outside the repository lane.
	recordMu sync.Mutex
	// owed is set while a parked catch-up relies on the record.
	owed bool
	// recorded is set when this carry has to clear the record.
	recorded bool
}

// parked reports whether an earlier hold left work behind.
func (c *catchupCarry) parked() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	work := c.workLocked()
	return work != nil && work.parked
}

func (c *catchupCarry) state() (*catchupWork, *catchupRun) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pending, c.active
}

func (c *catchupCarry) set(pending *catchupWork, active *catchupRun) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending, c.active = pending, active
}

// readingCallers reports whether parked work waits for its callers' imports.
func (c *catchupCarry) readingCallers() bool {
	work, _ := c.state()
	return work.openCallerRead() != nil
}

// awaitCallerReads returns once the parked work waits for no such read.
func (c *catchupCarry) awaitCallerReads(stop <-chan struct{}) {
	for {
		work, _ := c.state()
		read := work.openCallerRead()
		if read == nil {
			return
		}
		timer := time.NewTimer(time.Until(work.callersUntil))
		select {
		case <-read:
		case <-timer.C:
		case <-stop:
			timer.Stop()
			return
		}
		timer.Stop()
	}
}

func (c *catchupCarry) workLocked() *catchupWork {
	if c.active != nil {
		return c.active.work
	}
	return c.pending
}

// carriedCatchup describes the parked catch-up, if any: its oldest body's
// age, whether it has started, and whether an attached attempt or a queued
// newer edit will come back for it.
func (idx *Indexer) carriedCatchup(newer func(string, uint64) bool) (since time.Time, started, attended, carried bool) {
	c := &idx.catchup
	c.mu.Lock()
	defer c.mu.Unlock()
	work := c.workLocked()
	if work == nil {
		return time.Time{}, false, false, false
	}
	attended = slices.ContainsFunc(work.landed, func(l *catchupLanding) bool { return !l.detached })
	for path, generation := range work.bodies {
		attended = attended || newer(path, generation)
	}
	return work.since, c.active != nil, attended, true
}

// joinCarriedCatchup attaches an edit whose bytes a landed body already holds
// to that body's catch-up. It reports false when none is parked for the path.
func (idx *Indexer) joinCarriedCatchup(landing *catchupLanding, onRelations func(bool)) bool {
	c := &idx.catchup
	c.mu.Lock()
	defer c.mu.Unlock()
	work := c.workLocked()
	if work == nil {
		return false
	}
	if _, landed := work.bodies[landing.path]; !landed {
		return false
	}
	landing.idx, landing.parked = idx, true
	work.bodies[landing.path] = max(work.bodies[landing.path], landing.generation)
	work.landed = append(work.landed, landing)
	work.onRelations = append(work.onRelations, onRelations)
	return true
}

// outcome returns the landing's result once its catch-up finished.
func (l *catchupLanding) outcome() (fanout DerivedFanoutCompleteness, err error, finished bool) {
	l.idx.catchup.mu.Lock()
	defer l.idx.catchup.mu.Unlock()
	return l.fanout, l.err, l.finished
}

// detach leaves the landing to the parked catch-up. It reports false when the
// catch-up already finished and the attempt still has to complete the ticket.
func (l *catchupLanding) detach() bool {
	l.idx.catchup.mu.Lock()
	defer l.idx.catchup.mu.Unlock()
	if l.finished {
		return false
	}
	l.detached = true
	return true
}

// applyAndRunCatchup applies one mutation and runs its catch-up, together
// with whatever an earlier hold parked. The caller holds the repository lane
// and the topology gate.
func (idx *Indexer) applyAndRunCatchup(
	root string,
	paths []string,
	mode incrementalPathMode,
	topology *catchupTopology,
	start func(*catchupWork) *catchupRun,
) (*IndexResult, error) {
	hold := mode.hold
	mode.hold = nil
	prior, active := idx.catchup.state()
	overdue := hold != nil && prior != nil && time.Since(prior.since) >= hold.forceAfter && prior.openCallerRead() == nil
	if active != nil || overdue {
		// A started or overdue catch-up goes first. Its errors belong to its
		// own edits, and what it could not bind is queued for this pass.
		topology.unknown = false
		parked, err := idx.runCatchup(hold, true, topology)
		if parked || hold.spent() {
			return nil, errCatchupYielded
		}
		if err != nil {
			idx.logger.Debug("indexer: carried catch-up failed", zap.String("repo", idx.repoPrefix), zap.Error(err))
		}
		topology.unknown = true
		prior, _ = idx.catchup.state()
	}
	if prior != nil {
		mode.carried = prior.batch
	}
	settled := false
	defer func() {
		if !settled && prior != nil {
			// The apply panicked with the evidence in its own batch.
			idx.interruptCatchup(prior)
		}
	}()
	observation := beginDerivedFanoutObservation(idx)
	defer observation.close()
	if hold != nil {
		mode.overtaken = hold.overtaken
	}
	result, receipt, batch, err := idx.incrementalReindexPathsWithReceiptMode(root, paths, mode)
	fanout := observation.close()
	settled = true
	if err != nil {
		if prior != nil {
			// Chunks the failed apply committed keep the first evidence of
			// their files, which its batch now holds.
			prior.batch.takeCarriedEvidence(batch)
			prior.receipt = mergeCatchupReceipts(prior.receipt, receipt)
			for _, path := range paths {
				prior.result.DerivedInvalidation.Files = appendUniqueSorted(prior.result.DerivedInvalidation.Files, idx.prefixPath(idx.relKey(path)))
			}
			prior.goModChanged = prior.goModChanged || touchesGoModule(paths)
			prior.wholeRepo = prior.wholeRepo || len(paths) == 0
			// What the failed apply evicted is unknown: derive it all again.
			prior.result.DerivedInvalidation.structuralFiles = prior.result.DerivedInvalidation.Files
			prior.result.DerivedInvalidation.HierarchyUnchanged = nil
			prior.result.DerivedInvalidation.callerFiles = nil
			prior.result.capabilityPrior = nil
		}
		return result, err
	}
	mode.carried, mode.overtaken = nil, nil
	work := &catchupWork{result: result, receipt: receipt, batch: batch, mode: mode, since: time.Now(), start: start, fanout: fanout,
		goModChanged: touchesGoModule(paths), wholeRepo: len(paths) == 0}
	if hold != nil && hold.landing != nil {
		if since, open := hold.landing.watcher.oldestOpenTicket(hold.landing.path, hold.landing.generation); open {
			work.since = since // the bound counts from the save
		}
	}
	overtaken := batch.bodyOvertaken
	proven := !overtaken && len(result.FailedFiles) == 0
	if overtaken {
		// The body landed, but the file changed again before its version check
		// and a newer edit is queued, which applies the file again. When the
		// bytes read are the ones a ticket was issued for, this edit's ticket
		// still completes with these relations: under edits that never stop,
		// every body can be overtaken.
		carried := *result
		carried.FailedFiles, carried.Errors = nil, nil
		work.result = &carried
		batch.resolution.failed, batch.resolution.success = nil, true
		if landing := hold.landing; landing.watcher.readCoversEdit(landing.path, landing.generation, batch.bodyRead) {
			proven = true
			landing.idx, landing.parked, landing.detached = idx, true, true
			landing.watcher.markLanded(landing, true)
			work.landed = append(work.landed, landing)
		}
		idx.logger.Debug("indexer: newer edit overtook a body", zap.String("repo", idx.repoPrefix), zap.Bool("covers_ticket", proven))
	}
	if mode.onRelations != nil && proven && !result.leftUnread {
		work.onRelations = append(work.onRelations, mode.onRelations)
	}
	if hold != nil && hold.landing != nil {
		work.bodies = map[string]uint64{hold.landing.path: hold.landing.generation}
		if callers := hold.landing.callers; callers != nil {
			work.callerReads = append(work.callerReads, callers)
			work.callersUntil = time.Now().Add(hold.landing.watcher.readAhead.callerReadLimit())
		}
	}
	work.absorb(prior)
	idx.catchup.set(work, nil)
	topology.unknown = false
	parked, err := idx.runCatchup(hold, false, topology)
	if hold != nil && hold.landing != nil && parked && !overtaken {
		idx.catchup.mu.Lock()
		hold.landing.idx, hold.landing.parked = idx, true
		held := idx.catchup.workLocked()
		held.landed = append(held.landed, hold.landing)
		idx.catchup.mu.Unlock()
	}
	result.catchupParked, result.bodyOvertaken = parked, overtaken
	result.catchupFanout = work.fanout
	return result, err
}

// absorb merges the parked work of earlier applies into work. The evidence
// already travelled through the batch (takeCarriedEvidence).
func (work *catchupWork) absorb(prior *catchupWork) {
	if prior == nil {
		return
	}
	if prior.since.Before(work.since) {
		work.since = prior.since
	}
	work.parked = true
	work.callerReads = append(slices.Clone(prior.callerReads), work.callerReads...)
	if !prior.callersUntil.IsZero() {
		work.callersUntil = prior.callersUntil
	}
	work.landed = append(prior.landed, work.landed...)
	work.onRelations = append(prior.onRelations, work.onRelations...)
	for path, generation := range prior.bodies {
		if work.bodies == nil {
			work.bodies = make(map[string]uint64, len(prior.bodies))
		}
		work.bodies[path] = max(work.bodies[path], generation)
	}
	work.goModChanged = work.goModChanged || prior.goModChanged
	work.wholeRepo = work.wholeRepo || prior.wholeRepo
	work.fanout = mergeDerivedFanout(prior.fanout, work.fanout)
	work.receipt = mergeCatchupReceipts(prior.receipt, work.receipt)
	work.batch.resolutionFenced = work.batch.resolutionFenced || prior.batch.resolutionFenced
	if work.batch.resolution.inputs.inert() {
		work.batch.resolution.inputs = prior.batch.resolution.inputs
	}
	// The per-family counters compare one body with the one before it, so
	// none of them holds over two.
	// The state before the first is what the derived pass compares with.
	plan := cloneDerivedInvalidationPlan(prior.result.DerivedInvalidation)
	plan.InertFiles, plan.BodyOnlyFiles, plan.MetadataOnlyFiles = 0, 0, 0
	unchanged := hierarchyUnchangedByBoth(plan, work.result.DerivedInvalidation)
	switch {
	case len(work.result.DerivedInvalidation.structuralFiles) == 0:
		work.result.capabilityPrior = prior.result.capabilityPrior
	case len(plan.structuralFiles) > 0:
		work.result.capabilityPrior = prior.result.capabilityPrior.followedBy(work.result.capabilityPrior)
	}
	work.result.DerivedInvalidation.Merge(plan)
	work.result.DerivedInvalidation.HierarchyUnchanged = unchanged
	work.result.retriedResolution = true
}

// touchesGoModule reports whether paths name a go.mod, which can rebind edges
// of files the mutation does not name.
func touchesGoModule(paths []string) bool {
	return slices.ContainsFunc(paths, func(path string) bool { return filepath.Base(path) == "go.mod" })
}

func mergeCatchupReceipts(prior, next *graph.MutationReceipt) *graph.MutationReceipt {
	if prior == nil {
		return next
	}
	merged := *prior
	if next == nil {
		merged.Complete = false
		return &merged
	}
	merged.Complete = prior.Complete && next.Complete
	merged.ResolutionRelevant = prior.ResolutionRelevant || next.ResolutionRelevant
	merged.ChangedFiles = appendUniqueSorted(prior.ChangedFiles, next.ChangedFiles...)
	merged.UnresolvedFiles = appendUniqueSorted(prior.UnresolvedFiles, next.UnresolvedFiles...)
	merged.DefinitionFiles = appendUniqueSorted(prior.DefinitionFiles, next.DefinitionFiles...)
	merged.TargetNames = appendUniqueSorted(prior.TargetNames, next.TargetNames...)
	merged.TargetIDs = appendUniqueSorted(prior.TargetIDs, next.TargetIDs...)
	merged.ImportCandidates = appendUniqueSorted(prior.ImportCandidates, next.ImportCandidates...)
	merged.EvictedNames = appendUniqueSorted(prior.EvictedNames, next.EvictedNames...)
	if merged.IncompleteReason == "" {
		merged.IncompleteReason = next.IncompleteReason
	}
	merged.FanoutTruncations = append([]graph.ReceiptFanoutTruncation(nil), prior.FanoutTruncations...)
	for _, fact := range next.FanoutTruncations {
		merged.FanoutTruncations = graph.MergeReceiptFanoutTruncation(merged.FanoutTruncations, fact)
	}
	return &merged
}

func mergeDerivedFanout(a, b DerivedFanoutCompleteness) DerivedFanoutCompleteness {
	if !a.Observed {
		return b
	}
	if !b.Observed {
		return a
	}
	return DerivedFanoutCompleteness{
		Observed: true,
		Complete: a.Complete && b.Complete,
		Dropped:  max(a.Dropped, b.Dropped),
		Passes:   appendUniqueSorted(a.Passes, b.Passes...),
	}
}

// takeCarriedEvidence moves from's resolver evidence to b. The prior bindings
// stay behind: a reference without one is resolved in full.
func (b *reparsePendingEnrichmentBatch) takeCarriedEvidence(from *reparsePendingEnrichmentBatch) {
	if from == nil {
		return
	}
	b.deferredPriorDeclarations = from.deferredPriorDeclarations
	b.deferredPriorPending = from.deferredPriorPending
	b.deletedNames = from.deletedNames
	b.deferredResolverFiles = from.deferredResolverFiles
	b.deferredAffectedFiles = from.deferredAffectedFiles
	b.deferredAddedDeclarations = from.deferredAddedDeclarations
	b.npmConsumerFiles = from.npmConsumerFiles
	b.bindingCallers = from.bindingCallers
	b.exportsChanged = from.exportsChanged
	b.renamedRequireCallers = from.renamedRequireCallers
	b.priorJSForwarders = from.priorJSForwarders
	b.priorParentBindings = from.priorParentBindings
	b.priorCSharpPartials = append(b.priorCSharpPartials, from.priorCSharpPartials...)
	if len(from.rebindPartialNames) != 0 {
		b.rebindPartialNames = appendUniqueSorted(b.rebindPartialNames, from.rebindPartialNames...)
	}
	b.reboundCSharpParent = b.reboundCSharpParent || from.reboundCSharpParent
	if len(from.reboundParentTypes) != 0 {
		b.reboundParentTypes = appendUniqueSorted(b.reboundParentTypes, from.reboundParentTypes...)
	}
}

// runCatchup runs the parked catch-up until none is left or hold yields. With
// force, a waiting newer edit does not postpone it and the hold completes at
// least one stage. The caller holds the repository lane and the topology gate.
func (idx *Indexer) runCatchup(hold *catchupHold, force bool, topology *catchupTopology) (parked bool, err error) {
	c := &idx.catchup
	work, run := c.state()
	if run != nil {
		work = run.work
	}
	if work == nil {
		return false, nil
	}
	done := false
	defer func() {
		if !done {
			topology.add(true, nil)
			idx.interruptCatchup(work)
		}
	}()
	if work.parked && !work.batch.resolution.inputs.inert() {
		idx.activeResolution.Store(work.batch.resolution.inputs)
	}
	park := func() bool {
		if hold == nil || hold.stopped.requested() || !idx.canPark(work, run != nil) || !idx.recordCatchupOwed() {
			return false
		}
		idx.parkCatchup(work)
		if ce := idx.logger.Check(zap.DebugLevel, "indexer: relation catch-up parked"); ce != nil {
			ce.Write(zap.String("repo", idx.repoPrefix), zap.Bool("started", run != nil),
				zap.Int("bodies", len(work.bodies)), zap.Duration("age", time.Since(work.since)))
		}
		topology.add(true, work.touchedFiles())
		done = true
		return true
	}
	if run == nil {
		waiting := hold != nil && time.Since(work.since) < hold.forceAfter && work.superseded(hold.newer)
		if (work.openCallerRead() != nil || !force && (waiting || hold.spent())) && park() {
			return true, nil
		}
		if ce := idx.logger.Check(zap.DebugLevel, "indexer: relation catch-up started"); ce != nil {
			age := time.Since(work.since)
			ce.Write(zap.String("repo", idx.repoPrefix), zap.Bool("overdue", hold != nil && age >= hold.forceAfter),
				zap.Int("landed", len(work.landed)), zap.Duration("age", age))
		}
		run = work.start(work)
		c.set(nil, run)
	}
	// A shutdown may also park a storm or a shared reconcile whose last
	// waiter stopped. A pass cut during parsing still finishes its claimed
	// files: only the unread ones should need another read.
	requested := work.mode.stopped
	if hold != nil {
		requested = hold.stopped
	}
	interrupted := false
	if requested != nil && !work.result.leftUnread {
		work.batch.stopCatchup = func() bool {
			if requested != nil && requested.pastGrace() {
				// If we cannot leave a durable record, finish this hold.
				requested = nil
				interrupted = idx.canPark(work, true) && idx.recordCatchupOwed()
			}
			return interrupted
		}
		defer func() { work.batch.stopCatchup = nil }()
	}
	observation := beginDerivedFanoutObservation(idx)
	defer observation.close()
	for len(run.steps) > 0 {
		if work.batch.stopCatchup == nil || !work.batch.stopCatchup() {
			run.steps[0]()
		}
		if interrupted {
			// Keep the current step, not just its successors: a resolver
			// page or a derived pass may have been the last completed unit.
			work.fanout = mergeDerivedFanout(work.fanout, observation.close())
			idx.parkCatchup(work)
			topology.add(true, work.touchedFiles())
			done = true
			return true, errReindexStopped
		}
		run.steps = run.steps[1:]
		if len(run.steps) > 0 && hold.spent() && park() {
			work.fanout = mergeDerivedFanout(work.fanout, observation.close())
			return true, nil
		}
	}
	work.fanout = mergeDerivedFanout(work.fanout, observation.close())
	err = run.finish()
	topology.add(run.topologyChanged || work.parked, run.frontier)
	done = true
	idx.finishCatchup(work, err)
	idx.settleCatchupRecord()
	return false, err
}

func (work *catchupWork) superseded(newer func(string, uint64) bool) bool {
	for path, generation := range work.bodies {
		if newer(path, generation) {
			return true
		}
	}
	return false
}

// resumeCatchup runs a parked catch-up in a hold of its own.
func (idx *Indexer) resumeCatchup(hold *catchupHold) (parked bool, err error) {
	topology := &catchupTopology{}
	if idx.repositoryMutationOwner != nil && idx.repoPrefix != "" {
		finish := reach.BeginRepoTopologyMutation(idx.graph, idx.repoPrefix)
		defer func() { finish(topology.changed, topology.repoFrontier()) }()
	} else {
		finish := reach.BeginTopologyMutation(idx.graph)
		defer func() { finish(topology.changed) }()
	}
	return idx.runCatchup(hold, true, topology)
}

// finishCatchup hands the outcome to every edit the work landed.
func (idx *Indexer) finishCatchup(work *catchupWork, err error) {
	c := &idx.catchup
	guarded := make(map[string]bool, len(work.landed))
	for _, landing := range work.landed {
		if err == nil && landing.guard != nil && !guarded[landing.path] {
			guarded[landing.path] = true
			landing.guard()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending, c.active = nil, nil
	if work.parked {
		reach.UnparkRepoTopology(idx.graph, idx.repoPrefix)
	}
	for _, landing := range work.landed {
		landing.finished, landing.fanout, landing.err = true, work.fanout, err
		if landing.detached {
			landing.watcher.completeDetachedLanding(landing, work.fanout, err)
		}
	}
}

// parkCatchup leaves work on the Indexer for a later hold. Its attempt may be
// over by then, so nothing may still write to that attempt's timing.
func (idx *Indexer) parkCatchup(work *catchupWork) {
	idx.catchup.mu.Lock()
	work.parked = true
	idx.catchup.mu.Unlock()
	reach.ParkRepoTopology(idx.graph, idx.repoPrefix)
	if end := work.batch.endBookkeeping; end != nil {
		end()
	}
	work.batch.publication, work.mode.publication = nil, nil
	work.mode.stopped = nil
	work.batch.pointPreparation, work.mode.pointPreparation = nil, nil
	work.batch.readRepair, work.mode.readRepair = nil, nil
	if work.batch.resolutionFenced && idx.resolutionRetry == nil {
		// The digest stays cleared until the catch-up certifies it. The retry
		// keeps the inputs, so the next save does not take the cleared digest
		// for a failed pass and reparse every caller.
		idx.resolutionRetry = &resolutionRetry{inputs: work.batch.resolution.inputs, files: map[string]bool{}, scopedOnly: true, parked: true}
	}
	idx.unpinResolution()
}

// interruptCatchup queues a full retry for a catch-up a panic cut short.
func (idx *Indexer) interruptCatchup(work *catchupWork) {
	work.batch.includeParentRebinds(&work.result.DerivedInvalidation)
	idx.recordPendingResolutionRetry(work.touchedFiles(), true, work.result.DerivedInvalidation)
	idx.finishCatchup(work, errCatchupInterrupted)
}

// canPark holds back anything whose recovery already depends on this pass
// finishing: changed resolution inputs, refused writes, deletions, warmup.
func (idx *Indexer) canPark(work *catchupWork, started bool) bool {
	if idx.deferGlobalPasses.Load() || idx.deferResolve.Load() || idx.warmupPending() || idx.hasPendingResolutionRetry() ||
		idx.hasUncertifiedInputChange() || (idx.resolutionRetry != nil && !idx.resolutionRetry.parked) {
		return false
	}
	result := work.result
	if result.resolutionErr != nil || result.mutationErr != nil || len(result.FailedFiles) > 0 ||
		work.batch.resolution.catchupErr != nil || work.batch.resolutionWriteRefused() {
		return false
	}
	return started || (work.receipt != nil && work.receipt.Complete && result.DeletedFileCount == 0 && !result.FullRetrack)
}

// touchedFiles names the files whose edges the work moved or still owes, or
// nil when its receipt cannot name them.
func (work *catchupWork) touchedFiles() []string {
	if work.receipt == nil || !work.receipt.Complete || work.result == nil {
		return nil
	}
	files := appendUniqueSorted(work.receipt.ResolutionFiles(), work.receipt.CrossRepoFiles()...)
	files = appendUniqueSorted(files, work.result.DerivedInvalidation.Files...)
	files = appendUniqueSorted(files, work.batch.npmConsumerFiles...)
	files = appendUniqueSorted(files, work.batch.bindingCallers...)
	files = appendUniqueSorted(files, work.batch.renamedRequireCallers...)
	return appendUniqueSorted(files, work.batch.deferredAffectedUnion().files...)
}

func (work *catchupWork) publishRelations() {
	refused := work.batch.pointRebindRefused || work.result.resolutionErr != nil
	for _, publish := range work.onRelations {
		publish(refused)
	}
	work.onRelations = nil
}

// finishCatchupResolution settles the certificate of the resolution inputs.
func (idx *Indexer) finishCatchupResolution(work *catchupWork) error {
	resolution := &work.batch.resolution
	resolution.returnRefusal = work.mode.returnResolutionRefusal
	clean := resolution.success && resolution.catchupErr == nil && len(resolution.dropped) == 0
	// Another pass that ran while this work was parked wrote a certificate or
	// left a retry of its own. With neither, this work cleared the certificate
	// after it was parked and has to write it again.
	settled := idx.appliedResolution.Load() != nil
	if retry := idx.resolutionRetry; retry != nil {
		settled = !retry.parked
	}
	if clean && work.parked && work.batch.resolutionFenced && settled {
		idx.unpinResolution()
	} else if err := idx.finishResolutionPass(*resolution); err != nil {
		return err
	}
	if work.mode.returnResolutionRefusal && errors.Is(work.result.resolutionErr, resolver.ErrReindexWriteRefused) {
		return work.result.resolutionErr
	}
	return nil
}

// recordCatchupOwed makes the owed resolve durable before the lane is
// released. Without the record a restart would find every file receipt
// current over unresolved references, so a store that cannot hold it does
// not park.
func (idx *Indexer) recordCatchupOwed() bool {
	ws := idx.repoWorkStoreFor(idx.graph)
	if ws == nil {
		return false
	}
	idx.catchup.recordMu.Lock()
	defer idx.catchup.recordMu.Unlock()
	row, ok := graph.FindRepoWork(ws.RepoWork(idx.repoPrefix), graph.RepoWorkDeferredPasses)
	if ok && row.HasPass(graph.DeferredPassResolve) {
		idx.catchup.owed = true
		return true
	}
	if err := ws.BeginRepoWork(graph.RepoWork{
		RepoPrefix: idx.repoPrefix,
		Kind:       graph.RepoWorkDeferredPasses,
		Passes:     append(append([]string(nil), row.Passes...), graph.DeferredPassResolve),
	}); err != nil {
		idx.logger.Warn("indexer: record parked catch-up failed; finishing it in this hold",
			zap.String("repo", idx.repoPrefix), zap.Error(err))
		return false
	}
	idx.catchup.owed, idx.catchup.recorded = true, true
	return true
}

// keepCatchupRecord runs clear, which drops the owed-resolve record for a
// workspace-wide resolve that covered this repository, unless a parked
// catch-up still relies on the record: that resolve ran none of its derived
// stages. The catch-up then clears the record when it finishes.
func (idx *Indexer) keepCatchupRecord(clear func()) {
	idx.catchup.recordMu.Lock()
	defer idx.catchup.recordMu.Unlock()
	if idx.catchup.owed {
		idx.catchup.recorded = true
		return
	}
	clear()
}

func (idx *Indexer) settleCatchupRecord() {
	idx.catchup.recordMu.Lock()
	defer idx.catchup.recordMu.Unlock()
	idx.catchup.owed = false
	if !idx.catchup.recorded || idx.owesResolution() || idx.deferResolve.Load() || idx.deferGlobalPasses.Load() {
		return
	}
	idx.catchup.recorded = false
	idx.clearDeferredPass(graph.DeferredPassResolve)
}

// finishParkedCatchup runs a parked catch-up to its end for a caller about to
// change the graph outside applyAndRunCatchup, and reports whether there was
// one. The caller holds the repository lane and the topology gate.
func (idx *Indexer) finishParkedCatchup() bool {
	if work, run := idx.catchup.state(); work == nil && run == nil {
		return false
	}
	if _, err := idx.runCatchup(nil, true, &catchupTopology{}); err != nil {
		idx.logger.Debug("indexer: carried catch-up failed", zap.String("repo", idx.repoPrefix), zap.Error(err))
	}
	return true
}

// abandonParkedCatchup fails the edits a parked catch-up still owes, for an
// Indexer that is going away. The durable record stays: whoever serves the
// repository's rows next resolves them, and a purge removes it with them.
func (idx *Indexer) abandonParkedCatchup() {
	work, run := idx.catchup.state()
	if run != nil {
		work = run.work
	}
	if work != nil {
		idx.finishCatchup(work, errCatchupAbandoned)
	}
}

func (r *IndexResult) fanoutOfCatchup() DerivedFanoutCompleteness {
	if r == nil {
		return DerivedFanoutCompleteness{}
	}
	return r.catchupFanout
}
