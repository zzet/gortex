package mcp

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/runtimeactivity"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

const analysisGenerationFormatVersion uint32 = 1

const (
	analysisGenerationWriteChunk = 1000
	analysisGenerationPruneBatch = 1000
	analysisGenerationPruneKeep  = 2
)

const analysisGenerationPruneMaxIdlePasses = 3

// viewGenerationScoped is the store-side generation axis, narrowed to the one
// method this package needs. Declared here rather than imported so a graph
// that is not a SQLite store (the in-memory fixtures) simply fails the type
// assertion and keeps the base-generation behaviour it always had.
type viewGenerationScoped interface {
	ViewGeneration() int64
}

// analysisViewGeneration reports the payload view generation the analysis
// passes actually read. populateAnalysisLocked walks s.graph
// (analysis_persistence.go: `analysisGraph := s.graph`), so that handle — not
// the indexer's base handle — names the corpus a cached analysis describes.
// A graph with no generation axis reads as the base corpus, generation 0.
func (s *Server) analysisViewGeneration() int64 {
	if scoped, ok := s.graph.(viewGenerationScoped); ok {
		return scoped.ViewGeneration()
	}
	return 0
}

// analysisGenerationStore returns the backend handle pinned to the generation
// the analysis is computed over.
//
// backendStore() hands back the indexer's own handle, which is the base corpus.
// When the server is serving a routed view, s.graph is a different generation,
// and persisting through the base handle stamps the cache with a generation
// the analysis was never computed over — a collision the mutation revision
// cannot catch, because it is one coarse process-local counter shared by every
// generation handle (store_sqlite/analysis_generation_state.go).
//
// When the two already agree — every non-routed deployment and every test
// fixture — the backend is returned unchanged, so this is a no-op there.
//
// WIRING STATUS: seam only. No production path can currently make the two
// disagree. serverstack.NewSharedServer opens ONE backend handle and hands the
// same object to indexer.New and to gortexmcp.NewServer, so s.graph,
// s.indexer.Graph() and the base store are one and the same and viewGen is 0 on
// all three; the other NewServer callers (cmd/gortex/eval_server.go,
// cmd/gortex/eval_recall.go, bench/daemon-latency) pass the same pair. Every
// analysis is therefore still written and read at view_gen 0 in production
// today, and this selector short-circuits on the equality below. The divergence
// it corrects is constructed by hand in analysis_generation_test.go via
// store.AtGeneration. Routing a request view onto a non-base payload
// generation is not implemented yet; until it is, "routed analysis caching
// works end to end" would be an over-read of this function.
func (s *Server) analysisGenerationStore() graph.Store {
	backend := s.backendStore()
	scoped, ok := backend.(*store_sqlite.Store)
	if !ok {
		return backend
	}
	target := scoped
	if viewGen := s.analysisViewGeneration(); viewGen != scoped.ViewGeneration() {
		if pinned := scoped.AtGeneration(viewGen); pinned != nil {
			target = pinned
		}
	}
	return s.viewScopedAnalysisHandle(target)
}

// viewScopedAnalysisHandle is target's view-scoped analysis handle
// (store_sqlite.ViewScopedAnalysis): its analysis revision, the gate every
// publication and the no-op rule check, moves only on writes to the analysed
// view and to the base it composes over. A worktree edit writes its own
// derived generation, so it neither stales the installed snapshot nor
// supersedes a pass in flight. The handle is kept for the last target, so the
// per-request answer path does not copy the store handle each time.
func (s *Server) viewScopedAnalysisHandle(target *store_sqlite.Store) *store_sqlite.Store {
	if memo := s.analysisScopedHandle.Load(); memo != nil && memo.source == target {
		return memo.scoped
	}
	scoped := target.ViewScopedAnalysis()
	s.analysisScopedHandle.Store(&analysisScopedHandleMemo{source: target, scoped: scoped})
	return scoped
}

type analysisScopedHandleMemo struct {
	source, scoped *store_sqlite.Store
}

func (s *Server) analysisGenerationBackends() (graph.AnalysisGenerationStore, graph.AnalysisQueryStore) {
	backend := s.analysisGenerationStore()
	writer, _ := backend.(graph.AnalysisGenerationStore)
	query, _ := backend.(graph.AnalysisQueryStore)
	return writer, query
}

