package resolver

import (
	"context"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// ResolveFilesAndIncoming runs one scoped cross-repository pass for a complete
// mutation batch. The frontier contains unresolved edges emitted by the changed
// files and unresolved incoming stub buckets for the symbols they define. Both
// directions share one resolver lock and one build of the directory,
// dependency, reachability, and lookup indexes.
func (cr *CrossRepoResolver) ResolveFilesAndIncoming(filePaths []string) *CrossRepoStats {
	return cr.ResolveMutationFiles(filePaths, filePaths)
}

// ResolveMutationFiles separates files that can create or bind unresolved
// edges from files whose resolved base edges only need cross-repository
// materialization. Keeping both roles under one lock still shares the expensive
// workspace indexes without feeding every semantic edge back through resolution.
func (cr *CrossRepoResolver) ResolveMutationFiles(resolutionFiles, materializationFiles []string) *CrossRepoStats {
	return cr.ResolveMutationFrontiers(resolutionFiles, materializationFiles, materializationFiles)
}

// CrossRepoIncomingAdmission is one cross-repository mutation pass's bounded
// incoming-stub admission: the completeness fact plus the typed refusal that
// produced it (*graph.BoundedLocalizationLimitError, nil when nothing was
// refused).
//
// It is returned beside CrossRepoStats rather than folded into it because a
// refused incoming leg is not a count of resolutions — it is the statement that
// this pass never looked at Dropped parked references, and a consumer that
// cannot read it cannot tell a cross-repo pass that had no incoming work from
// one that refused to admit the incoming work it had.
type CrossRepoIncomingAdmission struct {
	graph.IncomingSourceAdmission
	Refusal error

	// parked counts the references per stub key of a refused incoming leg.
	parked []parkedKey
}

// ResolveMutationFrontiers preserves the distinct edge-source and changed-
// definition roles through candidate selection. An incoming leg that the ceiling
// refuses is resolved in pages; callers that run the whole graph instead use
// ResolveMutationFrontiersBounded.
func (cr *CrossRepoResolver) ResolveMutationFrontiers(resolutionFiles, edgeSourceFiles, definitionFiles []string) *CrossRepoStats {
	return cr.ResolveMutationFrontiersUntil(resolutionFiles, edgeSourceFiles, definitionFiles, nil, 0, nil)
}

// ResolveMutationFrontiersBounded is ResolveMutationFrontiers plus the incoming
// leg's completeness fact. The frontier's incoming admission is charged against
// the same shared ceiling the single-repository legs use (the constant, not one
// budget object: every leg passes a nil budget and gets a fresh one), and a
// refusal empties
// the incoming half of the frontier: the pass then resolves only the changed
// files' own outgoing edges, and its CrossRepoStats — which count exactly that
// — would otherwise read as a complete pass.
func (cr *CrossRepoResolver) ResolveMutationFrontiersBounded(resolutionFiles, edgeSourceFiles, definitionFiles []string) (*CrossRepoStats, CrossRepoIncomingAdmission) {
	stats := newCrossRepoStats()
	var admission CrossRepoIncomingAdmission
	frontiers := mutationFrontiers{resolution: resolutionFiles, edgeSources: edgeSourceFiles, definitions: definitionFiles}
	if cr == nil || cr.graph == nil || frontiers.empty() {
		return stats, admission
	}
	cr.lockedMutationStep(frontiers, stats, nil, 0, func(allowedRepoint func(graph.PlaceholderRepoint) bool, drainRefused *bool) {
		cr.resolveFrontierLocked(frontiers, stats, &admission)
		logIncomingAdmissionRefusal(cr.logger, "cross_repo_preparation", len(admission.parked), admission.IncomingSourceAdmission, admission.Refusal)
		if !stats.WriteRefused {
			cr.finishFrontiersLocked(frontiers, stats, &admission, allowedRepoint, drainRefused)
		}
	})
	return stats, admission
}

func newCrossRepoStats() *CrossRepoStats { return &CrossRepoStats{ByRepo: make(map[string]int)} }

// mutationFrontiers are the files of one mutation by the role they play.
type mutationFrontiers struct{ resolution, edgeSources, definitions []string }

func (f mutationFrontiers) empty() bool {
	return len(f.resolution) == 0 && len(f.edgeSources) == 0 && len(f.definitions) == 0
}

// ResolveMutationFrontiersUntil resolves the frontiers, leaving unstarted
// incoming pages in the backlog when stop requests a later retry.
func (cr *CrossRepoResolver) ResolveMutationFrontiersUntil(resolutionFiles, edgeSourceFiles, definitionFiles []string, observe func(time.Time, time.Time), maxWait time.Duration, stop func() bool) *CrossRepoStats {
	stats := newCrossRepoStats()
	frontiers := mutationFrontiers{resolution: resolutionFiles, edgeSources: edgeSourceFiles, definitions: definitionFiles}
	if cr == nil || cr.graph == nil || frontiers.empty() {
		return stats
	}
	var admission CrossRepoIncomingAdmission
	cr.lockedMutationStep(frontiers, stats, observe, maxWait, func(allowedRepoint func(graph.PlaceholderRepoint) bool, drainRefused *bool) {
		cr.resolveFrontierLocked(frontiers, stats, &admission)
		if !stats.WriteRefused && !admission.Refused {
			cr.finishFrontiersLocked(frontiers, stats, &admission, allowedRepoint, drainRefused)
		}
	})
	cr.finishIncomingPages(frontiers, stats, &admission, &incomingPageHooks{observe: observe, stop: stop}, maxWait)
	return stats
}

// finishIncomingPages is Resolver.finishIncomingLeg for the cross-repository
// pass: it resolves pages of what the refused incoming leg left and of the
// backlog, and then runs the part of the pass that reads what they bound.
func (cr *CrossRepoResolver) finishIncomingPages(frontiers mutationFrontiers, stats *CrossRepoStats, admission *CrossRepoIncomingAdmission, hooks *incomingPageHooks, maxWait time.Duration) {
	if hooks == nil {
		hooks = &incomingPageHooks{}
	}
	leg := incomingLeg{repo: cr.mutationRepo, crossRepo: true}
	refused := admission.Refused
	if !refused && (stats.WriteRefused || maxWait > 0 || !cr.incomingBacklog.Owes(leg.repo)) {
		return
	}
	debt := cr.incomingBacklog.take(leg)
	pages := &incomingPages{graph: cr.graph, owed: debt.keys}
	if refused {
		owed := false
		for _, key := range admission.parked {
			// A declaration that is as it was binds a reference no differently.
			if cr.incomingEvidence.covers(key.key) {
				pages.owed, owed = owe(pages.owed, key), true
			}
		}
		if owed {
			debt.definitions = append(debt.definitions, frontiers.definitions...)
		}
	}
	started, resolvedBefore, references, pageCount := time.Now(), stats.Resolved, 0, 0
	if maxWait == 0 {
		limit := cr.incomingBacklog.pagesPerPass()
		for ok := !stats.WriteRefused; ok && !pages.done() && (pageCount < limit || !pages.resumable()); pageCount++ {
			if hooks.stop != nil && hooks.stop() {
				break
			}
			before := slices.Clone(pages.owed)
			cr.lockedMutationStep(frontiers, stats, hooks.observe, 0, func(func(graph.PlaceholderRepoint) bool, *bool) {
				keys, byKey, err := pages.next()
				if err != nil {
					cr.logger.Warn("cross-repo resolver: reading parked references failed", zap.Error(err))
					ok = false
				}
				for ; len(keys) > 0 && !stats.WriteRefused; keys, byKey = pages.rest() {
					pending := pendingOn(keys, byKey)
					references += len(pending)
					stats.add(cr.resolveScopedLocked(pending))
				}
			})
			if ok = ok && !stats.WriteRefused; !ok {
				pages.owed = before
			}
		}
	}
	if pages.resumable() {
		cr.incomingBacklog.put(leg, incomingDebt{keys: pages.owed, definitions: debt.definitions})
	}
	if pageCount > 0 || !pages.done() {
		incomingPageLog(cr.logger, "cross_repo", pageCount, references, stats.Resolved-resolvedBefore, pages.owed, stats.WriteRefused, started)
	}
	if (hooks.stop != nil && hooks.stop()) || stats.WriteRefused || !refused && references == 0 {
		return
	}
	frontiers.definitions = slices.Concat(frontiers.definitions, debt.definitions)
	slices.Sort(frontiers.definitions)
	frontiers.definitions = slices.Compact(frontiers.definitions)
	*admission = CrossRepoIncomingAdmission{} // the leg is done, and the rest has a budget of its own
	cr.lockedMutationStep(frontiers, stats, hooks.observe, maxWait, func(allowedRepoint func(graph.PlaceholderRepoint) bool, drainRefused *bool) {
		cr.finishFrontiersLocked(frontiers, stats, admission, allowedRepoint, drainRefused)
	})
}

// add counts what other, a pass over more edges of the same mutation, did.
func (s *CrossRepoStats) add(other *CrossRepoStats) {
	s.Resolved += other.Resolved
	s.Unresolved += other.Unresolved
	s.CrossRepoEdges += other.CrossRepoEdges
	for repo, n := range other.ByRepo {
		s.ByRepo[repo] += n
	}
	s.WriteRefused = s.WriteRefused || other.WriteRefused
	s.mutated = s.mutated || other.mutated
}

// lockedMutationStep runs one step of a mutation's pass under the resolve lock,
// with the writes that earlier passes of its repositories left behind at hand.
func (cr *CrossRepoResolver) lockedMutationStep(frontiers mutationFrontiers, stats *CrossRepoStats, observe func(time.Time, time.Time), maxWait time.Duration, step func(allowedRepoint func(graph.PlaceholderRepoint) bool, drainRefused *bool)) {
	var started, acquired time.Time
	if observe != nil {
		started = time.Now()
	}
	cr.mu.Lock()
	if observe != nil {
		acquired = time.Now()
	}
	defer cr.mu.Unlock()
	prevMaxWait := cr.passReindexMaxWait
	cr.passReindexMaxWait = maxWait
	defer func() {
		cr.passReindexMaxWait = prevMaxWait
		if maxWait > 0 && stats.WriteRefused && cr.logger != nil {
			cr.logger.Info("cross-repo resolver: bounded incremental pass deferred under contention")
		}
	}()
	retryOpts := cr.retryOptsForFilesLocked(frontiers.resolution, frontiers.edgeSources, frontiers.definitions)
	allowedRepoint := cr.allowedRepointFuncForOptsLocked(retryOpts)
	var drainRefused bool
	bridge := cr.beginRetryBridgeLocked(retryOpts, func() bool {
		return stats.WriteRefused || drainRefused
	})
	defer bridge.finish()
	if observe != nil {
		observe(started, acquired)
	}
	step(allowedRepoint, &drainRefused)
}

// resolveFrontierLocked resolves the references of the resolution files and,
// when the ceiling admits them, those parked on the names they declare.
func (cr *CrossRepoResolver) resolveFrontierLocked(frontiers mutationFrontiers, stats *CrossRepoStats, admission *CrossRepoIncomingAdmission) {
	if len(frontiers.resolution) > 0 {
		frontier := collectIncrementalFileFrontier(cr.graph, frontiers.resolution, nil)
		*admission = CrossRepoIncomingAdmission{
			IncomingSourceAdmission: frontier.incomingAdmission,
			Refusal:                 frontier.incomingRefusal,
			parked:                  frontier.parkedRows,
		}
		// Per-repo resolution has already made registry imports external.
		// Keep outgoing imports for the tracked-package retry as well.
		if cr.npmPackages != nil {
			for _, edges := range frontier.outByNode {
				for _, edge := range edges {
					if trackedNpmImportSpec(edge) != "" || trackedNpmRequireCall(edge) {
						frontier.pending = append(frontier.pending, edge)
					}
				}
			}
		}
		pending := make([]*graph.Edge, 0, len(frontier.pending))
		seen := make(map[graph.EdgeIdentity]struct{}, len(frontier.pending))
		for _, edge := range frontier.pending {
			if edge == nil || !graph.IsUnresolvedTarget(edge.To) && trackedNpmImportSpec(edge) == "" && !trackedNpmRequireCall(edge) {
				continue
			}
			identity := graph.EdgeIdentityFor(edge)
			if _, duplicate := seen[identity]; duplicate {
				continue
			}
			seen[identity] = struct{}{}
			pending = append(pending, edge)
		}
		if len(pending) > 0 {
			stats.add(cr.resolveScopedLocked(pending))
		}
	}
}

// finishFrontiersLocked is the part of the pass that reads what both legs bound.
func (cr *CrossRepoResolver) finishFrontiersLocked(frontiers mutationFrontiers, stats *CrossRepoStats, admission *CrossRepoIncomingAdmission, allowedRepoint func(graph.PlaceholderRepoint) bool, drainRefused *bool) {
	resolutionFiles, edgeSourceFiles, definitionFiles := frontiers.resolution, frontiers.edgeSources, frontiers.definitions
	if len(definitionFiles) > 0 && len(cr.goModules) > 0 && !admission.Refused {
		budget := &graph.IncomingSourceBudget{}
		if admission.Inspected > 0 {
			if err := budget.Charge(admission.Inspected); err != nil {
				admission.Refused, admission.Refusal = true, err
			}
		}
		if !admission.Refused {
			nodes := cr.graph.GetFileNodesByPaths(definitionFiles)
			edges, fact, err := cr.goModuleIncomingEdgesBounded(nodes, definitionFiles, budget)
			admission.Keys += fact.Keys
			admission.Inspected += fact.Inspected
			admission.Limit = fact.Limit
			admission.Dropped += fact.Dropped
			admission.Refused, admission.Refusal = fact.Refused, err
			logIncomingAdmissionRefusal(cr.logger, "go_module_incoming", fact.Keys, fact, err)
			cr.resolveGoModuleEdgesLocked(edges, stats)
		}
	}
	// A newly tracked module also makes old dep/stdlib terminals eligible.
	// This indexed sweep runs at most once per module/config revision.
	if !admission.Refused && !stats.WriteRefused {
		if err := cr.retryGoModuleDeps(context.Background(), stats); err != nil {
			cr.logger.Error("cross-repo resolve: retry Go module terminals", zap.Error(err))
		}
	}
	if stats.WriteRefused {
		return
	}
	if DetectCrossRepoEdgesForMutationFiles(cr.graph, edgeSourceFiles, definitionFiles) > 0 {
		stats.mutated = true
	}

	// Step 2: Fail-closed direct-probe flush of deferred repoints matching this
	// pass's frontier (resolutionFiles ∪ edgeSourceFiles ∪ definitionFiles).
	if cr.placeholderSrcIdx.hasDeferred() {
		frontierSet := make(map[string]struct{}, len(resolutionFiles)+len(edgeSourceFiles)+len(definitionFiles))
		for _, fp := range resolutionFiles {
			if fp != "" {
				frontierSet[fp] = struct{}{}
			}
		}
		for _, fp := range edgeSourceFiles {
			if fp != "" {
				frontierSet[fp] = struct{}{}
			}
		}
		for _, fp := range definitionFiles {
			if fp != "" {
				frontierSet[fp] = struct{}{}
			}
		}
		flushed, ok := cr.placeholderSrcIdx.flushMatchingDirectApplied(
			cr.graph,
			func(rp graph.PlaceholderRepoint) bool {
				_, ok := frontierSet[rp.FilePath]
				return ok
			},
			cr.passReindexMaxWait,
		)
		if flushed > 0 {
			stats.mutated = true
		}
		if !ok {
			stats.WriteRefused = true
			return
		}
	}

	// Step 3: Opportunistic bounded non-frontier same-repo drain under isolated
	// local drainRefused (50ms fast-fail) so unrelated backlog never fails this save.
	if cr.drainNonFrontierRepointsLocked(allowedRepoint, drainRefused) > 0 {
		stats.mutated = true
	}
}

// DetectCrossRepoEdgesForFiles materializes the cross-repo layer only for base
// edges incident to nodes in the exact changed-file frontier. Inspecting both
// incoming and outgoing edges covers unchanged callers rebound to a changed
// target as well as new calls emitted by the changed source file.
func DetectCrossRepoEdgesForFiles(g graph.Store, filePaths []string) int {
	return DetectCrossRepoEdgesForMutationFiles(g, filePaths, filePaths)
}

// DetectCrossRepoEdgesForMutationFiles materializes resolved base edges using
// the narrow query shape for each mutation role.
func DetectCrossRepoEdgesForMutationFiles(g graph.Store, edgeSourceFiles, definitionFiles []string) int {
	if g == nil || len(edgeSourceFiles) == 0 && len(definitionFiles) == 0 {
		return 0
	}
	return materializeCrossRepoCandidates(g, crossRepoCandidatesForMutationFiles(g, edgeSourceFiles, definitionFiles))
}
