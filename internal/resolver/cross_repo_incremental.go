package resolver

import (
	"context"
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
}

// ResolveMutationFrontiers preserves the distinct edge-source and changed-
// definition roles through candidate selection. It discards the incoming
// admission fact after logging it; callers that must react to a bounded pass
// use ResolveMutationFrontiersBounded.
func (cr *CrossRepoResolver) ResolveMutationFrontiers(resolutionFiles, edgeSourceFiles, definitionFiles []string) *CrossRepoStats {
	stats, _ := cr.ResolveMutationFrontiersBounded(resolutionFiles, edgeSourceFiles, definitionFiles)
	return stats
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
	return cr.resolveMutationFrontiersBounded(resolutionFiles, edgeSourceFiles, definitionFiles, nil, 0)
}

func (cr *CrossRepoResolver) resolveMutationFrontiersBounded(resolutionFiles, edgeSourceFiles, definitionFiles []string, observe func(time.Time, time.Time), maxWait time.Duration) (*CrossRepoStats, CrossRepoIncomingAdmission) {
	stats := &CrossRepoStats{ByRepo: make(map[string]int)}
	var admission CrossRepoIncomingAdmission
	if cr == nil || cr.graph == nil || len(resolutionFiles) == 0 && len(edgeSourceFiles) == 0 && len(definitionFiles) == 0 {
		return stats, admission
	}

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
		if maxWait > 0 && stats != nil && stats.WriteRefused && cr.logger != nil {
			cr.logger.Info("cross-repo resolver: bounded incremental pass deferred under contention")
		}
	}()
	retryOpts := cr.retryOptsForFilesLocked(resolutionFiles, edgeSourceFiles, definitionFiles)
	allowedRepoint := cr.allowedRepointFuncForOptsLocked(retryOpts)
	var drainRefused bool
	bridge := cr.beginRetryBridgeLocked(retryOpts, func() bool {
		return (stats != nil && stats.WriteRefused) || drainRefused
	})
	defer bridge.finish()
	if observe != nil {
		observe(started, acquired)
	}

	if len(resolutionFiles) > 0 {
		frontier := collectIncrementalFileFrontier(cr.graph, resolutionFiles, nil)
		admission = CrossRepoIncomingAdmission{
			IncomingSourceAdmission: frontier.incomingAdmission,
			Refusal:                 frontier.incomingRefusal,
		}
		logIncomingAdmissionRefusal(cr.logger, "cross_repo_preparation", len(frontier.stubKeys),
			frontier.incomingAdmission, frontier.incomingRefusal)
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
			stats = cr.resolveScopedLocked(pending)
			if stats.WriteRefused {
				return stats, admission
			}
		}
	}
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
		return stats, admission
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
		if flushed, ok := cr.placeholderSrcIdx.flushMatchingDirectApplied(
			cr.graph,
			func(rp graph.PlaceholderRepoint) bool {
				_, ok := frontierSet[rp.FilePath]
				return ok
			},
			cr.passReindexMaxWait,
		); !ok {
			stats.WriteRefused = true
			return stats, admission
		} else if flushed > 0 {
			stats.mutated = true
		}
	}

	// Step 3: Opportunistic bounded non-frontier same-repo drain under isolated
	// local drainRefused (50ms fast-fail) so unrelated backlog never fails this save.
	if cr.drainNonFrontierRepointsLocked(allowedRepoint, &drainRefused) > 0 {
		stats.mutated = true
	}
	return stats, admission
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