type analysisGenerationInput struct {
	header         graph.AnalysisGenerationHeader
	adjacency      analysis.AdjacencyPersistenceSnapshot
	communities    []graph.AnalysisCommunitySummary
	processes      []graph.AnalysisProcessSummary
	processSteps   map[string][]graph.AnalysisProcessStep
	concepts       []graph.AnalysisConcept
	conceptRelated map[string][]string
}

// normalizePersistedAnalysis gives cold and lazy materializations the same
// deterministic collection order. Community membership has no semantic order,
// while process Steps deliberately retain their call-tree preorder.
func normalizePersistedAnalysis(candidate *persistedAnalysis) {
	if candidate == nil {
		return
	}
	if candidate.communities != nil {
		for i := range candidate.communities.Communities {
			sort.Strings(candidate.communities.Communities[i].Members)
			sort.Strings(candidate.communities.Communities[i].Files)
		}
		sort.Slice(candidate.communities.Communities, func(i, j int) bool {
			return candidate.communities.Communities[i].ID < candidate.communities.Communities[j].ID
		})
	}
	if candidate.processes != nil {
		for i := range candidate.processes.Processes {
			sort.Strings(candidate.processes.Processes[i].Files)
		}
		sort.Slice(candidate.processes.Processes, func(i, j int) bool {
			return candidate.processes.Processes[i].ID < candidate.processes.Processes[j].ID
		})
		for nodeID := range candidate.processes.NodeToProcs {
			sort.Strings(candidate.processes.NodeToProcs[nodeID])
		}
	}
}

// sanitizeAnalysisFiles drops empty and duplicate paths from a community /
// process file list and returns it sorted.
//
// Communities and processes are keyed on nodes, and a node need not have a
// file: synthetic, external, and stub nodes carry an empty FilePath, and two
// nodes routinely share one. The store validates these lists as non-empty and
// unique and rejects the entire generation on the first violation, so an
// unfiltered list makes every analysis save fail — which silently costs both
// the warm-start cache and the header-only residency the save enables.
func sanitizeAnalysisFiles(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, file := range in {
		if file == "" {
			continue
		}
		if _, duplicate := seen[file]; duplicate {
			continue
		}
		seen[file] = struct{}{}
		out = append(out, file)
	}
	sort.Strings(out)
	return out
}

func prepareAnalysisGeneration(candidate persistedAnalysis, revision uint64) (analysisGenerationInput, error) {
	normalizePersistedAnalysis(&candidate)
	if candidate.communities == nil || candidate.leiden == nil || candidate.processes == nil ||
		candidate.pageRank == nil || candidate.adjacency == nil || candidate.autoConcepts == nil || candidate.hits == nil {
		return analysisGenerationInput{}, fmt.Errorf("analysis generation: incomplete candidate")
	}

	adjacency := candidate.adjacency.PersistenceSnapshot()
	communities := make([]graph.AnalysisCommunitySummary, 0, len(candidate.communities.Communities))
	for _, community := range candidate.communities.Communities {
		files := sanitizeAnalysisFiles(community.Files)
		communities = append(communities, graph.AnalysisCommunitySummary{
			ID: community.ID, Label: community.Label, Hub: community.Hub, ParentID: community.ParentID,
			Size: community.Size, Cohesion: community.Cohesion, Files: files,
		})
	}
	sort.Slice(communities, func(i, j int) bool { return communities[i].ID < communities[j].ID })

	// A process step can point at a node this generation does not carry:
	// BuildAdjacencySnapshot deliberately skips unresolved and dangling
	// endpoints to keep its dense index consistent, so analysis_nodes has no
	// row for them while DiscoverProcesses still walks them. The step insert
	// resolves node_rowid through analysis_nodes and rejects the generation
	// when it finds none. Drop those steps here, renumber the survivors so
	// ordinals stay contiguous, and report the surviving count as StepCount —
	// the store validates step_count against the persisted step rows.
	generationNodes := make(map[string]struct{}, len(adjacency.IDs))
	for _, nodeID := range adjacency.IDs {
		generationNodes[nodeID] = struct{}{}
	}
	processSteps := make(map[string][]graph.AnalysisProcessStep, len(candidate.processes.Processes))
	processes := make([]graph.AnalysisProcessSummary, 0, len(candidate.processes.Processes))
	for _, process := range candidate.processes.Processes {
		files := sanitizeAnalysisFiles(process.Files)
		steps := make([]graph.AnalysisProcessStep, 0, len(process.Steps))
		for _, step := range process.Steps {
			if _, known := generationNodes[step.ID]; !known {
				continue
			}
			steps = append(steps, graph.AnalysisProcessStep{
				ProcessID: process.ID, NodeID: step.ID, Ordinal: len(steps), Depth: step.Depth,
			})
		}
		processSteps[process.ID] = steps
		processes = append(processes, graph.AnalysisProcessSummary{
			ID: process.ID, Name: process.Name, EntryPoint: process.EntryPoint,
			StepCount: len(steps), Score: process.Score, Truncated: process.Truncated, Files: files,
		})
	}
	sort.Slice(processes, func(i, j int) bool { return processes[i].ID < processes[j].ID })

	conceptSnapshot := candidate.autoConcepts.PersistenceSnapshot()
	conceptSet := make(map[string]bool, len(conceptSnapshot.Vocab)+len(conceptSnapshot.Related))
	for _, token := range conceptSnapshot.Vocab {
		conceptSet[token] = true
	}
	for token, related := range conceptSnapshot.Related {
		if _, ok := conceptSet[token]; !ok {
			conceptSet[token] = false
		}
		for _, sibling := range related {
			if _, ok := conceptSet[sibling]; !ok {
				conceptSet[sibling] = false
			}
		}
	}
	conceptTokens := make([]string, 0, len(conceptSet))
	for token := range conceptSet {
		conceptTokens = append(conceptTokens, token)
	}
	sort.Strings(conceptTokens)
	concepts := make([]graph.AnalysisConcept, 0, len(conceptTokens))
	for _, token := range conceptTokens {
		concepts = append(concepts, graph.AnalysisConcept{Token: token, InVocabulary: conceptSet[token]})
	}

	return analysisGenerationInput{
		header: graph.AnalysisGenerationHeader{
			FormatVersion: analysisGenerationFormatVersion,
			GraphRevision: revision,
			CreatedAtUnix: time.Now().Unix(),
			NodeCount:     len(adjacency.IDs), CommunityCount: len(communities),
			ProcessCount: len(processes), ConceptCount: len(concepts),
			PageRankMax: candidate.pageRank.Max, AuthorityMax: candidate.hits.MaxAuth,
			HubMax: candidate.hits.MaxHub, Modularity: candidate.communities.Modularity,
			ProcessesTruncated:        candidate.processes.Truncated,
			ProcessesTruncationReason: candidate.processes.TruncationReason,
		},
		adjacency: adjacency, communities: communities, processes: processes, processSteps: processSteps,
		concepts: concepts, conceptRelated: conceptSnapshot.Related,
	}, nil
}

// Context checks prevent new chunks/publication after cancellation. An
// already-admitted physical legacy write still runs to completion and remains
// owned; this is not a claim of a context-bounded SQLite transaction.
func persistAnalysisGenerationContext(
	ctx context.Context, writer graph.AnalysisGenerationStore,
	expectedRevision uint64, candidate persistedAnalysis,
) (header graph.AnalysisGenerationHeader, accepted bool, err error) {
	if err := ctx.Err(); err != nil {
		return header, false, err
	}
	writer = bindAnalysisWriteContext(writer, ctx)
	input, err := prepareAnalysisGeneration(candidate, expectedRevision)
	if err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	generationID, accepted, err := writer.BeginAnalysisGeneration(expectedRevision, input.header)
	if err != nil || !accepted {
		return graph.AnalysisGenerationHeader{}, accepted, err
	}
	activated := false
	defer func() {
		if !activated {
			if abortErr := abortAnalysisGeneration(ctx, writer, generationID); abortErr != nil {
				err = errors.Join(err, fmt.Errorf("abort analysis generation: %w", abortErr))
			}
		}
	}()

	// Communities precede nodes because a non-empty node community_id carries
	// an immediate foreign key to the immutable generation's community row.
	for start := 0; start < len(input.communities); start += analysisGenerationWriteChunk {
		end := min(start+analysisGenerationWriteChunk, len(input.communities))
		if err := ctx.Err(); err != nil {
			return graph.AnalysisGenerationHeader{}, false, err
		}
		accepted, err = writer.AppendAnalysisCommunities(expectedRevision, generationID, input.communities[start:end])
		if err != nil || !accepted {
			return graph.AnalysisGenerationHeader{}, accepted, err
		}
	}
	if err := ctx.Err(); err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if accepted, err = writer.SealAnalysisComponent(expectedRevision, generationID, graph.AnalysisComponentCommunities, input.header.CommunityCount); err != nil || !accepted {
		return graph.AnalysisGenerationHeader{}, accepted, err
	}

	for start := 0; start < len(input.adjacency.IDs); start += analysisGenerationWriteChunk {
		end := min(start+analysisGenerationWriteChunk, len(input.adjacency.IDs))
		rows := make([]graph.AnalysisNodeMetric, 0, end-start)
		for _, nodeID := range input.adjacency.IDs[start:end] {
			rows = append(rows, graph.AnalysisNodeMetric{
				NodeID: nodeID, CommunityID: candidate.communities.NodeToComm[nodeID],
				PageRank: candidate.pageRank.Scores[nodeID], Authority: candidate.hits.Authorities[nodeID],
				Hub: candidate.hits.Hubs[nodeID],
			})
		}
		if err := ctx.Err(); err != nil {
			return graph.AnalysisGenerationHeader{}, false, err
		}
		accepted, err = writer.AppendAnalysisNodes(expectedRevision, generationID, rows)
		if err != nil || !accepted {
			return graph.AnalysisGenerationHeader{}, accepted, err
		}
	}
	if err := ctx.Err(); err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if accepted, err = writer.SealAnalysisComponent(expectedRevision, generationID, graph.AnalysisComponentNodes, input.header.NodeCount); err != nil || !accepted {
		return graph.AnalysisGenerationHeader{}, accepted, err
	}

	for start := 0; start < len(input.processes); start += analysisGenerationWriteChunk {
		end := min(start+analysisGenerationWriteChunk, len(input.processes))
		if err := ctx.Err(); err != nil {
			return graph.AnalysisGenerationHeader{}, false, err
		}
		accepted, err = writer.AppendAnalysisProcesses(expectedRevision, generationID, input.processes[start:end], nil)
		if err != nil || !accepted {
			return graph.AnalysisGenerationHeader{}, accepted, err
		}
	}
	for _, process := range input.processes {
		steps := input.processSteps[process.ID]
		for start := 0; start < len(steps); start += analysisGenerationWriteChunk {
			end := min(start+analysisGenerationWriteChunk, len(steps))
			if err := ctx.Err(); err != nil {
				return graph.AnalysisGenerationHeader{}, false, err
			}
			accepted, err = writer.AppendAnalysisProcesses(expectedRevision, generationID, nil, steps[start:end])
			if err != nil || !accepted {
				return graph.AnalysisGenerationHeader{}, accepted, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if accepted, err = writer.SealAnalysisComponent(expectedRevision, generationID, graph.AnalysisComponentProcesses, input.header.ProcessCount); err != nil || !accepted {
		return graph.AnalysisGenerationHeader{}, accepted, err
	}

	for start := 0; start < len(input.concepts); start += analysisGenerationWriteChunk {
		end := min(start+analysisGenerationWriteChunk, len(input.concepts))
		if err := ctx.Err(); err != nil {
			return graph.AnalysisGenerationHeader{}, false, err
		}
		accepted, err = writer.AppendAnalysisConcepts(expectedRevision, generationID, input.concepts[start:end], nil)
		if err != nil || !accepted {
			return graph.AnalysisGenerationHeader{}, accepted, err
		}
	}
	conceptTokens := make([]string, 0, len(input.conceptRelated))
	for token := range input.conceptRelated {
		conceptTokens = append(conceptTokens, token)
	}
	sort.Strings(conceptTokens)
	relations := make([]graph.AnalysisConceptRelation, 0, analysisGenerationWriteChunk)
	flushRelations := func() (bool, error) {
		if len(relations) == 0 {
			return true, nil
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		ok, flushErr := writer.AppendAnalysisConcepts(expectedRevision, generationID, nil, relations)
		relations = relations[:0]
		return ok, flushErr
	}
	for _, token := range conceptTokens {
		for rank, sibling := range input.conceptRelated[token] {
			relations = append(relations, graph.AnalysisConceptRelation{Token: token, RelatedToken: sibling, Rank: rank})
			if len(relations) == cap(relations) {
				accepted, err = flushRelations()
				if err != nil || !accepted {
					return graph.AnalysisGenerationHeader{}, accepted, err
				}
			}
		}
	}
	if accepted, err = flushRelations(); err != nil || !accepted {
		return graph.AnalysisGenerationHeader{}, accepted, err
	}
	if err := ctx.Err(); err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if accepted, err = writer.SealAnalysisComponent(expectedRevision, generationID, graph.AnalysisComponentConcepts, input.header.ConceptCount); err != nil || !accepted {
		return graph.AnalysisGenerationHeader{}, accepted, err
	}

	adjacencyPayload, err := encodeAnalysisBlobValue(input.adjacency)
	if err != nil {
		return graph.AnalysisGenerationHeader{}, false, fmt.Errorf("encode adjacency: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if accepted, err = writer.PutAnalysisBlob(expectedRevision, generationID, graph.AnalysisBlob{Component: graph.AnalysisBlobAdjacency, Payload: adjacencyPayload}); err != nil || !accepted {
		return graph.AnalysisGenerationHeader{}, accepted, err
	}
	if err := ctx.Err(); err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if accepted, err = writer.SealAnalysisComponent(expectedRevision, generationID, graph.AnalysisComponentAdjacency, 1); err != nil || !accepted {
		return graph.AnalysisGenerationHeader{}, accepted, err
	}

	leidenPayload, err := encodeAnalysisBlobValue(candidate.leiden.PersistenceSnapshot())
	if err != nil {
		return graph.AnalysisGenerationHeader{}, false, fmt.Errorf("encode Leiden state: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if accepted, err = writer.PutAnalysisBlob(expectedRevision, generationID, graph.AnalysisBlob{Component: graph.AnalysisBlobLeiden, Payload: leidenPayload}); err != nil || !accepted {
		return graph.AnalysisGenerationHeader{}, accepted, err
	}
	if err := ctx.Err(); err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if accepted, err = writer.SealAnalysisComponent(expectedRevision, generationID, graph.AnalysisComponentLeiden, 1); err != nil || !accepted {
		return graph.AnalysisGenerationHeader{}, accepted, err
	}

	if err := ctx.Err(); err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if accepted, err = writer.ActivateAnalysisGeneration(expectedRevision, generationID); err != nil || !accepted {
		return graph.AnalysisGenerationHeader{}, accepted, err
	}
	activated = true
	input.header.GenerationID = generationID
	return input.header, true, nil
}

func (s *Server) scheduleAnalysisGenerationPrune(writer graph.AnalysisGenerationStore) {
	if writer == nil {
		return
	}
	// Record the request before trying the slot, so an owner that is
	// already past its last pass sees it on release and replays it.
	s.analysisPruneRequested.Store(true)
	s.startAnalysisGenerationPrune(writer)
}

// startAnalysisGenerationPrune takes the prune slot and starts its owner.
// It does not record a request: a replay must not mark a replacement owner
// as owing another pass.
func (s *Server) startAnalysisGenerationPrune(writer graph.AnalysisGenerationStore) {
	if !s.analysisPruneScheduled.CompareAndSwap(false, true) {
		return
	}
	maintenanceCtx, done, admitted := s.admitBackground()
	if !admitted {
		s.analysisPruneScheduled.Store(false)
		return
	}
	go func() {
		defer func() {
			s.analysisPruneScheduled.Store(false)
			// A request that arrived after the last pass started found the
			// slot taken. Replay it, or the generation it reported waits for
			// the next analysis run. Scheduling here, before Done, keeps the
			// WaitGroup above zero; a drained server refuses the replay.
			if s.analysisPruneRequested.Load() {
				s.startAnalysisGenerationPrune(writer)
			}
			done()
		}()
		// One owner retains the slot through backoff. Retry timed-out passes
		// while they make progress; after consecutive idle passes, stop until
		// another RunAnalysis schedules a new prune.
		idlePasses := 0
		// Each pass waits for the edit lane and stops if an edit cycle starts.
		for backoff := 30 * time.Second; maintenanceCtx.Err() == nil; backoff = min(backoff*2, 5*time.Minute) {
			// This pass covers every generation reported so far.
			s.analysisPruneRequested.Store(false)
			if !s.waitForQuietEditLaneContext(maintenanceCtx, analysisPruneLaneWait) {
				analysisPruneStoodDown.Add(1)
				return
			}
			ctx, cancel := context.WithTimeout(maintenanceCtx, 30*time.Second)
			stop := s.cancelWhenEditCycleStartsContext(ctx, cancel)
			runtimeactivity.Begin("analysis_generation_gc")
			removed, err := writer.PruneAnalysisGenerations(ctx, analysisGenerationPruneKeep, analysisGenerationPruneBatch)
			runtimeactivity.End("analysis_generation_gc")
			stop()
			timedOut := ctx.Err() == context.DeadlineExceeded
			cancelled := ctx.Err() == context.Canceled
			cancel()
			progressed := timedOut && errors.Is(err, context.DeadlineExceeded) && removed > 0
			if err != nil && s.logger != nil && !cancelled {
				if progressed {
					// A deadline-limited pass that committed rows is the
					// expected shape on a large backlog, not a failure.
					s.logger.Info("mcp: analysis generation prune pass reached its deadline; retrying",
						zap.Int64("removed", removed), zap.Duration("retry_in", backoff))
				} else {
					s.logger.Warn("mcp: analysis generation prune failed", zap.Error(err))
				}
			}
			if !timedOut || !errors.Is(err, context.DeadlineExceeded) {
				return
			}
			if removed > 0 {
				idlePasses = 0
			} else {
				idlePasses++
			}
			if idlePasses >= analysisGenerationPruneMaxIdlePasses {
				if s.logger != nil {
					s.logger.Warn("mcp: analysis generation prune made no progress; stopping until the next analysis run", zap.Int("idle_passes", idlePasses))
				}
				return
			}
			timer := time.NewTimer(backoff)
			select {
			case <-maintenanceCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

// DrainBackground permanently closes admission, then joins every admitted
// analysis, mine, prune, FTS reader and cursor call before backend teardown.
// Cancellation is not physical completion: an already running legacy SQL or
// CPU operation remains owned until it returns. An expired deadline is never proof of quiescence.
func (s *Server) DrainBackground() {
	s.BeginBackgroundClose()
	s.backgroundDrainOnce.Do(func() {
		s.retireSymbolPages()
		s.changes.close()
		s.detectPages.close()
		s.backgroundMaintenance.Wait()
		started := time.Now()
		if s.logger != nil {
			s.logger.Info("mcp: shutdown phase start", zap.String("phase", "health_broadcaster"))
		}
		s.StopHealthBroadcaster()
		if s.logger != nil {
			s.logger.Info("mcp: shutdown phase complete", zap.String("phase", "health_broadcaster"), zap.Duration("elapsed", time.Since(started)))
		}
	})
}

func restoreAdjacencyBlob(payload []byte) (*analysis.AdjacencySnapshot, error) {
	var snapshot analysis.AdjacencyPersistenceSnapshot
	if err := decodeAnalysisBlobValue(payload, &snapshot); err != nil {
		return nil, err
	}
	return analysis.RestoreAdjacencySnapshot(snapshot)
}

func restoreLeidenBlob(payload []byte, edgeIdentityRevision int) (*analysis.LeidenPartitionCache, error) {
	var snapshot analysis.LeidenPartitionSnapshot
	if err := decodeAnalysisBlobValue(payload, &snapshot); err != nil {
		return nil, err
	}
	return analysis.RestoreLeidenPartitionCache(snapshot, edgeIdentityRevision), nil
}

func conceptsFromQuery(result graph.AnalysisConceptQueryResult) *search.AutoConcepts {
	related := make(map[string][]string, len(result.Concepts))
	vocab := make([]string, 0, len(result.Concepts))
	for _, concept := range result.Concepts {
		if concept.InVocabulary {
			vocab = append(vocab, concept.Token)
		}
	}
	for _, relation := range result.Relations {
		related[relation.Token] = append(related[relation.Token], relation.RelatedToken)
	}
	return search.RestoreAutoConcepts(search.AutoConceptsPersistenceSnapshot{Related: related, Vocab: vocab})
}
