package indexer

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/modules"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// A scoped warm reconcile can cover thousands of files after a branch switch,
// but it must not turn into one SQLite transaction/query pipeline per file.
// Keep both retained extraction memory and statement frontiers bounded while
// amortising every graph read/write over a small file group.
const (
	incrementalBatchFiles = 32
	incrementalBatchNodes = 20_000
	incrementalBatchEdges = 80_000
	incrementalBatchBytes = 64 << 20
	deletedBatchFiles     = 128
)

type incrementalBatchStage struct {
	sharedNodes            []*graph.Node
	absPath                string
	mtimeKey               string
	readVersion            fileReadVersion
	rawSHA256              string
	readRepairBlobSHA      string
	relPath                string
	graphPath              string
	legacyIDs              []string
	legacyPath             string
	src                    []byte
	result                 *parser.ExtractionResult
	prepared               *preparedExtraction
	priorNodes             []*graph.Node
	storedGraph            fileDeltaFingerprints
	storedDerived          derivedFingerprints
	probe                  fileDeltaProbe
	resolutionStale        bool
	bindingCallers         []string
	metadataOnly           bool
	npm                    *npmInput
	cargoRoot              bool
	keepCargoMember        bool
	priorRawEdgesCompleted bool
	edgeRefreshes          []graph.EdgeReindex
	abSnap                 *affectedBySnapshot
	deletedReuseKeys       map[reuseKey]struct{}
	importsAdded           bool // read again because it imports an added file (added_importers.go)
	reuse                  map[reuseKey]*reuseVal
	reexportWaits          map[reuseKey]*reuseVal // takePythonReexportWaits: kept apart from reuse
	// pythonReexportLines are, for a reader of a changed re-export read
	// again (pythonReexportRereadDropFor), the lines that spell a name the
	// save parked or woke: it keeps its reuse, but carries no prior binding
	// by position on them (stagePriorBindings).
	pythonReexportLines map[pythonReexportSite]struct{}
	// pythonReexportUnchanged marks such a reader read with the bytes it was
	// indexed with: its open references stay as they were (SetCarryOverFiles).
	pythonReexportUnchanged bool
	priorPending            []*graph.Edge
	priorOpen               []*graph.Edge // open rows before the save, kept when priorPending is dropped
	// rustMount records prior Rust #[path] mount edges observed in this
	// stage's prior out-edges during the capture read.
	rustMount bool
	bytes     int64
	// jsExportDelta caches jsModuleExportDelta for the stage, computed once
	// for the batch hazard guard and the structural commit.
	jsExportDelta         jsModuleDelta
	jsExportDeltaComputed bool
	// addedDeclarations are what the reparse declares more often than the
	// prior body did (rebindIntroducedNames).
	addedDeclarations []declarationKey
}

// jsModuleExportDelta is the stage's exact export delta, computed once.
func (stage *incrementalBatchStage) jsModuleExportDelta() jsModuleDelta {
	if stage == nil {
		return jsModuleDelta{}
	}
	if !stage.jsExportDeltaComputed {
		stage.jsExportDeltaComputed = true
		if stage.result != nil {
			stage.jsExportDelta = jsModuleExportDelta(stage.graphPath, stage.priorNodes, stage.result.Nodes, stage.result.Edges, stage.resolutionStale)
		}
	}
	return stage.jsExportDelta
}

func (stage *incrementalBatchStage) releasePrepared() {
	if stage == nil {
		return
	}
	stage.prepared.release()
	stage.prepared = nil
	stage.src = nil
	stage.result = nil
}

type fileReadReceipt struct {
	absPath     string
	mtimeKey    string
	readVersion fileReadVersion
	// rawSHA256 is the content identity of the bytes read, set only for a
	// build that proves its reads (Indexer.contentProof).
	rawSHA256         string
	readRepairBlobSHA string
	// Only a committed stage can supply publisher proof. Inert validation
	// receipts deliberately leave this false even for identical fresh bytes.
	readRepairApplied bool
}

// repositorySourceEditReads is the exact-file read evidence of one executor
// pass. The caller supplies only the paths of its admitted edits and may use
// these observations only after that execution's output authority accepts.
type repositorySourceEditReads struct {
	owner   *Indexer
	files   map[string]repositorySourceEditRead
	tailErr error
}

type repositorySourceEditRead struct {
	appliedBlob string
	ambiguous   bool
}

func (r *repositorySourceEditReads) wants(owner *Indexer, path string) bool {
	if r == nil || r.owner != owner {
		return false
	}
	_, wanted := r.files[path]
	return wanted
}

func (r *repositorySourceEditReads) recordApplied(owner *Indexer, path, blob string) {
	if blob == "" || !r.wants(owner, path) {
		return
	}
	current := r.files[path]
	if current.ambiguous || current.appliedBlob == blob {
		return
	}
	if current.appliedBlob != "" {
		r.files[path] = repositorySourceEditRead{ambiguous: true}
		return
	}
	r.files[path] = repositorySourceEditRead{appliedBlob: blob}
}

type incrementalFallback struct {
	filePath      string
	graphPath     string
	priorNodes    []*graph.Node
	storedGraph   fileDeltaFingerprints
	storedDerived derivedFingerprints
	probe         fileDeltaProbe
	probeOK       bool
}

type incrementalPriorView struct {
	nodesByFile            map[string][]*graph.Node
	nodesByID              map[string]*graph.Node
	inByNode               map[string][]*graph.Edge
	outByNode              map[string][]*graph.Edge
	partialParentOutByNode map[string][]*graph.Edge
}

// reindexIncrementalFilesBatched owns the bounded multi-file engine. Normal
// reconciliation retries first-pass failures once. A direct IndexFile request
// can instead stop after a first-pass version race so its historical receipt
// contract remains observable while watcher storms retain retry behaviour.
// A sample-pinned working-tree build (Indexer.versionRaceTearsBuild) skips
// the retry too, for the whole pass, whenever any first-pass path raced a
// save: the attempt is torn, so retrying its other failures gains nothing.
func (idx *Indexer) reindexIncrementalFilesBatched(
	staleFiles, deletedFiles []string,
	markerBatch *reparsePendingEnrichmentBatch,
	surfaceFirstVersionChange bool,
) (DerivedInvalidationPlan, []string, []string, []string) {
	idx.loadFileIndexFailures()
	defer idx.flushFileIndexFailures()
	cargoBefore := idx.cargoPackagesBefore(staleFiles, deletedFiles)
	// Non-deferred resolution finishes inside each chunk and each fallback.
	// Hold PHP override dispatch until every importer of this batch is back,
	// then fan out once.
	if markerBatch == nil || !markerBatch.deferResolverCatchup {
		idx.phpDeletionDispatchOnce = true
		idx.phpDeletionDispatchFiles = nil
		idx.phpDeletionDispatchWriteRefused = false
		defer func() {
			idx.phpDeletionDispatchOnce = false
			// A refused binding write leaves the retry in charge of these
			// files. The deferred catch-up skips dispatch in that case too.
			if idx.phpDeletionDispatchWriteRefused || idx.batchRefusal() != nil {
				idx.phpDeletionDispatchFiles = nil
				idx.phpDeletionDispatchWriteRefused = false
				return
			}
			idx.finishPHPDeletionDispatch()
		}()
	}
	// A deletion's restub and eviction rewrite bindings; a deferred
	// resolution fence lands before the first of them (and before the
	// contract journal below opens). Deletions are rare, so this stays a
	// standalone write rather than folding into the eviction.
	if slices.ContainsFunc(deletedFiles, closureJSTSPath) {
		if err := idx.ensureResolutionFenced(markerBatch); err != nil {
			idx.bindingWriteErr = err
			return DerivedInvalidationPlan{}, nil, deletedFiles, nil
		}
	}
	// Capture persisted ownership before a deletion or structural reparse
	// retires its source edges. Later contract refresh uses this registry to
	// describe removed records and schedule the existing derived frontier.
	// A true no-op batch must not hydrate any contract state.
	if len(deletedFiles) > 0 && idx.contractCoreInputs == nil {
		// Removed constant/type/mount inputs may have same-package users with
		// no import edge. Deleted source cannot provide a new trigger stamp.
		idx.contractDependenciesChanged = true
		idx.contractSharedInputsChanged = true
		idx.ensureIncrementalContractRegistry()
	}
	if journal := idx.contractCoreInputs; journal != nil && len(deletedFiles) > 0 {
		for _, path := range deletedFiles {
			graphPath := idx.prefixPath(idx.relKey(path))
			if err := journal.prepare(journal.ctx, idx, graphPath, "", nil, nil, true); err != nil {
				idx.contractRestatementErr = err
				return DerivedInvalidationPlan{}, nil, deletedFiles, nil
			}
			if err := journal.begin([]string{graphPath}); err != nil {
				idx.contractRestatementErr = err
				return DerivedInvalidationPlan{}, nil, deletedFiles, nil
			}
		}
	}
	// The importers of an added file join the forced files until the batch ends
	// (added_importers.go). So do the readers of a changed Python re-export: a
	// deletion chunk notes them before the pass that reads them, and one that
	// fails returns before it.
	defer func(prior map[string]struct{}) {
		idx.forcedReparse, idx.addedFiles, idx.passMustRead = prior, nil, nil
		idx.addedImporters, idx.addedNodes = nil, nil
		idx.endPythonReexportRereads()
	}(idx.forcedReparse)
	var invalidation DerivedInvalidationPlan
	// The surviving importers of a deleted file are re-derived from source in
	// this batch (deletion_importers.go), read before the eviction removes
	// the in-edges that name them. Only reuse keys claimed by edges into the
	// deleted files are poisoned; unrelated confirmed links survive. A Rust
	// importer that the batch reads for no other reason keeps the proven
	// links main keeps.
	priorBatchPaths := idx.deletionBatchGraphPaths
	idx.deletionBatchGraphPaths = idx.deletionBatchPathSet(staleFiles, deletedFiles)
	defer func() { idx.deletionBatchGraphPaths = priorBatchPaths }()
	if importers, deletedKeys, lineReuse := idx.deletionImporterFiles(deletedFiles, staleFiles); len(importers) > 0 {
		ofTheBatch := make(map[string]struct{}, len(staleFiles))
		for _, path := range staleFiles {
			ofTheBatch[filepath.Clean(path)] = struct{}{}
		}
		staleFiles = appendUniqueSorted(append([]string(nil), staleFiles...), importers...)
		prior := idx.forcedReparse
		forced := make(map[string]struct{}, len(prior)+len(importers))
		for path := range prior {
			forced[path] = struct{}{}
		}
		priorKeys := idx.deletionImporterKeys
		priorLines := idx.deletionImporterLines
		priorImporters := idx.deletionImporters
		priorSaved := idx.savedImporters
		merged := make(map[string]map[reuseKey]struct{}, len(priorKeys)+len(deletedKeys))
		for path, keys := range priorKeys {
			cp := make(map[reuseKey]struct{}, len(keys))
			for k := range keys {
				cp[k] = struct{}{}
			}
			merged[path] = cp
		}
		for path, keys := range deletedKeys {
			dst := merged[path]
			if dst == nil {
				dst = make(map[reuseKey]struct{}, len(keys))
				merged[path] = dst
			}
			for k := range keys {
				dst[k] = struct{}{}
			}
		}
		mergedLines := make(map[string]map[lineReuseKey]*reuseVal, len(priorLines)+len(lineReuse))
		for path, binds := range priorLines {
			mergedLines[path] = binds
		}
		for path, binds := range lineReuse {
			mergedLines[path] = binds
		}
		idx.deletionImporterKeys = merged
		idx.deletionImporterLines = mergedLines
		idx.deletionImporters = make(map[string]struct{}, len(importers))
		idx.savedImporters = make(map[string]struct{})
		for _, path := range importers {
			if _, own := ofTheBatch[path]; own {
				idx.savedImporters[path] = struct{}{}
				continue
			}
			forced[path] = struct{}{}
			idx.deletionImporters[idx.prefixPath(idx.relKey(path))] = struct{}{}
		}
		idx.forcedReparse = forced
		idx.noteDeletionImporterPHP(markerBatch, importers)
		idx.passMustRead = make(map[string]struct{}, len(importers))
		for _, path := range importers {
			idx.passMustRead[path] = struct{}{}
		}
		defer func() {
			idx.forcedReparse, idx.passMustRead = prior, nil
			idx.deletionImporterKeys, idx.deletionImporterLines = priorKeys, priorLines
			idx.deletionImporters, idx.savedImporters = priorImporters, priorSaved
		}()
	}
	// A reference recorded in a file this batch re-derives from source is not
	// parked by the deletion: the reparse re-emits it from the extractor, and
	// a parked copy under the same key would shadow the fresh row.
	if len(deletedFiles) > 0 && len(staleFiles) > 0 {
		idx.deletionReparsePaths = make(map[string]struct{}, len(staleFiles))
		for _, path := range staleFiles {
			idx.deletionReparsePaths[idx.prefixPath(idx.relKey(path))] = struct{}{}
		}
		defer func() { idx.deletionReparsePaths = nil }()
		// A delete-then-add rename evicts the old path here and re-adds its
		// rows under the new path later in this pass: mark that gap
		// (structural_replace_gate.go).
		replaced := make([]string, 0, len(deletedFiles)+len(staleFiles))
		for _, path := range append(append([]string(nil), deletedFiles...), staleFiles...) {
			replaced = append(replaced, idx.prefixPath(idx.relKey(path)))
		}
		replaced = append(replaced, outgoingEndpointFilesOf(idx.graph, viewmetrics.ReplaceWindowSiteRenameBatch, replaced)...)
		endReplace := idx.structuralReplace.begin(replaced...)
		defer endReplace()
	}
	deleteTiming := idx.startReconcilePhase(idx.logger, idx.repoPrefix, "graph_delete",
		zap.Int("deleted_files", len(deletedFiles)))
	defer deleteTiming.abort()
	deletion := markerBatch.publicationStamps().beginPatchLap(patchApply)
	_, _, parked, deletedRenamedCallers, err := idx.evictFilesBatchedWithCallers(deletedFiles, &invalidation, markerBatch, evictForDeletion)
	if err != nil {
		idx.bindingWriteErr = err
		return invalidation, nil, deletedFiles, nil
	}
	idx.rebindParkedCalls(parked, markerBatch)
	deletion.end()
	deleteTiming.complete(nil)
	if (markerBatch == nil || !markerBatch.deferResolverCatchup) && len(deletedRenamedCallers) > 0 {
		defer func() {
			if idx.batchRefusal() != nil || idx.resolver == nil {
				return
			}
			sameRepoRenamed := filterSameRepoPaths(idx.repoPrefix, deletedRenamedCallers)
			if len(sameRepoRenamed) == 0 {
				return
			}
			idx.observeIncrementalCatchup("resolve", sameRepoRenamed)
			renamedStats := idx.resolver.ResolveFilesOutgoing(sameRepoRenamed)
			if renamedStats != nil && renamedStats.WriteRefused {
				idx.phpDeletionDispatchWriteRefused = true
			}
			markerBatch.recordResolveStats(renamedStats)
			idx.observeIncrementalCatchup("dataflow", sameRepoRenamed)
			idx.materializeDataflowParamsForFiles(sameRepoRenamed)
			idx.observeIncrementalCatchup("ref_facts", sameRepoRenamed)
			idx.persistRefFactsForFiles(sameRepoRenamed)
		}()
	}

	passPlan, reparsed, failed, versionChanged := idx.reindexIncrementalStalePass(
		staleFiles, markerBatch, surfaceFirstVersionChange, cargoBefore,
	)
	invalidation.Merge(passPlan)
	if refused := idx.batchRefusal(); refused != nil {
		// The caller fails the pass with this error. The files after the
		// refused chunk were never tried: nothing is wrong with them, they
		// stay stale, and a retry here would only meet the same refusal.
		if len(reparsed) > 0 {
			idx.reparsedThisRun.Store(true)
		}
		idx.logger.Warn("incremental reindex: pass stopped, the remaining files stay stale",
			zap.String("repo", idx.repoPrefix), zap.Int("finished_files", len(staleFiles)-len(failed)),
			zap.Int("remaining_files", len(failed)), zap.Error(refused))
		return invalidation, reparsed, failed, versionChanged
	}
	for _, filePath := range failed {
		idx.logger.Debug("incremental reindex: failed to index file",
			zap.String("file", filePath), zap.Error(idx.fileIndexFailureError(filePath)))
	}
	if len(failed) == 0 {
		if len(reparsed) > 0 {
			idx.reparsedThisRun.Store(true)
		}
		return invalidation, reparsed, nil, nil
	}
	if surfaceFirstVersionChange || (idx.versionRaceTearsBuild && len(versionChanged) > 0) {
		// Direct IndexFile is a single accepted-read operation. Do not let a
		// retry hide any first-pass failure; its caller distinguishes an actual
		// version race from parse/read failures after the complete mutation tail.
		// A sample-pinned working-tree build stops on a version race the same
		// way: the retry would read bytes newer than its sample.
		if len(reparsed) > 0 || len(invalidation.Files) > 0 {
			idx.reparsedThisRun.Store(true)
		}
		return invalidation, reparsed, failed, versionChanged
	}

	if markerBatch != nil && markerBatch.overtaken != nil && len(staleFiles) == 1 && len(failed) == 1 &&
		slices.Equal(failed, versionChanged) && slices.Equal(failed, staleFiles) && markerBatch.overtaken() {
		// The queued newer edit applies this file from its own read. Applying
		// it here too would only hold the lane for the same work twice.
		markerBatch.bodyOvertaken = true
		idx.reparsedThisRun.Store(true)
		invalidation.Files = appendUniqueSorted(invalidation.Files, idx.graphFilePaths(failed)...)
		return invalidation, reparsed, failed, versionChanged
	}

	if len(idx.passUnread) > 0 {
		if len(reparsed) > 0 {
			idx.reparsedThisRun.Store(true)
		}
		return invalidation, reparsed, failed, versionChanged
	}

	var retryPaths, permissionFailed []string
	for _, path := range failed {
		if errors.Is(idx.fileIndexFailureError(path), os.ErrPermission) {
			permissionFailed = append(permissionFailed, path)
		} else {
			retryPaths = append(retryPaths, path)
		}
	}
	retryPlan, retryReparsed, retryFailed, retryVersionChanged := idx.reindexIncrementalStalePass(
		retryPaths, markerBatch, false, idx.cargoPackagesBefore(retryPaths, nil),
	)
	invalidation.Merge(retryPlan)
	reparsed = appendUniqueSorted(reparsed, retryReparsed...)
	versionChanged = appendUniqueSorted(versionChanged, retryVersionChanged...)
	for _, filePath := range retryFailed {
		err := idx.fileIndexFailureError(filePath)
		if errors.Is(err, os.ErrPermission) {
			continue // One aggregate permission warning is emitted for the repo.
		}
		idx.logger.Warn("incremental reindex: file failed after retry",
			zap.String("file", filePath), zap.Error(err))
	}
	if len(reparsed) > 0 {
		idx.reparsedThisRun.Store(true)
	}
	return invalidation, reparsed, appendUniqueSorted(permissionFailed, retryFailed...), versionChanged
}

// batchRefusal is the refusal that stops this incremental batch: a contract
// restatement or input journal the store refused, or a refused binding write.
func (idx *Indexer) batchRefusal() error {
	if idx.contractRestatementErr != nil {
		return idx.contractRestatementErr
	}
	return idx.bindingWriteErr
}

func (idx *Indexer) reindexIncrementalStalePass(
	files []string,
	markerBatch *reparsePendingEnrichmentBatch,
	acceptPreparedSnapshot bool,
	cargoBefore map[string]*graph.Node,
) (DerivedInvalidationPlan, []string, []string, []string) {
	var plan DerivedInvalidationPlan
	var reparsed, failed, versionChanged []string
	var read []string // the files of the pass, also those that a stop has left out
	defer idx.endPythonReexportRereads()
	for start, withImporters := 0, false; ; {
		if idx.passStopped != nil && idx.passStopped() {
			read = append(read, files...)
			files, start = slices.DeleteFunc(slices.Clone(files[start:]), idx.leaveUnread), 0
		}
		if start == len(files) {
			if !withImporters {
				withImporters = true
				more := idx.importersOfAddedFiles(append(read, files...))
				if len(cargoBefore) != 0 {
					more = appendUniqueSorted(more, idx.cargoExampleImporters(cargoBefore)...)
				}
				files = append(files[:start:start], more...)
			}
			// Also after the last round: a file it read can park, too.
			for _, reader := range idx.readersOfPythonReexports() {
				if !slices.Contains(files[start:], reader) {
					files = append(files, reader)
				}
			}
		}
		if start == len(files) {
			break
		}
		if idx.warmupWriteBoundary != nil {
			if err := idx.warmupWriteBoundary(); err != nil {
				idx.contractRestatementErr = err
				return plan, reparsed, append(failed, files[start:]...), versionChanged
			}
		}
		if journal := idx.contractCoreInputs; journal != nil {
			// Nothing can be written once the mutation has ended.
			if err := journal.ctx.Err(); err != nil {
				idx.contractRestatementErr = err
				return plan, reparsed, append(failed, files[start:]...), versionChanged
			}
		}
		end := min(start+incrementalBatchFiles, len(files))
		consumed, chunkPlan, chunkReparsed, chunkFailed, chunkVersionChanged := idx.reindexIncrementalChunk(
			files[start:end], markerBatch, acceptPreparedSnapshot,
		)
		if consumed <= 0 {
			consumed = 1
		}
		start += consumed
		plan.Merge(chunkPlan)
		reparsed = append(reparsed, chunkReparsed...)
		failed = append(failed, chunkFailed...)
		versionChanged = append(versionChanged, chunkVersionChanged...)
		if idx.batchRefusal() != nil {
			// Stop at the refused chunk: a later chunk would commit and then
			// be charged with this chunk's failure.
			failed = append(failed, files[start:]...)
			break
		}
	}
	return plan,
		appendUniqueSorted(nil, reparsed...),
		appendUniqueSorted(nil, failed...),
		appendUniqueSorted(nil, versionChanged...)
}

func (idx *Indexer) reindexIncrementalChunk(
	files []string,
	markerBatch *reparsePendingEnrichmentBatch,
	acceptPreparedSnapshot bool,
) (int, DerivedInvalidationPlan, []string, []string, []string) {
	var plan DerivedInvalidationPlan
	if len(files) == 0 {
		return 0, plan, nil, nil, nil
	}

	graphPaths := make([]string, len(files))
	priorTiming := idx.startReconcilePhase(idx.logger, idx.repoPrefix, "chunk_prior_graph",
		zap.Int("candidate_files", len(files)))
	defer priorTiming.abort()
	for i, filePath := range files {
		graphPaths[i] = idx.prefixPath(idx.relKey(filePath))
	}
	legacyByFile := idx.legacyNodesByPath(graphPaths)
	// A root manifest can own thousands of rows. An inert decision
	// reads only the file stamps. Load the whole frontier before any
	// structural work, including fallbacks and forced reparses.
	var priorByFile map[string][]*graph.Node
	if len(files) == 1 && len(legacyByFile) == 0 && idx.priorFingerprints == nil && idx.config.Coverage.IsEnabled("modules") &&
		(graphPaths[0] == idx.prefixPath("package-lock.json") || graphPaths[0] == idx.prefixPath("Cargo.toml")) {
		if file := idx.graph.GetNode(graphPaths[0]); file != nil && file.Kind == graph.KindFile {
			priorByFile = map[string][]*graph.Node{graphPaths[0]: {file}}
		}
	}
	deferredPrior := priorByFile != nil
	if !deferredPrior {
		priorByFile = idx.graph.GetFileNodesByPaths(graphPaths)
	}
	priorTiming.complete(nil)
	parseTiming := idx.startReconcilePhase(idx.logger, idx.repoPrefix, "chunk_parse",
		zap.Int("candidate_files", len(files)), zap.Bool("includes_admission_wait", true))
	defer parseTiming.abort()
	parse := markerBatch.publicationStamps().beginPatchLap(patchParse)

	stages := make([]*incrementalBatchStage, 0, len(files))
	// Each staged result carries the tree-sitter tree its extraction
	// produced — C memory the Go GC cannot reclaim. Nothing downstream
	// of staging reads the tree (the commit works off Nodes/Edges), so
	// release the batch's trees on every exit, committed or not.
	defer func() {
		for _, stage := range stages {
			stage.releasePrepared()
		}
	}()
	fallbacks := make([]incrementalFallback, 0)
	receipts := make([]fileReadReceipt, 0, len(files))
	// inertMeta holds, by path, the metadata row of an inert file's saved
	// bytes: its graph rows stand, but the row must describe the new bytes.
	inertMeta := make(map[string]graph.FileMetaRow)
	nodeCount, edgeCount := 0, 0
	var retainedBytes int64
	var readFailed []string
	var priorFingerprintTime time.Duration
	consumed := 0
	for i, filePath := range files {
		if idx.leaveUnread(filePath) {
			consumed++
			continue
		}
		graphPath := graphPaths[i]
		priorNodes := priorByFile[graphPath]
		nativePath := idx.legacyFilePath(graphPath)
		priorNodes, legacyIDs, legacyPath := mergeLegacyFilePrior(nativePath, priorNodes, legacyByFile[nativePath])
		storedGraph := storedExtractionGraphFingerprints(priorNodes)
		storedDerived := storedDerivedFingerprints(priorNodes)
		if len(priorNodes) == 0 {
			idx.addedFiles = append(idx.addedFiles, graphPath)
		}
		// A prior row stamped before derived fingerprints existed is given
		// its content's fingerprints when a source for them is installed
		// (edit_delta_prior_fingerprints.go), instead of invalidating every
		// derived family.
		fingerprintStarted := time.Now()
		if idx.priorFingerprints != nil && !storedDerived.complete() && derivedFingerprintSideExists(priorNodes) {
			if g, d, ok := idx.priorFingerprints(filePath, priorNodes); ok {
				if storedGraph == (fileDeltaFingerprints{}) {
					storedGraph = g
				}
				storedDerived = d
			}
		} else if idx.priorFingerprints != nil && storedDerived.complete() && storedDerived.hierarchy == "" {
			// A row stamped before the hierarchy fingerprint existed takes
			// it from the same content source, when that content is the
			// rows' own parse (priorFingerprints checks it).
			if _, d, ok := idx.priorFingerprints(filePath, priorNodes); ok && d.declarations == storedDerived.declarations {
				storedDerived.hierarchy = d.hierarchy
			}
		}
		priorFingerprintTime += time.Since(fingerprintStarted)
		// Once this chunk retains a prepared result, never block while
		// asking the shared budget for another. Admission pressure flushes
		// the partial chunk and retries this file in the next chunk; this
		// prevents repositories from each holding a partial batch while all
		// wait for capacity owned by the others.
		var repair *ReadRepairObservation
		var edits *repositorySourceEditReads
		if markerBatch != nil {
			repair = markerBatch.readRepair
			edits = markerBatch.sourceEditReads
		}
		var probe fileDeltaProbe
		probeOK := false
		if markerBatch != nil {
			probe, probeOK = markerBatch.pointPreparation.takeProbe(idx, filePath, markerBatch.relationsReadFrontier())
		}
		admissionBusy := false
		if !probeOK {
			probe, probeOK, admissionBusy = idx.prepareFileDeltaWithPointAdmissionObserved(filePath, len(stages) > 0, repair, nil, edits, markerBatch.relationsReadFrontier())
		}
		if admissionBusy {
			break
		}
		consumed++

		// An importer of a deleted file is re-derived from source as a
		// structural stage whatever its fingerprints say
		// (deletion_importers.go).
		forced := idx.forceReparse(filePath) || len(legacyIDs) > 0
		// Parser fingerprints can omit dependency versions. Retain the inert path
		// when the stored content hash proves the manifest bytes are identical.
		rootManifest := idx.config.Coverage.IsEnabled("modules") && (idx.isRootModuleManifest(filePath) || idx.isRootWorkspaceManifest(filePath))
		resolutionStale := idx.inputsStaleForFile(idx.relKey(filePath)) || importsAffectBinding(graphPath) && probeOK && importSurfaceChanged(storedDerived, probe.derived)
		inert := !resolutionStale && probeOK && storedGraph.semantic != "" &&
			probe.fingerprints.semantic == storedGraph.semantic &&
			probe.fingerprints.metadata == storedGraph.metadata &&
			unchangedProbeContractInputs(priorNodes, probe)
		var npm *npmInput
		manifestReuse := false
		if rootManifest && !forced && probeOK && !resolutionStale {
			if len(files) == 1 && graphPath == idx.prefixPath("Cargo.toml") {
				manifestReuse = idx.unchangedCargoManifest(filePath, priorNodes)
			} else if inert || npmManifest(idx.relKey(filePath)) {
				npm, manifestReuse = idx.inertManifest(filePath, graphPath)
			}
			inert = inert && manifestReuse
		}
		if idx.contractCoreInputs == nil && forced && inert && idx.inertReparsed != nil &&
			!idx.forceReparseDropsResolutions(filePath) && !idx.isDeletionImporter(filePath) &&
			!idx.importsDeleted(filePath) {
			// The delta's change set is re-derived whatever its
			// fingerprints say; an inert one has its prior rows restated
			// after the passes (edit_delta.go).
			idx.inertReparsed[graphPath] = struct{}{}
		}
		if !forced && inert && idx.contractCoreInputs != nil {
			prepared, ok := idx.takePreparedSnapshot(filePath)
			if !ok || prepared == nil || prepared.result == nil {
				prepared.release()
				inert = false
			} else {
				idx.applyRepoPrefix(prepared.result.Nodes, prepared.result.Edges)
				inputErr := idx.contractCoreInputs.prepare(idx.contractCoreInputs.ctx, idx, graphPath, prepared.lang, prepared.src, prepared.result, false)
				if inputErr == nil {
					inputErr = idx.contractCoreInputs.begin([]string{graphPath})
				}
				if row, ok := idx.prepareFileMeta(prepared.relPath, prepared.src, prepared.result); ok && inputErr == nil {
					inertMeta[filePath] = row
				}
				prepared.release()
				if inputErr != nil {
					idx.noteFileIndexFailure(filePath, inputErr)
					readFailed = append(readFailed, filePath)
					continue
				}
			}
		}
		if !forced && inert {
			if npm != nil {
				// Only manifest attribution changed. The source import and
				// framework binding rows are still current.
				if err := idx.applyNPMChange(npm); err != nil {
					idx.discardPreparedExtraction(filePath)
					delete(inertMeta, filePath)
					idx.noteFileIndexFailure(filePath, err)
					readFailed = append(readFailed, filePath)
					continue
				}
			}
			if _, kept := inertMeta[filePath]; !kept {
				if prepared, ok := idx.takePreparedSnapshot(filePath); ok {
					if row, ok := idx.prepareFileMeta(prepared.relPath, prepared.src, prepared.result); ok {
						inertMeta[filePath] = row
					}
					prepared.release()
				}
			}
			// Both branches took the prepared extraction; this only guards a
			// path that did not.
			idx.discardPreparedExtraction(filePath)
			receipts = append(receipts, fileReadReceipt{
				absPath: filePath, mtimeKey: idx.relKey(filePath), readVersion: probe.readVersion,
				rawSHA256:         probe.rawSHA256,
				readRepairBlobSHA: probe.readRepairBlobSHA,
			})
			plan.InertFiles++
			continue
		}

		if deferredPrior {
			priorNodes = idx.graph.GetFileNodes(graphPath)
		}
		if !probeOK {
			if probe.readErr != nil {
				idx.noteFileIndexFailure(filePath, probe.readErr)
				idx.stageContractFailureEnvelope(filePath, probe.readErr)
				readFailed = append(readFailed, filePath)
				continue
			}
			fallbacks = append(fallbacks, incrementalFallback{
				filePath: filePath, graphPath: graphPath, priorNodes: priorNodes,
				storedGraph: storedGraph, storedDerived: storedDerived,
			})
			continue
		}
		var prepared *preparedExtraction
		var ok bool
		if acceptPreparedSnapshot {
			prepared, ok = idx.takePreparedSnapshot(filePath)
		} else {
			prepared, ok = idx.takePreparedRefresh(filePath, markerBatch.relationsReadFrontier())
		}
		if !ok || prepared == nil || prepared.result == nil {
			prepared.release()
			fallbacks = append(fallbacks, incrementalFallback{
				filePath: filePath, graphPath: graphPath, priorNodes: priorNodes,
				storedGraph: storedGraph, storedDerived: storedDerived,
				probe: probe, probeOK: true,
			})
			continue
		}

		idx.applyRepoPrefix(prepared.result.Nodes, prepared.result.Edges)
		stage := &incrementalBatchStage{
			absPath: filePath, mtimeKey: idx.relKey(filePath),
			readVersion:       prepared.readVersion,
			rawSHA256:         prepared.rawSHA256,
			readRepairBlobSHA: prepared.readRepairBlobSHA,
			relPath:           prepared.relPath, graphPath: graphPath,
			legacyIDs: legacyIDs, legacyPath: legacyPath,
			src: prepared.src, result: prepared.result, prepared: prepared, priorNodes: priorNodes,
			storedGraph: storedGraph, storedDerived: storedDerived, probe: probe,
			resolutionStale:  resolutionStale,
			deletedReuseKeys: idx.deletedImporterReuseKeys(filePath),
			metadataOnly: !rootManifest && !resolutionStale && !forced && storedGraph.semantic != "" &&
				probe.fingerprints.semantic == storedGraph.semantic &&
				unchangedProbeContractInputs(priorNodes, probe),
		}
		if manifestReuse && len(files) == 1 && markerBatch != nil && (npm != nil || prepared.relPath == "Cargo.toml") &&
			storedGraph.semantic != "" && unchangedProbeContractInputs(priorNodes, probe) {
			stage.npm = npm
			stage.cargoRoot = prepared.relPath == "Cargo.toml"
			stage.metadataOnly = probe.fingerprints.semantic == storedGraph.semantic ||
				prepared.relPath == "package.json" && onlyPackageSearchChanged(stage)
		}
		// Capture completion authority BEFORE commitIncrementalStages opens
		// the next pending receipt. Absence/errors preserve the old path.
		if stage.metadataOnly && unchangedRawEdgesAndSpans(priorNodes, stage.result.Nodes) {
			stage.priorRawEdgesCompleted = idx.rawEdgesPriorCompleted(graphPath, priorNodes)
		}
		stage.bytes = estimateParseGraphBytes(stage.result.Nodes, stage.result.Edges) + int64(len(stage.src))
		stages = append(stages, stage)
		nodeCount += len(stage.result.Nodes)
		edgeCount += len(stage.result.Edges)
		retainedBytes += stage.bytes
		if len(stages) >= incrementalBatchFiles || nodeCount >= incrementalBatchNodes ||
			edgeCount >= incrementalBatchEdges || retainedBytes >= incrementalBatchBytes {
			break
		}
	}

	parse.end()
	parseTiming.complete(nil, zap.Int("consumed_files", consumed), zap.Int("staged_files", len(stages)),
		zap.Int("inert_files", plan.InertFiles), zap.Int("read_failed_files", len(readFailed)),
		zap.Int("fallback_files", len(fallbacks)), zap.Int("nodes", nodeCount), zap.Int("edges", edgeCount),
		zap.Duration("prior_fingerprints", priorFingerprintTime))
	var publication *reconcilePublication
	if markerBatch != nil {
		publication = markerBatch.reconcilePublication
	}
	if publication != nil {
		publication.captureChunk(graphPaths[:consumed], stages, inertMeta, fallbacks)
	}
	if len(stages) > 0 {
		plan.Merge(idx.commitIncrementalStages(stages, markerBatch))
		if refused := idx.batchRefusal(); refused != nil {
			for _, stage := range stages {
				idx.noteFileIndexFailure(stage.absPath, refused)
				readFailed = append(readFailed, stage.absPath)
			}
			// The chunk's fallbacks were consumed too; they stay stale for the
			// next pass. A store refusal is not a content failure, so no
			// failure envelope is staged for them.
			readFailed = idx.refuseFallbacks(fallbacks, refused, readFailed)
			return consumed, plan, nil, readFailed, nil
		}
		for _, stage := range stages {
			receipts = append(receipts, fileReadReceipt{
				absPath: stage.absPath, mtimeKey: stage.mtimeKey, readVersion: stage.readVersion,
				rawSHA256:         stage.rawSHA256,
				readRepairBlobSHA: stage.readRepairBlobSHA,
				readRepairApplied: true,
			})
		}
		// Commit no longer reads the staged source, result, or tree. Return
		// their shared admission capacity before fallback work or receipt
		// validation can wait behind another repository.
		for _, stage := range stages {
			stage.releasePrepared()
		}
	}
	receiptTiming := idx.startReconcilePhase(idx.logger, idx.repoPrefix, "chunk_receipts",
		zap.Int("receipts", len(receipts)))
	defer receiptTiming.abort()
	mtimes := markerBatch.publicationStamps().beginPatchLap(patchMtimes)
	// As a staged file's row is written before its read is recorded, so is
	// an inert one's: a read the file has since moved past is not recorded.
	// Its row then describes bytes no longer on disk, which every reader
	// that gates on the mtime rejects first, and the next read writes the
	// row again. A row that could not be written leaves its read unrecorded
	// and the file failed, so it stays stale and is retried.
	if unwritten, err := idx.persistInertFileMeta(inertMeta); err != nil {
		receipts = withoutReceipts(receipts, unwritten)
		for _, filePath := range unwritten {
			idx.noteFileIndexFailure(filePath, err)
			readFailed = append(readFailed, filePath)
		}
	}
	if markerBatch != nil && markerBatch.overtaken != nil && len(receipts) == 1 && markerBatch.readsBody(receipts[0].absPath) {
		markerBatch.bodyRead = receipts[0].readVersion
	}
	freshPaths, stalePaths := idx.recordFileReadVersionsBatched(receipts)
	mtimes.end()
	receiptTiming.complete(nil, zap.Int("fresh_files", len(freshPaths)), zap.Int("stale_files", len(stalePaths)))
	freshSet := make(map[string]struct{}, len(freshPaths))
	for _, filePath := range freshPaths {
		freshSet[filePath] = struct{}{}
		if publication != nil {
			if change := publication.files[filePath]; change != nil {
				change.applied = true
				_, change.inert = inertMeta[filePath]
			}
		}
	}
	if markerBatch != nil && (markerBatch.readRepair != nil || markerBatch.sourceEditReads != nil) {
		for _, receipt := range receipts {
			if _, fresh := freshSet[receipt.absPath]; !fresh || receipt.readRepairBlobSHA == "" || !receipt.readRepairApplied {
				continue
			}
			path := idx.relKey(receipt.absPath)
			if markerBatch.readRepair != nil {
				markerBatch.readRepair.acceptFreshBlob(path, receipt.readRepairBlobSHA, true)
			}
			markerBatch.sourceEditReads.recordApplied(idx, path, receipt.readRepairBlobSHA)
		}
	}

	var reparsed []string
	failed := append(readFailed, stalePaths...)
	var versionChanged []string
	for _, path := range failed {
		if errors.Is(idx.fileIndexFailureError(path), errFileVersionChanged) {
			versionChanged = append(versionChanged, path)
		}
	}
	var fallbackTiming *reconcilePhaseTiming
	if len(fallbacks) > 0 {
		// indexFile observes successful extraction/commit/search boundaries.
		// Its unknown, skipped and failed exits retain incomplete evidence.
		fallbackTiming = idx.startReconcilePhase(idx.logger, idx.repoPrefix, "chunk_fallback_parse_apply",
			zap.Int("files", len(fallbacks)))
		defer fallbackTiming.abort()
	}
	failedBeforeFallback := len(failed)
	for i, fallback := range fallbacks {
		if idx.leaveUnread(fallback.filePath) {
			idx.discardPreparedExtraction(fallback.filePath)
			continue
		}
		if idx.contractCoreInputs == nil {
			idx.ensureIncrementalContractRegistry()
		}
		err := idx.reindexIncrementalFallback(fallback, markerBatch, &plan)
		if refused := idx.batchRefusal(); refused != nil && (err != nil || idx.bindingWriteErr != nil) {
			// A refused binding write (the deferred resolution fence among
			// them) stops the chunk: every later fallback would meet it.
			failed = idx.refuseFallbacks(fallbacks[i:], refused, failed)
			break
		}
		if err != nil {
			idx.noteFileIndexFailure(fallback.filePath, err)
			idx.stageContractFailureEnvelope(fallback.filePath, err)
			idx.discardPreparedExtraction(fallback.filePath)
			failed = append(failed, fallback.filePath)
			if errors.Is(err, errFileVersionChanged) {
				versionChanged = append(versionChanged, fallback.filePath)
			}
			continue
		}
		idx.noteFileIndexFailure(fallback.filePath, nil)
		if publication != nil {
			publication.applied(fallback.filePath)
		}
		reparsed = append(reparsed, fallback.filePath)
	}
	if fallbackTiming != nil {
		// Prior read/receipt failures belong to earlier phases, not fallback.
		fallbackTiming.complete(nil, zap.Int("failed_files", len(failed)-failedBeforeFallback))
	}
	for _, stage := range stages {
		if _, fresh := freshSet[stage.absPath]; fresh && !stage.metadataOnly {
			reparsed = append(reparsed, stage.absPath)
		} else if fresh && publication != nil {
			if change := publication.files[stage.absPath]; change != nil {
				change.metadataOnly = true
			}
		}
	}
	return consumed, plan, reparsed, failed, versionChanged
}

// refuseFallbacks records a store refusal against fallbacks that will not
// run, without a contract failure envelope: their prior receipts stay.
func (idx *Indexer) refuseFallbacks(fallbacks []incrementalFallback, refused error, failed []string) []string {
	for _, fb := range fallbacks {
		idx.noteFileIndexFailure(fb.filePath, refused)
		idx.discardPreparedExtraction(fb.filePath)
		failed = append(failed, fb.filePath)
	}
	return failed
}

func (idx *Indexer) reindexIncrementalFallback(
	fallback incrementalFallback,
	markerBatch *reparsePendingEnrichmentBatch,
	plan *DerivedInvalidationPlan,
) error {
	if closureJSTSPath(fallback.graphPath) {
		if err := idx.ensureResolutionFenced(markerBatch); err != nil {
			idx.bindingWriteErr = err
			return err
		}
	}
	plan.ContractBridgeNodeIDs = appendUniqueSorted(
		plan.ContractBridgeNodeIDs,
		contractBridgeNodeIDsForNodes(idx.graph, fallback.priorNodes)...,
	)
	// The refresh can reject the prepared snapshot because the source moved
	// on. The combined fallback has no proof for restating the old graph's
	// inert rows, including when applying its new read fails.
	delete(idx.inertReparsed, fallback.graphPath)
	// Exceptional fallback has no read-bound point coverage; keep the original
	// ticket cap rather than borrowing a previous prepared receipt.
	markerBatch.relationsReadFrontier().invalidate(fallback.filePath)
	resolve := markerBatch == nil || !markerBatch.deferResolverCatchup
	if err := idx.indexFile(fallback.filePath, resolve, markerBatch); err != nil {
		return err
	}
	freshNodes := idx.graph.GetFileNodesByPaths([]string{fallback.graphPath})[fallback.graphPath]
	freshDerived := storedDerivedFingerprints(freshNodes)
	freshGraph := storedExtractionGraphFingerprints(freshNodes)
	semanticChanged := fallback.storedGraph.semantic == "" || freshGraph.semantic == "" ||
		freshGraph.semantic != fallback.storedGraph.semantic
	plan.Merge(derivedPlanForDelta(
		fallback.storedDerived, freshDerived, semanticChanged,
		fallback.graphPath, fallback.priorNodes, freshNodes,
	))
	if markerBatch != nil && markerBatch.rustMount {
		// Recorded by indexFile's prior capture for this fallback.
		plan.rustMount = true
		markerBatch.rustMount = false
	}
	return nil
}

func loadIncrementalPriorView(g graph.Store, stages []*incrementalBatchStage) incrementalPriorView {
	view := incrementalPriorView{
		nodesByFile: make(map[string][]*graph.Node, len(stages)),
		nodesByID:   make(map[string]*graph.Node),
	}
	var ids []string
	var partialOwners map[string]struct{}
	for _, stage := range stages {
		view.nodesByFile[stage.graphPath] = stage.priorNodes
		for _, node := range stage.priorNodes {
			if node == nil || node.ID == "" {
				continue
			}
			if _, duplicate := view.nodesByID[node.ID]; duplicate {
				continue
			}
			view.nodesByID[node.ID] = node
			ids = append(ids, node.ID)
			// Partial C# parents were moved to the canonical type, sometimes
			// in another file. Include its adjacency in this SAME prior read
			// when a re-parsed fragment declares a parent. Do not feed these
			// extra rows into the ordinary replacement/reuse machinery.
			if owner := resolver.PartialParentOwner(node); owner != "" && owner != node.ID &&
				(node.Meta["partial_out_edges"] != nil || (stage.result != nil &&
					slices.ContainsFunc(stage.result.Edges, func(e *graph.Edge) bool {
						return resolver.DeclaredParentEdge(e) && e.From == node.ID
					}))) {
				if partialOwners == nil {
					partialOwners = make(map[string]struct{})
				}
				partialOwners[owner] = struct{}{}
			}
		}
	}
	if len(ids) > 0 {
		outIDs := ids
		for owner := range partialOwners {
			if _, loaded := view.nodesByID[owner]; !loaded {
				outIDs = append(outIDs, owner)
			}
		}
		kept := false
		if source := priorEdgesSourceOf(g); source != nil {
			view.inByNode, view.outByNode, kept = source(outIDs)
		}
		if !kept {
			view.inByNode = g.GetInEdgesByNodeIDs(ids)
			view.outByNode = g.GetOutEdgesByNodeIDs(outIDs)
		}
		for owner := range partialOwners {
			if _, loaded := view.nodesByID[owner]; loaded {
				continue
			}
			if view.partialParentOutByNode == nil {
				view.partialParentOutByNode = make(map[string][]*graph.Edge)
			}
			view.partialParentOutByNode[owner] = view.outByNode[owner]
			delete(view.outByNode, owner)
			delete(view.inByNode, owner)
		}
	}

	missingTargets := make(map[string]struct{})
	for _, edges := range view.outByNode {
		for _, edge := range edges {
			if !reuseKeyClaimant(edge) {
				continue
			}
			if _, known := view.nodesByID[edge.To]; !known {
				missingTargets[edge.To] = struct{}{}
			}
		}
	}
	if len(missingTargets) > 0 {
		ids = ids[:0]
		for id := range missingTargets {
			ids = append(ids, id)
		}
		for id, node := range g.GetNodesByIDs(ids) {
			if node != nil {
				view.nodesByID[id] = node
			}
		}
	}
	return view
}

// contractBridgeNodeIDsFromPriorView captures the exact derived bridge nodes
// that will lose an incident contract edge when the selected files are evicted.
// The adjacency is already loaded in one bounded batch by loadIncrementalPriorView.
func contractBridgeNodeIDsFromPriorView(stages []*incrementalBatchStage, view incrementalPriorView) []string {
	bridgeIDs := make(map[string]struct{})
	for _, stage := range stages {
		for _, node := range stage.priorNodes {
			if node == nil || node.ID == "" {
				continue
			}
			for _, edge := range view.inByNode[node.ID] {
				if edge != nil && edge.Kind == graph.EdgeBridges && edge.From != "" {
					bridgeIDs[edge.From] = struct{}{}
				}
			}
		}
	}
	return sortedStringKeys(bridgeIDs)
}

// contractBridgeNodeIDsForNodes is the single-file fallback form. It performs
// one exact incoming-adjacency lookup and never scans the bridge population.
func contractBridgeNodeIDsForNodes(g graph.Store, nodes []*graph.Node) []string {
	ids := make([]string, 0, len(nodes))
	for _, node := range nodes {
		if node != nil && node.ID != "" {
			ids = append(ids, node.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	stage := &incrementalBatchStage{priorNodes: nodes}
	return contractBridgeNodeIDsFromPriorView(
		[]*incrementalBatchStage{stage},
		incrementalPriorView{inByNode: g.GetInEdgesByNodeIDs(ids)},
	)
}

func (idx *Indexer) commitIncrementalStages(
	stages []*incrementalBatchStage,
	markerBatch *reparsePendingEnrichmentBatch,
) DerivedInvalidationPlan {
	timing := idx.startReconcilePhase(idx.logger, idx.repoPrefix, "chunk_graph_apply",
		zap.Int("staged_files", len(stages)))
	defer timing.abort()
	apply := markerBatch.publicationStamps().beginPatchLap(patchApply)
	var plan DerivedInvalidationPlan
	if journal := idx.contractCoreInputs; journal != nil {
		paths := make([]string, 0, len(stages))
		for _, stage := range stages {
			if err := journal.prepare(journal.ctx, idx, stage.graphPath, stage.prepared.lang, stage.src, stage.result, false); err != nil {
				idx.contractRestatementErr = err
				return DerivedInvalidationPlan{}
			}
			paths = append(paths, stage.graphPath)
		}
		if err := journal.begin(paths); err != nil {
			idx.contractRestatementErr = err
			return DerivedInvalidationPlan{}
		}
	} else {
		for _, stage := range stages {
			delete(idx.incrementalUnchangedContracts, stage.graphPath)
			unchanged := idx.stageUnchangedContracts(stage)
			if err := idx.contractInputError(); err != nil {
				idx.contractRestatementErr = err
				return DerivedInvalidationPlan{}
			}
			if !unchanged {
				idx.ensureIncrementalContractRegistry()
			}
		}
	}
	idx.startApplyLaps()
	view := loadIncrementalPriorView(idx.graph, stages)
	if len(stages) == 1 && markerBatch != nil && idx.config.Coverage.IsEnabled("modules") {
		stages[0].keepCargoMember = stages[0].existingCargoMemberPath()
	}
	idx.applyLap("prior_view")
	defer func() {
		in, out := 0, 0
		for _, edges := range view.inByNode {
			in += len(edges)
		}
		for _, edges := range view.outByNode {
			out += len(edges)
		}
		idx.finishApplyLaps(len(stages), in, out)
	}()

	nuxtCheck := idx.nuxtBindingChecker()
	added := newAddedDeclarations(idx.graph, idx.repoPrefix, idx.resolver.GoModules)
	stagedFiles := make([]string, 0, len(stages))
	if slices.ContainsFunc(stages, func(stage *incrementalBatchStage) bool { return idx.isAddedImporter(stage.absPath) }) {
		added.addStored(idx.addedNodes)
	}
	for _, stage := range stages {
		stage.addedDeclarations = added.addFile(stage.graphPath, stage.priorNodes, extractionNodes(stage.result), extractionEdges(stage.result))
		stagedFiles = append(stagedFiles, stage.graphPath)
	}
	markerBatch.reopenAddedNames(stagedFiles, added.owners)
	var reopened []string
	for _, stage := range stages {
		stage.reuse, stage.priorPending = captureIncrementalStateFromView(
			stage.priorNodes, view.outByNode, view.nodesByID, priorCallSource(
				stagePriorLinesStable(stage),
				stage.src,
			),
		)
		stage.reexportWaits = takePythonReexportWaits(stage.graphPath, stage.reuse)
		// The open rows before the save, for the merge of open member calls
		// (openBeforeSave): a deletion importer's skip list is dropped below,
		// but its open calls were still open before the save.
		stage.priorOpen = stage.priorPending
		// Prior mount edges are evidence this file's framework-owned
		// rows must be re-derived after its reparse, even when the
		// edit moved no derived fingerprint. Observed here, in the
		// same prior read, at no extra walk cost.
		for _, node := range stage.priorNodes {
			if stage.rustMount || node == nil {
				continue
			}
			for _, e := range view.outByNode[node.ID] {
				if e != nil && e.Meta["via"] == "rust_test_mount" {
					stage.rustMount = true
					break
				}
			}
		}
		if stage.resolutionStale {
			stage.reuse, stage.priorPending = nil, nil
			stage.metadataOnly = false
		}
		// A using-stamp change re-prices every visibility-narrowed verdict
		// in the file: reuse would restore an extension target the new
		// usings refuse, and the prior-unresolved skip would park a call
		// the new usings can bind. Drop the snapshot and force the full
		// structural path — resolutions may legitimately change.
		if csharpVisibilityStampForNodes(stage.priorNodes) != csharpVisibilityStampForNodes(stage.result.Nodes) {
			stage.reuse, stage.priorPending = nil, nil
			stage.metadataOnly = false
		}
		// The importer of a deleted file is re-derived because what its
		// references bind to changed. Keys claimed by edges into the deleted
		// files are poisoned; unrelated confirmed links survive. A Rust file
		// keeps its proven links to what neither goes nor changes.
		if len(stage.legacyIDs) > 0 {
			stage.reuse, stage.priorPending = nil, nil
			stage.metadataOnly = false
		}
		if idx.forceReparse(stage.absPath) {
			if idx.forceReparseDropsResolutions(stage.absPath) && !idx.importerKeepsLinks(stage.absPath) {
				stage.reuse, stage.priorPending = idx.linksOfDeletionImporter(stage), nil
			} else {
				if idx.isDeletionImporter(stage.absPath) {
					idx.poisonDeletionImporterReuse(stage.absPath, stage.reuse)
					// One that is saved too keeps its open references, like any saved file.
					if _, saved := idx.savedImporters[filepath.Clean(stage.absPath)]; !saved {
						stage.priorPending = nil
					}
				}
				if idx.isAddedImporter(stage.absPath) {
					idx.poisonAddedImporterReuse(stage.absPath, stage.reuse, added)
					if idx.IndexedContentMatches(stage.relPath, stage.src) {
						keepOpenLines(stage.reuse, stage.priorPending, view.outByNode)
					}
					stage.priorPending, stage.importsAdded = nil, true
				}
				// A per-file delta keeps confirmation provenance on its change
				// set. This forced branch re-reads a file whose prior
				// resolutions are kept, including a deletion importer. It is
				// not an ordinary watch save. Outside a per-file delta,
				// provenance is stripped like the non-forced path below.
				// inertReparsed == nil means this reparse is not inside a
				// per-file delta.
				pruneBuiltinReuse(stage.reuse)
				if !idx.keepsReparseResolutions(stage.absPath) && idx.inertReparsed == nil {
					stripReuseSemanticMeta(stage.reuse)
					stripLineReuseSemanticMeta(idx.deletionImporterLines[filepath.Clean(stage.absPath)])
				}
			}
			stage.metadataOnly = false
		} else {
			stripReuseSemanticMeta(stage.reuse)
		}
		chainsDropped := idx.dropDeletionImporterChains(stage)
		if chainsDropped || stage.reuse == nil || idx.forceReparseDropsResolutions(stage.absPath) {
			reopened = append(reopened, stage.graphPath)
		}
		pruneJSReuseForStage(stage.graphPath, stage.reuse, stage.priorNodes, extractionNodes(stage.result), extractionEdges(stage.result), nuxtCheck)
		added.dropReuse(stage.reuse)
		added.dropReuseOfMoreReferences(stage.reuse, extractionEdges(stage.result))
		added.dropLineReuse(idx.deletionImporterLines[filepath.Clean(stage.absPath)])
		stage.priorPending = pendingWithoutAddedNames(stage.priorPending, added.owners)
		if drop := idx.pythonReexportRereadDropFor(stage.absPath, extractionEdges(stage.result)); drop != nil {
			stage.pythonReexportLines = drop.lines
			stage.pythonReexportUnchanged = idx.IndexedContentMatches(stage.relPath, stage.src)
			if stage.pythonReexportUnchanged {
				restoreUnchangedReaderStubs(stage, view.outByNode)
			}
			drop.apply(stage.reuse)
			drop.dropLineReuse(idx.deletionImporterLines[filepath.Clean(stage.absPath)])
			stage.priorPending = pendingWithoutAddedNames(stage.priorPending, drop.pendingNames())
		}
	}
	markerBatch.reopenFiles(reopened)

	// A metadata-only edge refresh cannot safely race a sibling structural
	// replacement whose target it references. Promote that source to the same
	// structural batch; repeat to close transitive dependencies.
	closeMetadataDependencies := func() {
		for changed := true; changed; {
			changed = false
			evicted := structuralPriorIDs(stages)
			for _, stage := range stages {
				if !stage.metadataOnly || metadataStageIndependent(stage, view.outByNode, evicted, view.inByNode) {
					continue
				}
				stage.metadataOnly = false
				changed = true
			}
		}
	}
	closeMetadataDependencies()
	idx.guardJSExportChangesInBatch(stages, closeMetadataDependencies)

	freshIDs := make(map[string]struct{})
	structuralPrior := structuralPriorIDs(stages)
	for _, stage := range stages {
		for _, node := range stage.result.Nodes {
			if node != nil && node.ID != "" {
				freshIDs[node.ID] = struct{}{}
			}
		}
	}
	existing := make(map[string]struct{}, len(view.nodesByID)+len(freshIDs))
	for id := range view.nodesByID {
		if _, evicted := structuralPrior[id]; !evicted {
			existing[id] = struct{}{}
		}
	}
	for id := range freshIDs {
		existing[id] = struct{}{}
	}

	var structural, metadata []*incrementalBatchStage
	for _, stage := range stages {
		if stage.metadataOnly {
			if !prepareMetadataRefreshFromView(stage, view.outByNode, existing) {
				stage.metadataOnly = false
			}
		}
		if stage.metadataOnly {
			metadata = append(metadata, stage)
		} else {
			structural = append(structural, stage)
		}
	}

	// Pairing refusal above can introduce new structural siblings after the
	// first dependency closure. Close that frontier too before preserving raw
	// edges; a raw-proof success must not retain a dependency just promoted.
	for changed := true; changed; {
		changed = false
		evicted := structuralPriorIDs(stages)
		for _, stage := range metadata {
			if stage.metadataOnly && !metadataStageIndependent(stage, view.outByNode, evicted, view.inByNode) {
				stage.metadataOnly = false
				changed = true
			}
		}
	}
	keptMetadata := metadata[:0]
	for _, stage := range metadata {
		if stage.metadataOnly {
			keptMetadata = append(keptMetadata, stage)
		} else {
			structural = append(structural, stage)
		}
	}
	metadata = keptMetadata

	// A validation failure above may have promoted another replacement. Rebuild
	// target existence and apply captured resolutions only after classification
	// has reached its final form.
	structuralPrior = structuralPriorIDs(stages)
	existing = make(map[string]struct{}, len(view.nodesByID)+len(freshIDs))
	for id := range view.nodesByID {
		if _, evicted := structuralPrior[id]; !evicted {
			existing[id] = struct{}{}
		}
	}
	for id := range freshIDs {
		existing[id] = struct{}{}
	}
	for _, stage := range structural {
		stage.result.Edges = reuseAndMergeFromView(stage.result.Edges, stage.reuse, existing, idx.deletionLineReuse(stage), stage.priorOpen)
		carryPythonReexportWaits(stage.result.Edges, stage.reexportWaits)
		keepMethodOwners(stage.result.Edges, stage.reuse, func([]string) map[string]struct{} { return existing })
		if !idx.deferGlobalPasses.Load() {
			stage.abSnap = snapshotAffectedByFromView(stage.priorNodes, view)
		}
	}
	validatedMetadata := metadata[:0]
	for _, stage := range metadata {
		if !prepareMetadataRefreshFromView(stage, view.outByNode, existing) {
			// Extremely defensive: the first validation succeeded, so this can
			// only happen if an in-memory adapter mutated the snapshot concurrently.
			stage.metadataOnly = false
			structural = append(structural, stage)
			stage.result.Edges = reuseAndMergeFromView(stage.result.Edges, stage.reuse, existing, idx.deletionLineReuse(stage), stage.priorOpen)
			carryPythonReexportWaits(stage.result.Edges, stage.reexportWaits)
			keepMethodOwners(stage.result.Edges, stage.reuse, func([]string) map[string]struct{} { return existing })
			if !idx.deferGlobalPasses.Load() {
				stage.abSnap = snapshotAffectedByFromView(stage.priorNodes, view)
			}
			continue
		}
		validatedMetadata = append(validatedMetadata, stage)
	}
	metadata = validatedMetadata
	plan.ContractBridgeNodeIDs = appendUniqueSorted(
		plan.ContractBridgeNodeIDs,
		contractBridgeNodeIDsFromPriorView(structural, view)...,
	)

	idx.applyLap("classify")
	for _, stage := range stages {
		idx.invalidateGoModuleSourceStamp(stage.relPath)
	}
	idx.replaceIncrementalContentBatch(stages)
	idx.applyLap("content")

	endFiles := idx.structuralReplace.beginFiles(stageGraphPaths(stages))
	defer endFiles()
	if len(structural) > 0 {
		markerBatch.recordPriorParentBindings(structural, view)
		idx.commitStructuralIncrementalBatch(structural, view, markerBatch)
		if idx.batchRefusal() != nil {
			return plan
		}
	}
	if len(metadata) > 0 {
		idx.commitMetadataIncrementalBatch(metadata, markerBatch)
		if idx.batchRefusal() != nil {
			return plan
		}
	}
	idx.applyLap("metadata")
	idx.persistIncrementalSidecars(stages)
	endFiles()
	idx.applyLap("sidecars")
	apply.end()
	search := markerBatch.publicationStamps().beginPatchLap(patchSearch)
	idx.updateIncrementalSearch(stages)
	idx.upsertIncrementalFTS(stages)
	search.end()
	apply = markerBatch.publicationStamps().beginPatchLap(patchApply)
	idx.applyLap("search")

	for _, stage := range stages {
		if stage.metadataOnly {
			plan.MetadataOnlyFiles++
			plan.Files = appendUniqueSorted(plan.Files, stage.graphPath)
			continue
		}
		freshDerived := storedDerivedFingerprints(stage.result.Nodes)
		if stage.probe.derived.complete() {
			freshDerived = stage.probe.derived
		}
		semanticChanged := stage.storedGraph.semantic == "" ||
			stage.probe.fingerprints.semantic != stage.storedGraph.semantic
		plan.Merge(derivedPlanForDelta(
			stage.storedDerived, freshDerived, semanticChanged,
			stage.graphPath, stage.priorNodes, stage.result.Nodes,
		))
		if stage.rustMount {
			plan.rustMount = true
		}
	}
	apply.end()
	timing.complete(nil, zap.Int("structural_files", len(structural)), zap.Int("metadata_files", len(metadata)))
	return plan
}

func stageGraphPaths(stages []*incrementalBatchStage) []string {
	paths := make([]string, 0, len(stages))
	for _, stage := range stages {
		if stage == nil {
			continue
		}
		if stage.graphPath != "" {
			paths = append(paths, stage.graphPath)
		}
		if stage.legacyPath != "" {
			paths = append(paths, stage.legacyPath)
		}
	}
	return paths
}

func structuralPriorIDs(stages []*incrementalBatchStage) map[string]struct{} {
	ids := make(map[string]struct{})
	for _, stage := range stages {
		if stage.metadataOnly {
			continue
		}
		for _, node := range stage.priorNodes {
			if node != nil {
				ids[node.ID] = struct{}{}
			}
		}
	}
	return ids
}

func csharpPartialNode(n *graph.Node) bool {
	if n == nil || n.Kind != graph.KindType || n.Language != "csharp" || n.Meta == nil {
		return false
	}
	if resolver.PartialParentOwner(n) != "" {
		return true
	}
	identity, _ := n.Meta[graph.MetaPartialIdentity].(string)
	return identity != ""
}

func stageHasCSharpPartial(stage *incrementalBatchStage) bool {
	if stage == nil {
		return false
	}
	for _, n := range stage.priorNodes {
		if csharpPartialNode(n) {
			return true
		}
	}
	return false
}

func metadataStageIndependent(
	stage *incrementalBatchStage,
	outByNode map[string][]*graph.Edge,
	evicted map[string]struct{},
	incoming ...map[string][]*graph.Edge,
) bool {
	// Nothing in the batch was structurally replaced, so a metadata-only
	// file cannot depend on an eviction.
	if len(evicted) == 0 {
		return true
	}
	// A preserved raw edge vector may contain pseudo-source IDs absent from
	// priorNodes. The captured incoming adjacency still sees its dependency on
	// a structurally replaced sibling; exact recording ownership must block it.
	for _, byNode := range incoming {
		for id := range evicted {
			for _, edge := range byNode[id] {
				if edge != nil && edge.FilePath == stage.graphPath {
					return false
				}
			}
		}
	}
	// Resolved dataflow can also be recorded in this file FROM a sibling
	// definition. Evicting that sibling deletes its incident row in either
	// direction; a preserved-edge stage must not rely on re-extraction here.
	for id := range evicted {
		for _, edge := range outByNode[id] {
			if edge != nil && edge.FilePath == stage.graphPath {
				return false
			}
		}
	}
	hasPartial := stageHasCSharpPartial(stage)
	for _, node := range stage.priorNodes {
		if node == nil {
			continue
		}
		for _, edge := range outByNode[node.ID] {
			if edge == nil {
				continue
			}
			if _, dependency := evicted[edge.To]; dependency {
				return false
			}
			// A merged C# partial keeps another part's outgoing row on the
			// canonical node. Other languages do not park a sibling file's
			// rows on this node, so the file check stays partial-only.
			if hasPartial && edge.FilePath != "" && edge.FilePath != stage.graphPath {
				if _, dependency := evicted[edge.FilePath]; dependency {
					return false
				}
			}
		}
		if !hasPartial {
			continue
		}
		for _, byNode := range incoming {
			for _, edge := range byNode[node.ID] {
				if edge != nil && graph.EdgeKeptByOtherFile(edge.Kind) {
					if _, dependency := evicted[edge.From]; dependency {
						return false
					}
				}
			}
		}
	}
	return true
}

// guardJSExportChangesInBatch handles the siblings of a JS/TS stage whose
// exports change in the same batch. Its export delta re-keys dependents'
// call edges (parkModuleDependents) before the metadata commit runs, so a
// line-shifted JS/TS metadata-only stage is promoted to the structural path
// rather than having its shifted edge re-keyed at the old line. And another
// JS/TS stage's exact-bound reuse may name an implementation that export
// change just unbound, so it is poisoned (never deleted: the lookup must
// stop at it instead of falling through to the plain key). Single-file
// saves are untouched.
func (idx *Indexer) guardJSExportChangesInBatch(stages []*incrementalBatchStage, closeMetadataDependencies func()) {
	if len(stages) < 2 {
		return
	}
	var exportChanged map[*incrementalBatchStage]bool
	for _, stage := range stages {
		if stage.metadataOnly || !closureJSTSPath(stage.graphPath) || stage.jsModuleExportDelta().empty() {
			continue
		}
		if exportChanged == nil {
			exportChanged = make(map[*incrementalBatchStage]bool)
		}
		exportChanged[stage] = true
	}
	if len(exportChanged) == 0 {
		return
	}
	promoted := false
	for _, stage := range stages {
		if stage.metadataOnly && closureJSTSPath(stage.graphPath) &&
			(!stage.priorRawEdgesCompleted || !unchangedRawEdgesAndSpans(stage.priorNodes, stage.result.Nodes)) {
			stage.metadataOnly = false
			promoted = true
		}
	}
	if promoted {
		closeMetadataDependencies()
	}
	for _, stage := range stages {
		if !closureJSTSPath(stage.graphPath) || (len(exportChanged) == 1 && exportChanged[stage]) {
			continue
		}
		for k := range stage.reuse {
			if k.jsScope == jsScopeExact {
				stage.reuse[k] = nil
			}
		}
	}
}

func captureIncrementalStateFromView(
	nodes []*graph.Node,
	outByNode map[string][]*graph.Edge,
	nodesByID map[string]*graph.Node,
	src []byte,
) (map[reuseKey]*reuseVal, []*graph.Edge) {
	reuse := make(map[reuseKey]*reuseVal)
	var priorPending []*graph.Edge
	lines := fanoutSourceLines(nodes, outByNode, src)
	confirmed := confirmedCallSites(nodes, outByNode, nodesByID, lines)
	for _, node := range nodes {
		if node == nil {
			continue
		}
		for _, edge := range outByNode[node.ID] {
			if edge == nil || edge.To == "" || canonicalPartialForeignEdge(node, edge) {
				continue
			}
			notePythonImport(reuse, edge)
			notePythonReexportWait(reuse, edge)
			if graph.IsUnresolvedTarget(edge.To) {
				prior := *edge
				priorPending = append(priorPending, &prior)
				poisonUnresolvedJSReuseEdge(reuse, edge)
				continue
			}
			if !reuseKeyClaimant(edge) || isShadowedOverrideDispatchFanout(edge, confirmed, nodesByID) || overrideFanoutBesideBoundCallLines(edge, outByNode[node.ID], nodesByID, lines) {
				continue
			}
			target := nodesByID[edge.To]
			if target == nil || target.Name == "" {
				continue
			}
			// The batch prunes or strips confirmation provenance per stage
			// (pruneBuiltinReuse / stripReuseSemanticMeta).
			recordReuseEdge(reuse, edge, target, true)
		}
	}
	return reuse, priorPending
}

// reuseAndMergeFromView is applyResolvedOutEdgesFromView, then the merge of
// what is still open (reuseThenMergeOpenMemberCalls).
func reuseAndMergeFromView(edges []*graph.Edge, reuse map[reuseKey]*reuseVal, existing map[string]struct{}, lines map[lineReuseKey]*reuseVal, priorOpen []*graph.Edge) []*graph.Edge {
	edges, _ = reuseThenMergeOpenMemberCalls(edges, priorOpen, func(edges []*graph.Edge) int {
		return applyResolvedOutEdgesFromView(edges, reuse, existing, lines)
	})
	return edges
}

func applyResolvedOutEdgesFromView(
	edges []*graph.Edge,
	reuse map[reuseKey]*reuseVal,
	existing map[string]struct{},
	lines map[lineReuseKey]*reuseVal,
) int {
	if len(reuse) == 0 && len(lines) == 0 {
		return 0
	}
	reused := 0
	var retargeted []graph.EdgeReindex
	for _, edge := range edges {
		value := lookupReuseVal(reuse, edge)
		if value == nil {
			value = lookupLineReuse(lines, edge)
		}
		if value == nil {
			continue
		}
		if _, ok := existing[value.to]; !ok {
			continue
		}
		oldTo := edge.To
		applyReuseVal(edge, value)
		retargeted = append(retargeted, graph.EdgeReindex{Edge: edge, OldTo: oldTo})
		reused++
	}
	// A re-used reference is bound here, not by a resolution batch, so the
	// from-side placeholder move a batch triggers has to happen here too: the
	// dataflow edges the extractor keyed from its placeholder at the same site
	// take the bound source, as in a whole index.
	resolver.RepointPlaceholderSourcesInBatch(edges, retargeted)
	return reused
}

// Membership is determined by root patterns and file existence, not by
// dependencies in the crate. Preserve absence too: a path dependency
// need not be listed in workspace.members. Discovery still runs for a
// new manifest, an eviction, or a batch that replaces the workspace.
func (stage *incrementalBatchStage) existingCargoMemberPath() bool {
	if !strings.HasSuffix(stage.relPath, "/Cargo.toml") || len(stage.legacyIDs) != 0 {
		return false
	}
	isFile := func(n *graph.Node) bool { return n != nil && n.Kind == graph.KindFile && n.ID == stage.graphPath }
	return slices.ContainsFunc(stage.priorNodes, isFile) && slices.ContainsFunc(stage.result.Nodes, isFile)
}

// The JSON extractor indexes each top-level key's line for search. Recheck
// the full semantic fingerprint with the prior display text before treating
// a value edit as metadata-only. The actual write keeps the new display text.
func onlyPackageSearchChanged(stage *incrementalBatchStage) bool {
	prior := make(map[string]*graph.Node, len(stage.priorNodes))
	for _, n := range stage.priorNodes {
		if n != nil {
			prior[n.ID] = n
		}
	}
	probe := *stage.result
	probe.Nodes = slices.Clone(stage.result.Nodes)
	for i, n := range probe.Nodes {
		if n == nil || n.Kind != graph.KindVariable || n.Language != "json" {
			continue
		}
		old := prior[n.ID]
		if old == nil {
			return false
		}
		copyNode := *n
		copyNode.Meta = maps.Clone(n.Meta)
		graph.SetRetrievalMetadata(&copyNode, old.RetrievalMetadata())
		probe.Nodes[i] = &copyNode
	}
	fp, _, ok := extractionFingerprints(&probe)
	return ok && fp.semantic == stage.storedGraph.semantic
}

func prepareMetadataRefreshFromView(
	stage *incrementalBatchStage,
	outByNode map[string][]*graph.Edge,
	existing map[string]struct{},
) bool {
	priorByID := make(map[string]*graph.Node, len(stage.priorNodes))
	for _, node := range stage.priorNodes {
		if node == nil {
			continue
		}
		if node.Kind == graph.KindModule && (stage.npm != nil || stage.cargoRoot) {
			continue
		}
		if stage.cargoRoot && node.Kind == graph.KindPackage && node.Meta["package_workspace"] == true {
			continue
		}
		priorByID[node.ID] = node
	}
	if len(priorByID) != len(stage.result.Nodes) {
		return false
	}
	// Evaluate only the untouched extraction's own proof, not merged metadata.
	preserveRawEdges := stage.priorRawEdgesCompleted && unchangedRawEdgesAndSpans(stage.priorNodes, stage.result.Nodes)
	for i, fresh := range stage.result.Nodes {
		if fresh == nil {
			return false
		}
		old := priorByID[fresh.ID]
		if old == nil {
			return false
		}
		copyNode := *fresh
		copyNode.Meta = mergeRefreshMeta(old.Meta, fresh.Meta)
		if copyNode.WorkspaceID == "" {
			copyNode.WorkspaceID = old.WorkspaceID
		}
		if copyNode.ProjectID == "" {
			copyNode.ProjectID = old.ProjectID
		}
		stage.result.Nodes[i] = &copyNode
	}

	// Check before resolution mutates any raw edge. A matching proof preserves
	// every existing resolved/derived edge and needs no edge refresh rows.
	if preserveRawEdges {
		stage.edgeRefreshes = nil
		return true
	}
	stage.result.Edges = reuseAndMergeFromView(stage.result.Edges, stage.reuse, existing, nil, stage.priorOpen)
	carryPythonReexportWaits(stage.result.Edges, stage.reexportWaits)
	for _, edge := range stage.result.Edges {
		if edge != nil && priorByID[edge.From] == nil {
			return false
		}
	}
	var oldEdges []*graph.Edge
	for id := range priorByID {
		oldEdges = append(oldEdges, outByNode[id]...)
	}
	updates, ok := pairMetadataEdgeRefreshes(stage.graphPath, priorByID, oldEdges, stage.result.Edges)
	if !ok {
		return false
	}
	stage.edgeRefreshes = updates
	return true
}

func (idx *Indexer) commitStructuralIncrementalBatch(
	stages []*incrementalBatchStage,
	view incrementalPriorView,
	markerBatch *reparsePendingEnrichmentBatch,
) {
	deferResolverCatchup := markerBatch != nil && markerBatch.deferResolverCatchup
	paths := make([]string, 0, len(stages))
	var legacyIDs, legacyPaths []string
	oldFTSNodeIDs := make([]string, 0)
	oldFuncIDs := make([]string, 0)
	var nodes []*graph.Node
	var edges []*graph.Edge
	var priorPending []*graph.Edge
	for _, stage := range stages {
		paths = append(paths, stage.graphPath)
		legacyIDs = append(legacyIDs, stage.legacyIDs...)
		if stage.keepCargoMember {
			markerBatch.keepManifest(stage.relPath)
		} else {
			legacyIDs = append(legacyIDs, idx.workspaceReplacementIDs(stage.relPath)...)
		}
		// Include file-owned module rows in the same replacement as the
		// parse. SQLite can then retain unchanged lockfile rows in place.
		if markerBatch != nil && idx.config.Coverage.IsEnabled("modules") {
			if manifest, ok := rootManifestForRelPath(stage.relPath); ok {
				save := idx.captureManifest(markerBatch, stage.relPath, stage.priorNodes)
				save.specs = manifest.parse(stage.src)
				idx.rememberNPM(stage.relPath, stage.src, save.specs)
				if manifest.ownPathFromSrc != nil {
					save.own = manifest.ownPathFromSrc(stage.src)
				}
				mods, deps := modules.BuildGraphArtifacts(stage.relPath, save.specs)
				idx.applyRepoPrefix(mods, deps)
				nodes = append(nodes, mods...)
				edges = append(edges, deps...)
				for _, file := range stage.result.Nodes {
					if file.ID == stage.graphPath && file.Kind == graph.KindFile {
						applyManifestMetadata(file, stage.relPath, stage.src)
					}
				}
			}
		}
		if stage.legacyPath != "" {
			legacyPaths = append(legacyPaths, stage.legacyPath)
		}
		// A stage that was tried as a metadata refresh has the old metadata.
		resolver.ClearCSharpMergeMarks(stage.result.Nodes)
		carryRustTestMountFiles(stage.graphPath, stage.priorNodes, stage.result.Nodes)
		nodes = append(nodes, stage.result.Nodes...)
		edges = append(edges, stage.result.Edges...)
		priorPending = append(priorPending, stage.priorPending...)
	}

	idx.applyLap("structural_prepare")
	// Before the first write below that removes facts.
	receipts := make(map[string]fileReadVersion, len(stages))
	for _, stage := range stages {
		receipts[stage.mtimeKey] = stage.readVersion
	}
	idx.retractUnchangedMtimeReceipts(receipts)
	if deferResolverCatchup && idx.resolver.EvidenceScoping() {
		// Read before the eviction below: the prior bindings and their
		// targets are part of what it deletes.
		markerBatch.recordDeferredPriorBindings(stagePriorBindings(idx.graph, stages, view, idx.nuxtBindingChecker()))
	}
	idx.applyLap("prior_bindings")
	// A deferred resolution fence lands before this batch's first binding
	// write: in the restub when it writes, otherwise folded into the eviction.
	var fenceBeforeWrite func() error
	if _, fold := idx.foldsResolutionFence(markerBatch); fold && slices.ContainsFunc(stages, func(s *incrementalBatchStage) bool { return closureJSTSPath(s.graphPath) }) {
		fenceBeforeWrite = func() error { return idx.ensureResolutionFenced(markerBatch) }
	}
	// From the restub below, which parks incoming references and records
	// them (parked_references.go), through the eviction to the AddBatch that
	// re-adds these files, a reader can see them half replaced. The gate
	// marks that window (structural_replace_gate.go).
	replaced := append(append([]string(nil), paths...), legacyPaths...)
	replaced = append(replaced, outgoingEndpointFiles(view.outByNode, view.nodesByID)...)
	endReplace := idx.structuralReplace.begin(replaced...)
	defer endReplace()
	carried, moves, npmConsumers, renamedCallers, err := planIncomingRestub(idx.graph, stages, view, fenceBeforeWrite)
	if err != nil {
		idx.bindingWriteErr = err
		return
	}
	// These moves go to the store with the file replacement, not through
	// applyRestubMoves, so they get the same merge here.
	moves = mergeRestubbedMemberCalls(idx.graph, moves)
	var priorPartials []resolver.PriorCSharpPartial
	for _, stage := range stages {
		nodes = append(nodes, stage.sharedNodes...)
		priorPartials = append(priorPartials, resolver.CollectPriorCSharpPartials(stage.priorNodes, view.outByNode, view.partialParentOutByNode)...)
	}
	markerBatch.recordRemovedMethodOwners(stages, view)
	markerBatch.recordMethodOwners(moves)
	if markerBatch != nil {
		if len(npmConsumers) > 0 {
			markerBatch.npmConsumerFiles = appendUniqueSorted(markerBatch.npmConsumerFiles, npmConsumers...)
		}
		if len(renamedCallers) > 0 {
			markerBatch.renamedRequireCallers = appendUniqueSorted(markerBatch.renamedRequireCallers, renamedCallers...)
		}
	}
	for _, stage := range stages {
		for _, node := range stage.priorNodes {
			if node == nil {
				continue
			}
			if node.Kind != graph.KindContract {
				oldFTSNodeIDs = append(oldFTSNodeIDs, node.ID)
			}
			idx.removeFromSearch(node)
			if node.Kind == graph.KindFunction || node.Kind == graph.KindMethod {
				oldFuncIDs = append(oldFuncIDs, node.ID)
			}
		}
	}
	idx.applyLap("restub")
	// The capability state of the files, read before the eviction below
	// deletes it; the carried set says which incoming accesses_field rows
	// survive it.
	capabilities := captureCapabilityPrior(stages, view, carried)
	capabilities.restoreSourcesOf(moves)
	idx.noteCapabilityPrior(capabilities)
	idx.applyLap("capability_prior")
	// Canonical FTS lifetime follows the backend's atomic owner decision.
	// Retained contracts keep existing rows; actual orphans are deleted there.
	idx.deleteStaleSymbolFTS(oldFTSNodeIDs, nodes)
	idx.applyLap("fts_delete")
	evictBatch := markerBatch
	if fenceBeforeWrite == nil {
		evictBatch = nil
	}
	idx.noteStdlibStubCandidates(&view, append(append([]string(nil), paths...), legacyPaths...)...)
	// A function re-derived unchanged keeps its clone rows (clone_carry.go).
	carried = append(carried, idx.carryCloneRowsOfUnchangedBodies(stages, view, nodes)...)
	// enrichAndMarkIncrementalStages clears the marker for files it
	// enriches in place and leaves it on the rest.
	for _, stage := range stages {
		if idx.reparseLedgerApplies(stage.result) {
			stampReparseLedger(stage.result.Nodes)
		}
	}
	// The carried in-edges ride the same write as the fresh payload: the
	// eviction deletes every edge incident to a doomed node, including
	// the ones whose SOURCE survives, so an edge the restub frontier left
	// alone has to be re-stated here or it is lost. See
	// restubIncomingRefsFromView.
	if err := idx.replaceFileIdentities(store_sqlite.FileReplacement{
		Paths: paths, NodeIDs: legacyIDs, LegacyPaths: legacyPaths,
		Nodes: nodes, Edges: append(edges, carried...), Moves: moves, Keep: keptCarriedEdges(carried, view, nodes),
	}, evictBatch, markerBatch); err != nil {
		idx.bindingWriteErr = err
		return
	}
	endReplace()
	inStructuralReplaceWindow("structuralBatchAdded", paths)
	idx.restateUnchangedContracts(stages)
	idx.applyLap("add_batch")
	idx.relinkImportNodesToModules(nodes)
	idx.applyLap("relink")

	var bindingCallers []string
	var changedDeltas []jsModuleDelta
	var reexportChanges []resolver.PythonReexportChange
	for _, stage := range stages {
		bindingCallers = append(bindingCallers, stage.bindingCallers...)
		if delta := stage.jsModuleExportDelta(); !delta.empty() {
			changedDeltas = append(changedDeltas, delta)
		}
		if change, ok := pythonReexportChange(stage.graphPath, stage.priorNodes, stage.result.Nodes); ok {
			reexportChanges = append(reexportChanges, change)
		}
		bindingCallers = append(bindingCallers, idx.parkReturnedImports(stage.graphPath, stage.priorNodes, stage.result.Nodes, markerBatch)...)
		bindingCallers = append(bindingCallers, idx.filesOverridingAdded(stage.graphPath, stage.priorNodes, stage.result.Nodes)...)
	}
	// A forwarding module reparsed in this mutation has lost its bound
	// forwarding edges until the catch-up re-resolves it. Keep the evicted
	// ones so an export delta here, in a later chunk or in a fallback still
	// reaches the module's dependents.
	var priorForwarders map[string][]*graph.Edge
	if deferResolverCatchup {
		markerBatch.priorJSForwarders = collectPriorJSForwardersFromView(markerBatch.priorJSForwarders, stages, view)
		priorForwarders = markerBatch.priorJSForwarders
	} else if len(changedDeltas) > 0 && len(stages) > 1 {
		priorForwarders = collectPriorJSForwardersFromView(nil, stages, view)
	}
	bindingCallers = append(bindingCallers, idx.parkModuleDependents(changedDeltas, priorForwarders, markerBatch)...)
	bindingCallers = append(bindingCallers, idx.parkPythonReexportDependents(reexportChanges, markerBatch)...)
	woken, spelled := idx.wakePythonReexportDependents(reexportChanges, markerBatch)
	bindingCallers = append(bindingCallers, woken...)
	// The batch's own open references to a name a re-export brings back are
	// no carry-over either, like those to a name declared anew.
	priorPending = pendingWithoutAddedNames(priorPending, spelled)
	idx.rebindParkedCalls(bindingCallers, markerBatch)
	sameRepoRenamed := filterSameRepoPaths(idx.repoPrefix, renamedCallers)
	var rebound []string
	if !deferResolverCatchup {
		idx.observeIncrementalCatchup("resolve", paths)
		idx.resolver.SetIncrementalSkip(priorPending)
		idx.resolver.SetPriorDeclarations(markerBatch.withDeletedNames(stagePriorDeclarations(stages)))
		idx.resolver.SetCarryOverFiles(pythonReexportUnchangedReaders(stages))
		idx.resolver.SetPriorCSharpPartials(priorPartials)
		if markerBatch != nil {
			idx.resolver.SetPriorParentBindings(markerBatch.priorParentBindings)
		}
		stats := idx.resolver.ResolveFilesAndIncoming(paths)
		if stats != nil && stats.WriteRefused {
			idx.phpDeletionDispatchWriteRefused = true
		}
		markerBatch.retainUncertainParentBindings(paths, stats)
		markerBatch.recordResolveStats(stats)
		rebound = idx.reboundFactFiles(stats)
		idx.resolver.SetIncrementalSkip(nil)
		idx.resolver.SetCarryOverFiles(nil)
		idx.resolver.SetPriorDeclarations(nil)
		idx.resolver.SetPriorParentBindings(nil)
		idx.resolver.SetPriorCSharpPartials(nil)
		if stats != nil && len(stats.RebindPartialNames) > 0 {
			nameStats := idx.resolver.ResolveIncomingForNames(stats.RebindPartialNames, []string{idx.repoPrefix})
			markerBatch.recordResolveStats(nameStats)
			rebound = appendUniqueSorted(rebound, idx.reboundFactFiles(nameStats)...)
			if nameStats != nil && (nameStats.WriteRefused || len(nameStats.DroppedFiles) > 0) {
				markerBatch.recordCatchupErr(resolver.ErrReindexWriteRefused)
			}
		}
		idx.dispatchDeletionImporterPHP(stages)
		if len(sameRepoRenamed) > 0 {
			idx.observeIncrementalCatchup("resolve", sameRepoRenamed)
			renamedStats := idx.resolver.ResolveFilesOutgoing(sameRepoRenamed)
			if renamedStats != nil && renamedStats.WriteRefused {
				idx.phpDeletionDispatchWriteRefused = true
			}
			markerBatch.recordResolveStats(renamedStats)
		}
		idx.observeIncrementalCatchup("dataflow", paths)
		idx.materializeDataflowParamsForStages(stages)
		if len(sameRepoRenamed) > 0 {
			idx.observeIncrementalCatchup("dataflow", sameRepoRenamed)
			idx.materializeDataflowParamsForFiles(sameRepoRenamed)
		}
	} else {
		if markerBatch != nil && len(priorPartials) > 0 {
			markerBatch.priorCSharpPartials = append(markerBatch.priorCSharpPartials, priorPartials...)
		}
		markerBatch.recordDeferredCarryOverFiles(idx.resolver.EvidenceScoping(), pythonReexportUnchangedReaders(stages), paths)
		markerBatch.recordDeferredResolverEvidence(idx.resolver.EvidenceScoping(), paths, stagePriorDeclarations(stages), priorPending)
	}

	// A global-using edit changes every dependent file's visibility
	// without touching the files themselves — nothing above re-resolves
	// them. Re-price their extension binds now; the fresh stamps are
	// already committed by the AddBatch above.
	var globalChanged []string
	for _, stage := range stages {
		if csharpVisibilityStampForNodes(stage.priorNodes).globals !=
			csharpVisibilityStampForNodes(stage.result.Nodes).globals {
			globalChanged = append(globalChanged, stage.graphPath)
		}
	}
	if len(globalChanged) > 0 {
		own := make(map[string]struct{}, len(paths))
		for _, p := range paths {
			own[p] = struct{}{}
		}
		idx.reresolveCSharpGlobalUsingDependents(globalChanged, own, markerBatch)
	}

	if !idx.deferGlobalPasses.Load() {
		freshFuncs := cloneFuncNodes(nodes)
		if len(oldFuncIDs) > 0 || len(freshFuncs) > 0 {
			if idx.cloneIndex != nil && idx.cloneIndex.Ready() {
				if err := idx.cloneIndex.EvictFuncs(idx.graph, oldFuncIDs); err != nil {
					idx.logger.Warn("delete of evicted clone rows failed; old rows stay",
						zap.String("repo", idx.repoPrefix), zap.Error(err))
				}
				idx.cloneIndex.UpdateFuncs(idx.graph, idx.repoPrefix, freshFuncs, idx.cloneThreshold())
			} else if idx.cloneIndex != nil {
				idx.cloneIndex.MarkPending()
			}
		}
	}

	if !deferResolverCatchup {
		factFiles := appendUniqueSorted(nil, paths...)
		factFiles = appendUniqueSorted(factFiles, sameRepoRenamed...)
		factFiles = appendUniqueSorted(factFiles, bindingCallers...)
		factFiles = appendUniqueSorted(factFiles, rebound...)
		idx.observeIncrementalCatchup("ref_facts", factFiles)
		idx.persistRefFactsForFiles(factFiles)
		if !idx.deferGlobalPasses.Load() {
			markerBatch.recordResolveStats(idx.reresolveAffectedByStages(stages))
			added, saved := stageAddedDeclarations(stages)
			markerBatch.recordResolveStats(idx.rebindIntroducedNamesNow(added, saved, markerBatch))
		}
	} else if !idx.deferGlobalPasses.Load() {
		idx.applyLap("structural_tail")
		markerBatch.mergeDeferredAffected(idx.planAffectedByStages(stages))
		added, _ := stageAddedDeclarations(stages)
		markerBatch.recordAddedDeclarations(added)
		idx.applyLap("affected_plan")
	}
	idx.enrichAndMarkIncrementalStages(stages, markerBatch)
	idx.applyLap("enrich_mark")
}

func (idx *Indexer) commitMetadataIncrementalBatch(stages []*incrementalBatchStage, markerBatch *reparsePendingEnrichmentBatch) {
	var nodes []*graph.Node
	var updates []graph.EdgeReindex
	for _, stage := range stages {
		if stage.cargoRoot {
			// Updating an end line need not restate every dependency key.
			prior := make(map[string]*graph.Node, len(stage.priorNodes))
			for _, n := range stage.priorNodes {
				if n != nil {
					prior[n.ID] = n
				}
			}
			for _, n := range stage.result.Nodes {
				if !reflect.DeepEqual(prior[n.ID], n) {
					nodes = append(nodes, n)
				}
			}
		} else {
			nodes = append(nodes, stage.result.Nodes...)
		}
		updates = append(updates, stage.edgeRefreshes...)
	}
	idx.addIncrementalNodes(nodes, nil, markerBatch)
	idx.graph.ReindexEdges(updates)
	for _, stage := range stages {
		if stage.cargoRoot || stage.keepCargoMember {
			markerBatch.keepManifest(stage.relPath)
		}
		if stage.npm == nil {
			continue
		}
		if err := idx.applyNPMChange(stage.npm); err != nil {
			idx.bindingWriteErr = err
			return
		}
		markerBatch.keepManifest(stage.relPath)
	}
}

// addIncrementalNodes observes the existing graph commit only when the exact
// point target is among its node writes. Unsupported stores leave proof absent.
func (idx *Indexer) addIncrementalNodes(nodes []*graph.Node, edges []*graph.Edge, batch *reparsePendingEnrichmentBatch) {
	if batch != nil && batch.pointPublicationTarget != "" && !batch.pointPublicationCommitted {
		switch store := idx.graph.(type) {
		case *graph.Graph:
			batch.pointPublicationCommitted = store.AddBatchObserved(nodes, edges, batch.pointPublicationTarget)
			return
		case *store_sqlite.Store:
			batch.pointPublicationCommitted = store.AddBatchObserved(nodes, edges, batch.pointPublicationTarget)
			return
		}
	}
	idx.graph.AddBatch(nodes, edges)
}

func (idx *Indexer) updateIncrementalSearch(stages []*incrementalBatchStage) {
	for _, stage := range stages {
		for _, node := range stage.searchNodes() {
			if !idx.shouldIndexForSearch(node) {
				continue
			}
			if stage.metadataOnly {
				idx.search.Remove(node.ID)
			}
			idx.search.Add(node.ID, searchIndexFields(node, idx.projectName)...)
		}
	}
}

// restubFrontier is the per-stage answer to "which of this file's prior
// symbols can a referrer in ANOTHER file still be bound to without the
// incoming pass re-deciding?". It is the incoming twin of the out-edge reuse
// captureIncrementalStateFromView/applyResolvedOutEdgesFromView already
// perform, and it is computed from the same primitives Path B's reverse
// frontier uses (semanticShapeSet / semanticShapeDelta, keyed on
// stableSymbolKey) so both paths agree on what a contract change is.
type restubFrontier struct {
	// conservative keeps the pre-gate behaviour for the whole stage: every
	// referenceable prior symbol is restubbed. Mirrors
	// builderSemanticSeedNodeIDs' fallback — anything the delta cannot be
	// computed from falls back to the full fanout rather than dropping a
	// restub that might be needed.
	conservative bool
	survivingIDs idKinds
	changedNames map[string]struct{}
}

// idKinds holds the IDs that a file has after a save, each with the kinds of its
// declarations: a method and a field of one name share theirs.
type idKinds map[string][]graph.NodeKind

// keeps reports whether n is still there for its referrers. It isn't if its ID only stands
// for another kind now: a method that is half written leaves it to the field of its name.
func (k idKinds) keeps(n *graph.Node) bool {
	return slices.Contains(k[n.ID], n.Kind)
}

// requiresRestub reports whether node's surviving in-edges must be parked
// under an unresolved stub for the incoming pass to re-decide them.
//
// Three triggers, each independently sufficient:
//
//   - conservative — the frontier could not be computed for this stage.
//   - the node ID does not survive the reparse. The stable key is
//     deliberately line-insensitive (affected_by.go), so a body edit ABOVE a
//     `name@<line>` / `..._L<line>` definition keeps the key while rewriting
//     the ID; the in-edge still points at the dead ID and must be re-bound.
//   - some definition of the same NAME changed contract, appeared or
//     disappeared. Keyed on the name, not the (kind, name) key, because a
//     referrer parked under `unresolved::<name>` is offered every kind that
//     answers for that name.
func (f restubFrontier) requiresRestub(node *graph.Node) bool {
	if f.conservative || node == nil {
		return true
	}
	if _, survives := f.survivingIDs[node.ID]; !survives {
		return true
	}
	_, changed := f.changedNames[node.Name]
	return changed
}

// visibilityByStableKey composes the extractor-stamped visibility of every
// referenceable definition, per stable key, in node order.
//
// The affected-by shape deliberately covers only what a CALL SITE sees
// (signature, parameters, returns). Whether a referrer in another file may
// bind here at all is a separate question, and `Meta["visibility"]` is the
// extraction-time stamp that answers it (Java, Dart, PHP, … ). A
// public→private edit changes no shape, so without this the frontier would
// keep a binding a whole index would refuse. The library that a Lua function is
// put into decides that for the callers that require it.
func visibilityByStableKey(nodes []*graph.Node) map[string]string {
	out := make(map[string]string, len(nodes))
	for _, node := range semanticShapeNodes(nodes) {
		visibility, _ := node.Meta["visibility"].(string)
		key := stableSymbolKey(node)
		out[key] = out[key] + visibility + "\x1f" + stringMeta(node.Meta, graph.LuaModuleMeta) + "\n"
	}
	return out
}

// restubFrontierForStage derives the frontier from state already in hand:
// the pre-evict prior view (prior shapes) and the fresh extraction (current
// shapes). It issues no graph read of its own.
func restubFrontierForStage(
	stage *incrementalBatchStage,
	view incrementalPriorView,
) restubFrontier {
	if stage == nil || stage.result == nil {
		return restubFrontier{conservative: true}
	}
	survivingIDs := make(idKinds, len(stage.result.Nodes))
	for _, node := range stage.result.Nodes {
		if node != nil && node.ID != "" {
			survivingIDs[node.ID] = append(survivingIDs[node.ID], node.Kind)
		}
	}
	// reresolveAffectedByStages already built this snapshot for the same
	// stage; reuse its shapes when it is there. When it is not — the deferred
	// (deferGlobalPasses / deferResolverCatchup) batches this path exists for
	// — derive ONLY the shapes. snapshotAffectedByFromView would additionally
	// walk every in-edge of every prior node to build refSources and record
	// idsByKey, and the frontier reads neither; on a warm branch switch that
	// second O(in-edges) pass is pure waste.
	priorShapes := priorSymbolShapesFromView(stage, view)
	if len(priorShapes) == 0 {
		return restubFrontier{conservative: true, survivingIDs: survivingIDs}
	}
	nodes, edges := storedExtractionIdentities(stage.result.Nodes, stage.result.Edges)
	fresh := semanticShapeSet(nodes, symbolShapeAdjacencyFromExtraction(nodes, edges))
	priorVisibility := visibilityByStableKey(stage.priorNodes)
	freshVisibility := visibilityByStableKey(nodes)

	changedNames := make(map[string]struct{})
	for _, key := range semanticShapeDelta(priorShapes, fresh) {
		changedNames[stableSymbolKeyName(key)] = struct{}{}
	}
	for key := range priorShapes {
		if priorVisibility[key] != freshVisibility[key] {
			changedNames[stableSymbolKeyName(key)] = struct{}{}
		}
	}
	// A definition ADDED under a name is not part of the affected-by delta —
	// nothing can hold a stale reference to a symbol that did not exist — but
	// it does change the candidate set an existing referrer of that name
	// should be re-offered, so it is part of this frontier.
	for key := range fresh {
		if _, known := priorShapes[key]; !known {
			changedNames[stableSymbolKeyName(key)] = struct{}{}
		}
	}

	return restubFrontier{survivingIDs: survivingIDs, changedNames: changedNames}
}

// parkRelativeFileLinks moves relative path links into a removed file to the external stub a whole index gives a missing target.
func parkRelativeFileLinks(edges []*graph.Edge, fileID string, evicted map[string]struct{}, moves []graph.EdgeReindex) []graph.EdgeReindex {
	for _, e := range edges {
		if e == nil || e.To != fileID {
			continue
		}
		target := graph.RelativeFileLinkTarget(e.Meta)
		if _, gone := evicted[e.From]; gone || target == "" {
			continue
		}
		moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: e.To})
		e.To = "external::" + target
	}
	return moves
}

// A SQL call is not a host-language reference. Preserve the extractor's
// namespace when its target disappears, even when no SQL function remains.
func parkSQLCallsite(e *graph.Edge) bool {
	if e.Kind != graph.EdgeCalls || e.Meta["via"] != "sql.callsite" {
		return false
	}
	schema, _ := e.Meta["sql_schema"].(string)
	name, _ := e.Meta["sql_function"].(string)
	e.To = graph.SQLFunctionPlaceholder(schema, name)
	e.CrossRepo, e.Origin, e.Tier, e.Confidence, e.ConfidenceLabel = false, graph.OriginASTInferred, "", 0, ""
	resolver.UnstampSynthesized(e)
	return true
}

// restubStubForEdge returns the stub an edge into node is parked on, and
// whether the stub carries another name than node.
//
// An edge the parser recorded as `*.name` keeps that form. A Go call, launch,
// write or value of a method and any read or write of a field take it too. Under
// the bare name the first would never bind to a method again, and a bare name is
// never looked up among the fields. An edge stored before the form was recorded
// follows only these rules.
func restubStubForEdge(edge *graph.Edge, node *graph.Node, defaultStub string) (string, bool) {
	if edge != nil && edge.Meta != nil {
		if local, _ := edge.Meta[graph.JSLexicalRequireLocalMeta].(string); local != "" {
			return graph.UnresolvedMarker + local, local != node.Name
		}
	}
	member := graph.RecordedOnObject(edge)
	if edge != nil && !member {
		switch node.Kind {
		case graph.KindMethod:
			member = strings.HasSuffix(edge.FilePath, ".go") && slices.Contains([]graph.EdgeKind{graph.EdgeCalls, graph.EdgeSpawns, graph.EdgeWrites, graph.EdgeReferences}, edge.Kind)
		case graph.KindField:
			member = edge.Kind == graph.EdgeReads || edge.Kind == graph.EdgeWrites
		}
	}
	if member {
		return graph.UnresolvedMarker + "*." + node.Name, false
	}
	return defaultStub, false
}

// carriedJSImport decides a JS/TS importer's per-binding import of node, a
// definition in a re-parsed module, and returns the row to re-state, or nil.
//
// The import is recorded in the importer, which this save does not re-parse,
// so the eviction of node deletes the row and no pass re-derives it. The
// resolver binds `import { foo } from './lib'` to `<lib file>::foo` when that
// node exists and to the file node otherwise (resolveJSTSImportTarget). A
// signature or body change never matters. So the edge is kept as is while
// node's ID survives the reparse, and moved to the file while the file
// survives without it, as a whole index of the edited tree binds it.
func carriedJSImport(frontier restubFrontier, fileID string, node *graph.Node, edge *graph.Edge) *graph.Edge {
	if edge.To != node.ID || frontier.survivingIDs == nil || !closureJSTSPath(edge.FilePath) {
		return nil
	}
	if _, survives := frontier.survivingIDs[node.ID]; survives {
		return edge
	}
	if _, fileSurvives := frontier.survivingIDs[fileID]; !fileSurvives {
		return nil
	}
	moved := *edge
	moved.To = fileID
	moved.Meta = maps.Clone(edge.Meta)
	return &moved
}

// carriedPythonImport decides a Python importer's per-name import of node
// (`from mod import name`, an imports edge from the importer's file node), a
// definition in a re-parsed module, and reports whether to re-state the row
// as is.
//
// Like a JS/TS per-binding import, the row is recorded in the importer, which
// this save does not re-parse, so the eviction of node deletes it and no pass
// re-derives it. The resolver binds the edge to a module-level function or
// class by its module and name only (resolvePythonModuleExtern), so a body or
// signature change never matters: while node's ID survives the reparse with a
// kind that binding accepts, a whole index of the edited tree holds this row.
func carriedPythonImport(frontier restubFrontier, freshKinds map[string]graph.NodeKind, node *graph.Node, edge *graph.Edge) bool {
	if edge.To != node.ID || frontier.survivingIDs == nil || !pythonSourcePath(edge.FilePath) {
		return false
	}
	switch freshKinds[node.ID] {
	case graph.KindFunction, graph.KindType:
		return true
	}
	return false
}

// pythonSourcePath reports whether p is a Python source or stub file.
func pythonSourcePath(p string) bool {
	return strings.HasSuffix(p, ".py") || strings.HasSuffix(p, ".pyi")
}

// pythonFreshKinds is the kind of every node the stage's fresh extraction
// holds, by ID, or nil when the stage re-parses no Python file.
func pythonFreshKinds(stage *incrementalBatchStage) map[string]graph.NodeKind {
	if stage == nil || stage.result == nil || !pythonSourcePath(stage.graphPath) {
		return nil
	}
	nodes := extractionNodes(stage.result)
	out := make(map[string]graph.NodeKind, len(nodes))
	for _, n := range nodes {
		if n != nil && n.ID != "" {
			out[n.ID] = n.Kind
		}
	}
	return out
}

func repointReExportToFile(edge *graph.Edge, fileID, origName string) *graph.Edge {
	moved := *edge
	moved.To = fileID
	if moved.Meta != nil {
		moved.Meta = maps.Clone(moved.Meta)
	} else {
		moved.Meta = make(map[string]any, 1)
	}
	if _, hasBindings := moved.Meta["reexport_bindings"]; !hasBindings {
		if existing, _ := moved.Meta["reexport_original"].(string); existing == "" && origName != "" {
			moved.Meta["reexport_original"] = origName
		}
	}
	return &moved
}

func isNamespaceReExportEdge(e *graph.Edge) bool {
	if e == nil {
		return false
	}
	if ns, _ := e.Meta["reexport_namespace"].(bool); ns {
		return true
	}
	if e.Meta != nil {
		if _, hasBindings := e.Meta["reexport_bindings"]; hasBindings {
			return false
		}
		if orig, _ := e.Meta["reexport_original"].(string); orig != "" {
			return false
		}
		if wc, _ := e.Meta["reexport_wildcard"].(bool); wc {
			return false
		}
	}
	alias := e.Alias
	if alias == "" && e.Meta != nil {
		alias, _ = e.Meta["import_alias"].(string)
	}
	return alias != ""
}

func carriedReExportParts(e *graph.Edge) (bindings map[string]string, wildcard bool, namespace bool) {
	if e != nil && e.Meta != nil && e.Meta["type_only"] == true {
		return nil, false, false
	}
	if isNamespaceReExportEdge(e) {
		return nil, false, true
	}
	if e.Meta != nil {
		if wc, _ := e.Meta["reexport_wildcard"].(bool); wc || e.Meta[graph.StarReExportMeta] == true {
			wildcard = true
		}
		if raw, _ := e.Meta[graph.ImportBindingsMeta].(string); raw != "" {
			for pub, orig := range graph.JSBindingPairs(raw) {
				if pub != "" && orig != "" {
					if bindings == nil {
						bindings = make(map[string]string)
					}
					bindings[pub] = orig
				}
			}
		}
		if raw := e.Meta["reexport_bindings"]; raw != nil {
			switch m := raw.(type) {
			case map[string]any:
				for k, v := range m {
					if s, ok := v.(string); ok && k != "" && s != "" {
						if bindings == nil {
							bindings = make(map[string]string, len(m))
						}
						bindings[k] = s
					}
				}
			case map[string]string:
				for k, s := range m {
					if k != "" && s != "" {
						if bindings == nil {
							bindings = make(map[string]string, len(m))
						}
						bindings[k] = s
					}
				}
			}
		}
		if len(bindings) == 0 {
			if orig, _ := e.Meta["reexport_original"].(string); orig != "" {
				pub := e.Alias
				if pub == "" {
					pub, _ = e.Meta["import_alias"].(string)
				}
				if pub == "" {
					pub = orig
				}
				if bindings == nil {
					bindings = make(map[string]string, 1)
				}
				bindings[pub] = orig
			}
		}
	}
	if len(bindings) == 0 && !wildcard {
		wildcard = true
	}
	return bindings, wildcard, false
}

// mergeCarriedReExports deduplicates carried EdgeReExports sharing the same
// graph.EdgeIdentity (From, To, Kind, FilePath, Line) — for example when two
// symbols re-exported on the same line are deleted in one edit or across two
// edits and repointed onto their surviving target file. Colliding entries are
// merged into a fresh edge with deep-cloned Meta["reexport_bindings"] /
// Meta["reexport_wildcard"] without mutating any input edge or map in place.
func mergeCarriedReExports(carried []*graph.Edge) []*graph.Edge {
	if len(carried) < 2 {
		return carried
	}
	type mergedGroup struct {
		outIdx   int
		merged   bool
		bindings map[string]string
		wildcard bool
	}
	groups := make(map[graph.EdgeIdentity]*mergedGroup)
	out := make([]*graph.Edge, 0, len(carried))
	for _, edge := range carried {
		if edge == nil || edge.Kind != graph.EdgeReExports {
			out = append(out, edge)
			continue
		}
		id := graph.EdgeIdentityFor(edge)
		g, exists := groups[id]
		if !exists {
			groups[id] = &mergedGroup{outIdx: len(out)}
			out = append(out, edge)
			continue
		}
		if !g.merged {
			first := out[g.outIdx]
			b0, w0, _ := carriedReExportParts(first)
			g.bindings = b0
			g.wildcard = w0
			cloned := *first
			if cloned.Meta != nil {
				cloned.Meta = maps.Clone(cloned.Meta)
			} else {
				cloned.Meta = make(map[string]any)
			}
			out[g.outIdx] = &cloned
			g.merged = true
		}
		b, w, _ := carriedReExportParts(edge)
		if len(b) > 0 {
			if g.bindings == nil {
				g.bindings = make(map[string]string, len(b))
			}
			for pub, orig := range b {
				g.bindings[pub] = orig
			}
		}
		if w {
			g.wildcard = true
		}
		dst := out[g.outIdx]
		if len(g.bindings) > 0 || g.wildcard {
			delete(dst.Meta, "reexport_namespace")
			delete(dst.Meta, "reexport_original")
			delete(dst.Meta, "import_alias")
			delete(dst.Meta, graph.ImportBindingsMeta)
			delete(dst.Meta, "type_only")
			dst.Alias = ""
			if len(g.bindings) > 0 {
				bm := make(map[string]any, len(g.bindings))
				for pub, orig := range g.bindings {
					bm[pub] = orig
				}
				dst.Meta["reexport_bindings"] = bm
			} else {
				delete(dst.Meta, "reexport_bindings")
			}
			if g.wildcard {
				dst.Meta["reexport_wildcard"] = true
			} else {
				delete(dst.Meta, "reexport_wildcard")
			}
			if g.wildcard && len(g.bindings) == 0 {
				dst.Meta[graph.StarReExportMeta] = true
			} else {
				delete(dst.Meta, graph.StarReExportMeta)
			}
		}
	}
	return out
}

// restubIncomingRefsFromView parks the surviving in-edges of the reparsed
// files under `unresolved::<name>` so the incoming pass re-binds them, and
// returns the in-edges it deliberately did NOT park.
//
// The restub carries two jobs at once, and only the second one is gateable:
//
//  1. It rescues the edge from the eviction that follows. Both backends
//     delete every edge incident to a doomed node — the in-memory graph in
//     evictEdgesLocked's phase 2, SQLite in the `to_id IN (doomed)` DELETE —
//     including edges whose source file is untouched. Parking the edge under
//     a stub moves it off the doomed target first, which is why it survives.
//  2. It forces the incoming pass to re-decide the binding.
//
// For a symbol whose ID survives and whose contract did not change, (2) is
// pure write amplification: the edge is rewritten to the stub (one durable
// ReindexEdges row), walked by the incoming pass, and rewritten back to the
// same target (a second durable row), with StashRestubProvenance /
// RestoreRestubProvenance round-tripping the tier it never lost. This is the
// cost the n-th body-only edit of a widely-referenced file pays on every save.
//
// So the gate cannot simply skip the write: an unrestubbed edge is DELETED,
// not left alone. Those edges are returned instead, and
// commitStructuralIncrementalBatch re-states them in the same AddBatch as the
// fresh payload — one bulk insert, with the exact target, origin, tier,
// confidence and Meta the edge already had, and no incoming-pass work.
func restubIncomingRefsFromView(
	g graph.Store,
	stages []*incrementalBatchStage,
	view incrementalPriorView,
	markerBatch *reparsePendingEnrichmentBatch,
) ([]*graph.Edge, []string, error) {
	carried, npmConsumers, _, err := restubIncomingRefsFromViewWithCallers(g, stages, view, markerBatch)
	return carried, npmConsumers, err
}

// hasTrackedNpmIncoming reports whether restubTrackedNpmImportsFromView may
// write: a surviving importer's edge still carries an npm specifier.
func hasTrackedNpmIncoming(evicted map[string]struct{}, incoming map[string][]*graph.Edge) bool {
	for _, edges := range incoming {
		for _, edge := range edges {
			if edge == nil || edge.Meta == nil || stringMeta(edge.Meta, resolver.NpmImportSpecifierMeta) == "" {
				continue
			}
			if _, sourceEvicted := evicted[edge.From]; !sourceEvicted {
				return true
			}
		}
	}
	return false
}

// keptCarriedEdges is the part of carried an eviction may leave in place: an
// edge still read as-is from the prior view (so its row is unchanged) into a
// node the batch re-adds. The AddBatch that re-states carried ignores an edge
// already present, so a kept edge costs no write. A copy the restub rebuilt
// (an arg_of moved to its owner) or an edge it retargeted is re-added as before.
func keptCarriedEdges(carried []*graph.Edge, view incrementalPriorView, nodes []*graph.Node) []*graph.Edge {
	if len(carried) == 0 {
		return nil
	}
	readded := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		if n != nil {
			readded[n.ID] = struct{}{}
		}
	}
	prior := make(map[*graph.Edge]struct{})
	seen := make(map[string]struct{})
	var keep []*graph.Edge
	for _, e := range carried {
		if e == nil {
			continue
		}
		if _, ok := readded[e.To]; !ok {
			continue
		}
		if _, loaded := seen[e.To]; !loaded {
			seen[e.To] = struct{}{}
			for _, in := range view.inByNode[e.To] {
				prior[in] = struct{}{}
			}
		}
		if _, asRead := prior[e]; asRead {
			keep = append(keep, e)
		}
	}
	return keep
}

func restubIncomingRefsFromViewWithCallers(
	g graph.Store,
	stages []*incrementalBatchStage,
	view incrementalPriorView,
	markerBatch *reparsePendingEnrichmentBatch,
) ([]*graph.Edge, []string, []string, error) {
	carried, moves, npmConsumers, renamedCallers, err := planIncomingRestub(g, stages, view, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	markerBatch.recordRemovedMethodOwners(stages, view)
	applyRestubMoves(g, moves, markerBatch)
	return carried, npmConsumers, renamedCallers, nil
}

// planIncomingRestub is restubIncomingRefsFromViewWithCallers that returns the
// moves to the stubs instead of applying them, so the caller can commit them
// with the eviction they protect against: parked ahead of it, a reference
// loses the dataflow rows that follow it when the eviction then fails. It
// still writes the npm import parking, and calls fenceBeforeWrite, when set,
// ahead of that.
func planIncomingRestub(
	g graph.Store,
	stages []*incrementalBatchStage,
	view incrementalPriorView,
	fenceBeforeWrite func() error,
) ([]*graph.Edge, []graph.EdgeReindex, []string, []string, error) {
	evicted := structuralPriorIDs(stages)
	reparsed := reparsedPaths(stages)
	// An incoming dataflow source can be a placeholder with no node to
	// evict. Its recording file still owns it and will re-extract it.
	callerSurvives := func(edge *graph.Edge) bool {
		_, sourceEvicted := evicted[edge.From]
		_, siteReparsed := reparsed[edge.FilePath]
		return !sourceEvicted && !siteReparsed
	}
	if fenceBeforeWrite != nil && hasTrackedNpmIncoming(evicted, view.inByNode) {
		if err := fenceBeforeWrite(); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	npmConsumers, err := restubTrackedNpmImportsFromView(g, evicted, view.inByNode)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	var reindexes []graph.EdgeReindex
	var carried []*graph.Edge
	var renamedCallerSet map[string]struct{}
	carriedSeen := make(map[*graph.Edge]struct{})
	var priorNodes, freshNodes []*graph.Node
	saved := make(map[string]*parser.ExtractionResult, len(stages))
	for _, stage := range stages {
		priorNodes = append(priorNodes, stage.priorNodes...)
		freshNodes = append(freshNodes, extractionNodes(stage.result)...)
		saved[stage.graphPath] = stage.result
	}
	typeOwners := newGoTypeOwners(g, evicted, priorNodes, freshNodes)
	stated := statedSharedNodes(stages)
	sharedSurvives := func(end string, edge *graph.Edge) bool {
		_, endEvicted := evicted[end]
		_, siteReparsed := reparsed[edge.FilePath]
		return !endEvicted && !siteReparsed
	}
	reindexes = append(reindexes, typeOwners.linksToAddedTypes()...)
	reindexes = append(reindexes, typeOwners.membersOfNamesakes()...)
	reindexes = append(reindexes, luaCallsOfNamesakes(g, evicted, priorNodes, freshNodes, callerSurvives)...)
	reindexes = append(reindexes, usesOfAddedFields(g, evicted, freshNodes, callerSurvives)...)
	rustRenames := resolver.RustRenames(saved)
	frontiers := make([]restubFrontier, len(stages))
	for i, stage := range stages {
		frontier := restubFrontierForStage(stage, view)
		frontiers[i] = frontier
		rustMoves, marks := resolver.NewRustMoves(g, stage.result, rustRenames), resolver.NewTargetMarks(stage.priorNodes, extractionNodes(stage.result))
		// A skipped parse says nothing about the exports: restub as for
		// any other language and keep the callers' facts.
		jsModule := closureJSTSPath(stage.graphPath) && !parseSkipped(extractionNodes(stage.result))
		// Separator repair changes identity, not the declaration contract.
		// The normal shape/visibility/parameter gates still decide every carry.
		if frontier.survivingIDs != nil {
			for legacyID, id := range legacyReplacements(stage) {
				frontier.survivingIDs[legacyID] = frontier.survivingIDs[id]
			}
		}
		_, fileSurvives := frontier.survivingIDs[stage.graphPath]
		pyFreshKinds := pythonFreshKinds(stage)
		var fresh jsFreshImportIndex
		if jsModule && fileSurvives {
			// Deletion stages carry no result; nothing is carried then.
			fresh = newJSFreshImportIndex(extractionNodes(stage.result), nil)
		}
		var replay unchangedLocalArgumentReplay
		for _, node := range stage.priorNodes {
			if isSharedNode(node) {
				if links, owner := carrySharedNode(node, sharedNodeLinks(node, view.inByNode, view.outByNode), sharedSurvives, stated[node.ID], g.GetNode); len(links) > 0 {
					carried = append(carried, links...)
					if owner != nil {
						stage.sharedNodes = append(stage.sharedNodes, owner)
					}
					continue
				}
			}
			if jsModule && node != nil && (!fileSurvives || node.Kind != graph.KindFile) {
				carried, reindexes, stage.bindingCallers = partitionJSImports(view.inByNode[node.ID], evicted, fresh, node, fileSurvives, carriedSeen, carried, reindexes, stage.bindingCallers)
			}
			if node != nil && node.Kind == graph.KindFile {
				// Another file's import or re-export of this file is recorded
				// in the importer/barrel and names this file node, whose
				// identity (the path) survives its own reparse. The eviction
				// deletes the row and no pass of this save re-derives it — the
				// importer is not reparsed — so re-state it. Skip edges already
				// reindexed to external:: by restubTrackedNpmImportsFromView.
				if _, survives := frontier.survivingIDs[node.ID]; survives {
					for _, edge := range view.inByNode[node.ID] {
						if edge == nil || edge.To != node.ID {
							continue
						}
						membership := stage.keepCargoMember && edge.Kind == graph.EdgePackageWorkspaceMember
						if !membership && edge.Kind != graph.EdgeImports && edge.Kind != graph.EdgeReExports {
							continue
						}
						if _, sourceEvicted := evicted[edge.From]; sourceEvicted {
							continue
						}
						if _, duplicate := carriedSeen[edge]; !duplicate {
							carriedSeen[edge] = struct{}{}
							carried = append(carried, edge)
						}
					}
				} else {
					reindexes = parkRelativeFileLinks(view.inByNode[node.ID], node.ID, evicted, reindexes)
				}
				continue
			}
			if node != nil && node.Kind == graph.KindParam {
				// An argument another file passes into this parameter is
				// recorded in the caller and names the parameter's identity.
				// While the owner and its contract survive, the dataflow pass
				// re-derives the parameter under the same identity and the row
				// the eviction deletes is the one a whole index holds.
				if carryIntoParam(frontier, stage, node) {
					for _, edge := range view.inByNode[node.ID] {
						if edge == nil || !callerOwnedDataflowIn(edge.Kind) || graph.IsUnresolvedTarget(edge.To) {
							continue
						}
						if _, duplicate := carriedSeen[edge]; duplicate {
							continue
						}
						carriedEdge := edge
						if !callerSurvives(edge) {
							carriedEdge = replay.bind(stage, node, edge)
							if carriedEdge == nil {
								continue
							}
						}
						carriedSeen[edge] = struct{}{}
						carried = append(carried, carriedEdge)
					}
				} else {
					// The owner's contract changed: its callers' arguments
					// go back to the owner (argOfIntoSurvivingOwner) for the
					// affected-by pass to re-materialize.
					for _, edge := range view.inByNode[node.ID] {
						if edge == nil || !callerSurvives(edge) {
							continue
						}
						if moved := argOfIntoSurvivingOwner(frontier, node, edge); moved != nil {
							carried = append(carried, moved)
						}
					}
				}
				continue
			}
			if node == nil || node.Name == "" || !graph.IsReferenceableSymbol(node.Kind) {
				continue
			}
			restub := frontier.requiresRestub(node)
			defaultStub := graph.UnresolvedMarker + node.Name
			// The sites (file, line) of the references another file keeps
			// into this definition, and the repository prefix + stub their
			// placeholder carries: the dataflow edges keyed FROM the
			// definition at those sites follow the reference below.
			var refSites map[dataflowSourceSite]refSiteStub
			for _, edge := range view.inByNode[node.ID] {
				if edge == nil || !graph.IsResolvableRefEdge(edge.Kind) || graph.IsUnresolvedTarget(edge.To) {
					continue
				}
				if _, sourceEvicted := evicted[edge.From]; sourceEvicted {
					continue
				}
				if refSites == nil {
					refSites = make(map[dataflowSourceSite]refSiteStub)
				}
				site := dataflowSourceSite{filePath: edge.FilePath, line: edge.Line}
				edgeStub, _ := restubStubForEdge(edge, node, defaultStub)
				cand := refSiteStub{
					prefix: graph.RepoPrefixOfID(edge.From),
					stub:   edgeStub,
					isCall: edge.Kind == graph.EdgeCalls,
				}
				if cur, seen := refSites[site]; !seen {
					refSites[site] = cand
				} else if cand.isCall && !cur.isCall {
					refSites[site] = cand
				} else if cand.isCall == cur.isCall {
					candDefault := cand.stub == defaultStub
					curDefault := cur.stub == defaultStub
					if (candDefault && !curDefault) || (candDefault == curDefault && cand.stub < cur.stub) {
						refSites[site] = cand
					}
				}
			}
			if len(refSites) > 0 || !restub {
				for _, edge := range dataflowSourcesFollowingReferences(
					view.outByNode[node.ID], refSites, reparsed, restub) {
					if _, duplicate := carriedSeen[edge]; !duplicate {
						carriedSeen[edge] = struct{}{}
						carried = append(carried, edge)
					}
				}
			}
			for _, edge := range view.inByNode[node.ID] {
				if edge != nil && edge.Kind == graph.EdgeReExports {
					if _, sourceEvicted := evicted[edge.From]; !sourceEvicted && frontier.survivingIDs != nil && edge.To == node.ID {
						if _, survives := frontier.survivingIDs[node.ID]; survives {
							if _, duplicate := carriedSeen[edge]; !duplicate {
								carriedSeen[edge] = struct{}{}
								carried = append(carried, edge)
							}
						} else if _, fileSurvives := frontier.survivingIDs[stage.graphPath]; fileSurvives {
							carried = append(carried, repointReExportToFile(edge, stage.graphPath, node.Name))
						}
					}
					continue
				}
				if edge != nil && edge.Kind == graph.EdgeImports {
					if _, sourceEvicted := evicted[edge.From]; sourceEvicted {
						continue
					}
					if carriedPythonImport(frontier, pyFreshKinds, node, edge) {
						if _, duplicate := carriedSeen[edge]; !duplicate {
							carriedSeen[edge] = struct{}{}
							carried = append(carried, edge)
						}
						continue
					}
					switch kept := carriedJSImport(frontier, stage.graphPath, node, edge); {
					case kept == nil:
					case kept != edge:
						carried = append(carried, kept)
					default:
						if _, duplicate := carriedSeen[edge]; !duplicate {
							carriedSeen[edge] = struct{}{}
							carried = append(carried, edge)
						}
					}
					continue
				}
				if edge != nil && edge.Kind == graph.EdgeAccessesField {
					// A derived field access into a definition whose ID and
					// contract survive: its inputs (the source's carried
					// read/write edge, the field's identity and receiver) are
					// unchanged, so the row the eviction would delete is the
					// row the capability pass would derive. Re-state it
					// instead of losing it; the capability pass re-derives
					// the rest (captureCapabilityPrior's restoration set).
					if _, sourceEvicted := evicted[edge.From]; !sourceEvicted && !restub {
						if _, duplicate := carriedSeen[edge]; !duplicate {
							carriedSeen[edge] = struct{}{}
							carried = append(carried, edge)
						}
					}
					continue
				}
				if edge != nil && edge.Kind == graph.EdgeValueFlow {
					// A value another file assigns to this definition, a
					// field say. The assignment says nothing about the
					// contract, so the edge holds while the identity does.
					if _, duplicate := carriedSeen[edge]; !duplicate && !graph.IsUnresolvedTarget(edge.To) && callerSurvives(edge) {
						carriedSeen[edge] = struct{}{}
						if _, survives := frontier.survivingIDs[node.ID]; survives {
							carried = append(carried, edge)
						} else {
							carried = append(carried, valueFlowToName(edge, node))
						}
					}
					continue
				}
				if rustOverride(edge) {
					if !callerSurvives(edge) {
						continue
					}
					if _, survives := frontier.survivingIDs[node.ID]; survives {
						if _, duplicate := carriedSeen[edge]; !duplicate {
							carriedSeen[edge] = struct{}{}
							carried = append(carried, edge)
						}
					} else if move := openRustOverride(g, edge, node); move != nil {
						reindexes = append(reindexes, *move)
					}
					continue
				}
				if edge != nil && callerOwnedDataflowIn(edge.Kind) {
					// A dataflow edge another file records into this
					// definition (an argument it passes, a value a closure
					// captures) is derived from that file's source and the
					// target's identity alone. While the identity and the
					// contract survive, the row the eviction would delete is
					// the row a whole index of the edited tree holds, and no
					// pass of this save re-derives it: re-state it.
					if !restub && !graph.IsUnresolvedTarget(edge.To) && callerSurvives(edge) {
						if _, duplicate := carriedSeen[edge]; !duplicate {
							carriedSeen[edge] = struct{}{}
							carried = append(carried, edge)
						}
					}
					continue
				}
				if edge == nil || graph.IsUnresolvedTarget(edge.To) {
					continue
				}
				if _, sourceEvicted := evicted[edge.From]; sourceEvicted {
					continue
				}
				if graph.EdgeKeptByOtherFile(edge.Kind) {
					// Derived from the other file and the identity alone, so
					// it holds while the identity does, whatever its contract.
					// A tests edge follows its call instead: when that is
					// decided again, so is the edge.
					if _, survives := frontier.survivingIDs[node.ID]; survives && !typeOwners.movedInFile(edge, node) {
						if _, duplicate := carriedSeen[edge]; !duplicate && (edge.Kind != graph.EdgeTests || !restub) {
							carriedSeen[edge] = struct{}{}
							carried = append(carried, edge)
						}
						continue
					}
					move, park := linkOffLostTarget(edge, node, typeOwners)
					if move != nil {
						reindexes = append(reindexes, *move)
					}
					if !park {
						continue
					}
				} else if !graph.IsResolvableRefEdge(edge.Kind) {
					continue
				}
				oldTo := edge.To
				if restub && jsModule && parkExactCall(edge) {
					stage.bindingCallers = append(stage.bindingCallers, edge.FilePath)
					reindexes = append(reindexes, graph.EdgeReindex{Edge: edge, OldTo: oldTo})
					continue
				}
				if !restub {
					if _, duplicate := carriedSeen[edge]; duplicate {
						continue
					}
					carriedSeen[edge] = struct{}{}
					carried = append(carried, edge)
					continue
				}
				if parkSQLCallsite(edge) {
					reindexes = append(reindexes, graph.EdgeReindex{Edge: edge, OldTo: oldTo})
					continue
				}
				edgeStub, isRenamed := restubStubForEdge(edge, node, defaultStub)
				if isRenamed {
					edge.To = edgeStub
					edge.CrossRepo = false
					edge.Origin, edge.Tier, edge.Confidence, edge.ConfidenceLabel = "", "", 0, ""
					delete(edge.Meta, "resolution")
					delete(edge.Meta, graph.EdgeMetaResolveTerminal)
					delete(edge.Meta, graph.EdgeMetaResolveTerminalReason)
					if callerFile := edgeCallerFile(g, edge); callerFile != "" {
						if renamedCallerSet == nil {
							renamedCallerSet = make(map[string]struct{})
						}
						renamedCallerSet[callerFile] = struct{}{}
					}
				} else {
					graph.StashRestubProvenance(edge)
					if !frontier.survivingIDs.keeps(node) {
						marks.Note(edge, node)
						rustMoves.Park(edge, node)
					} else if marks.Shifted(node) {
						marks.Note(edge, node)
					} else {
						graph.MarkRestub(edge, "", node.FilePath) // it follows its target of today from now on
					}
					edge.To = goModuleRestubTarget(edge, edgeStub)
					if edge.To != edgeStub {
						edge.CrossRepo, edge.ConfidenceLabel = false, ""
					}
				}
				reindexes = append(reindexes, graph.EdgeReindex{Edge: edge, OldTo: oldTo})
			}
		}
	}
	var renamedCallers []string
	if len(renamedCallerSet) > 0 {
		renamedCallers = sortedStringKeys(renamedCallerSet)
	}
	carried = dataflowOffLostTargets(carried, stages, frontiers, evicted)
	return mergeCarriedReExports(canonicalizeLegacyCarried(stages, evicted, carried)), reindexes, npmConsumers, renamedCallers, nil
}

// applyRestubMoves parks the references a restub planned.
func applyRestubMoves(g graph.Store, moves []graph.EdgeReindex, markerBatch *reparsePendingEnrichmentBatch) {
	markerBatch.recordMethodOwners(moves)
	moves = mergeRestubbedMemberCalls(g, moves)
	markerBatch.recordDropped(graph.ApplyEdgeReindexes(g, moves))
	recordParkedReferences(g, moves)
}

// dataflowSourceSite is a reference's site: the file that records it and its
// line.
type dataflowSourceSite struct {
	filePath string
	line     int
}

type refSiteStub struct {
	prefix string
	stub   string
	isCall bool
}

// reparsedPaths lists the graph paths replaced by the batch, including any
// legacy paths it is migrating to canonical spellings.
func reparsedPaths(stages []*incrementalBatchStage) map[string]struct{} {
	out := make(map[string]struct{}, len(stages))
	for _, stage := range stages {
		if stage != nil {
			out[stage.graphPath] = struct{}{}
			if stage.legacyPath != "" {
				out[stage.legacyPath] = struct{}{}
			}
		}
	}
	return out
}

// dataflowSourcesFollowingReferences decides the edges another file records
// FROM a re-parsed definition, and returns the rows to re-state.
//
// The eviction of the re-parsed file deletes every edge out of the
// definition, including rows recorded in files this save does not re-parse
// (the value a caller's file takes from it: value_flow, returns_to, and
// arg_of when its result is passed on), and no pass of the save re-derives
// them. They are derived from the recording file's source and the
// definition's identity:
//
//   - the definition's identity and contract survive (no restub): a whole
//     index of the edited tree holds exactly these rows, so all of them are
//     re-stated — the whole set, so a store that composes the re-stated
//     source over the layer below sees it unchanged;
//   - the references into it are parked under the name's stub: a whole index
//     keys a dataflow edge (arg_of, value_flow) from the placeholder of the
//     reference at its site and moves it to what the reference binds to, so
//     the dataflow rows at a parked reference's site are re-stated keyed from
//     the stub's placeholder, and the incoming leg's placeholder move
//     re-points them to whatever the reference binds to — or leaves them on
//     the placeholder, as a whole index does, when it stays unresolved.
//
// The rows ride the re-stated batch after the eviction (never a reindex of the
// doomed row, whose identity refresh would void the mutation receipt). Rows
// recorded in a re-parsed file are left alone: its fresh extraction re-emits
// them.
func dataflowSourcesFollowingReferences(
	out []*graph.Edge,
	refSites map[dataflowSourceSite]refSiteStub,
	reparsed map[string]struct{},
	restub bool,
) []*graph.Edge {
	var restate []*graph.Edge
	for _, edge := range out {
		if edge == nil || edge.FilePath == "" {
			continue
		}
		if _, own := reparsed[edge.FilePath]; own {
			continue
		}
		if !restub {
			restate = append(restate, edge)
			continue
		}
		if !graph.PlaceholderSourceKind(edge.Kind) {
			continue
		}
		siteStub, atReference := refSites[dataflowSourceSite{filePath: edge.FilePath, line: edge.Line}]
		if !atReference {
			continue
		}
		parked := *edge
		parked.From = siteStub.stub
		if siteStub.prefix != "" {
			parked.From = siteStub.prefix + "/" + siteStub.stub
		}
		restate = append(restate, &parked)
	}
	return restate
}

// callerOwnedDataflowIn reports the dataflow edge kinds a caller's file records
// into a definition elsewhere, re-stated by the restub step while the
// definition's identity and contract survive.
func callerOwnedDataflowIn(kind graph.EdgeKind) bool {
	return kind == graph.EdgeArgOf || kind == graph.EdgeCaptures
}

func evictFilesBatched(g graph.Store, paths []string) (int, int) {
	paths = appendUniqueSorted(nil, paths...)
	// Only the caller's own spellings are evicted. Rows a pre-fix binary
	// wrote under a re-spelled path are healed once, by schema migration
	// v13 (purgeLegacyCoverageSpellings): sweeping a twin spelling here
	// would route it through endpoint-touch eviction, which cannot tell a
	// shared coverage target (a license, a team, a module) from a
	// per-file artifact and so would take other files' valid edges with
	// it — or miss the stale ones, depending on which file the shared
	// node happened to be anchored to.
	if len(paths) == 0 {
		return 0, 0
	}
	var nodes, edges int
	if batch, ok := g.(graph.FileBatchEvicter); ok {
		nodes, edges = batch.EvictFiles(paths)
	} else {
		for _, path := range paths {
			n, e := g.EvictFile(path)
			nodes += n
			edges += e
		}
	}
	return nodes, edges + evictDetachedRecordedEdges(g, paths)
}

// evictDetachedRecordedEdges removes the edges recorded in paths that the
// file eviction leaves behind. The eviction takes every edge touching one of
// the files' nodes; these touch none, so a re-parse used to keep them next to
// the fresh extraction's rows: the old site's row survived an edit that moved
// it to another line, which a whole index never shows. Two groups go:
//
//   - dataflow edges (arg_of, value_flow, returns_to). Only the parser writes
//     them, for the file they are recorded in, and later passes only move
//     their ends, so a field of one file passed to a function of another
//     leaves both ends outside the recording file;
//   - edges whose source is no node: a call's placeholder, or the stdlib /
//     dependency stub it was moved to.
//
// Every other kind stays. Another pass can own such a row (a co_change pair
// of two other files, say), and the re-parse would not write it again.
//
// It runs after the eviction, when the paths are covered, so a writer that
// tracks ownership by recording file owns these rows.
func evictDetachedRecordedEdges(g graph.Store, paths []string) int {
	recorded, _ := graph.EdgesRecordedAt(g, paths)
	var doomed []*graph.Edge
	for _, edge := range recorded {
		if edge != nil && (graph.IsDataflowKind(edge.Kind) || graph.DetachedEdgeSource(edge.From)) {
			doomed = append(doomed, edge)
		}
	}
	if len(doomed) == 0 {
		return 0
	}
	return graph.RemoveEdgesExact(g, doomed)
}

// deleteStaleSymbolFTS leaves surviving documents for the upsert to compare
// with their final tokens. Only exact, still-searchable IDs in the accepted
// replacement can keep a prior document.
func (idx *Indexer) deleteStaleSymbolFTS(priorIDs []string, freshNodes []*graph.Node) {
	if len(priorIDs) == 0 {
		return
	}
	if _, ok := idx.graph.(graph.SymbolFTSBatchDeleter); !ok {
		return
	}
	if _, ok := idx.graph.(graph.SymbolFTSBatchUpserter); !ok || len(freshNodes) == 0 {
		idx.deleteSymbolFTS(priorIDs)
		return
	}
	survivors := make(map[string]struct{}, len(freshNodes))
	for _, node := range freshNodes {
		if node != nil && idx.shouldIndexForSearch(node) {
			survivors[node.ID] = struct{}{}
		}
	}
	stale := priorIDs[:0]
	for _, id := range priorIDs {
		if _, retained := survivors[id]; !retained {
			stale = append(stale, id)
		}
	}
	idx.deleteSymbolFTS(stale)
}

func (idx *Indexer) deleteSymbolFTS(nodeIDs []string) {
	if deleter, ok := idx.graph.(graph.SymbolFTSBatchDeleter); ok {
		if err := deleter.BatchDeleteSymbolFTS(nodeIDs); err != nil {
			idx.logger.Debug("indexer: backend FTS batch delete failed", zap.Error(err))
		}
	}
}

func (idx *Indexer) upsertIncrementalFTS(stages []*incrementalBatchStage) {
	batcher, ok := idx.graph.(graph.SymbolFTSBatchUpserter)
	if !ok {
		return
	}
	var items []graph.SymbolFTSItem
	for _, stage := range stages {
		for _, node := range stage.searchNodes() {
			if !idx.shouldIndexForSearch(node) {
				continue
			}
			items = append(items, graph.SymbolFTSItem{
				NodeID: node.ID, Tokens: ftsTokensFor(node, idx.projectName),
			})
		}
	}
	if err := batcher.BatchUpsertSymbolFTS(items); err != nil {
		idx.logger.Debug("indexer: backend FTS batch upsert failed",
			zap.Int("symbols", len(items)), zap.Error(err))
	}
}

func (idx *Indexer) replaceIncrementalContentBatch(stages []*incrementalBatchStage) {
	searcher := idx.contentSearcher()
	if searcher == nil || len(stages) == 0 {
		return
	}
	replacements := make([]graph.ContentFTSFileReplacement, 0, len(stages))
	for _, stage := range stages {
		replacements = append(replacements, graph.ContentFTSFileReplacement{
			FilePath: stage.graphPath,
			Items:    collectContentItems(stage.result.Nodes),
		})
	}
	if writeFiles := incrementalContentFileWriter(searcher); writeFiles != nil {
		if err := writeFiles(idx.repoPrefix, replacements); err != nil {
			idx.logger.Warn("indexer: batched incremental content replacement failed; retaining full text",
				zap.Int("files", len(replacements)), zap.Error(err))
			return
		}
		for _, stage := range stages {
			for _, node := range stage.result.Nodes {
				if isContentNode(node) {
					leanContentNode(node)
				}
			}
		}
		return
	}
	for _, stage := range stages {
		idx.replaceContentSections(stage.graphPath, stage.result.Nodes, false)
	}
}

func (idx *Indexer) persistIncrementalSidecars(stages []*incrementalBatchStage) {
	if len(stages) == 0 {
		return
	}
	fileRows := make([]graph.FileMetaRow, 0, len(stages))
	constFiles := make([]string, 0, len(stages))
	var constRows []graph.ConstantValueRow
	for _, stage := range stages {
		if row, ok := idx.prepareFileMeta(stage.relPath, stage.src, stage.result); ok {
			fileRows = append(fileRows, row)
		}
		rows, _ := idx.prepareConstValues(stage.result)
		constRows = append(constRows, rows...)
		constFiles = append(constFiles, stage.graphPath)
	}
	idx.persistFileMetaRows(idx.graph, fileRows)
	idx.persistConstantValueRows(idx.graph, constFiles, constRows)
}

// persistInertFileMeta writes the metadata rows of inert files whose stored
// row no longer describes their bytes. An inert save restates no graph rows,
// but the row's content hash and size are what every reader compares with
// the file to prove its indexed bytes; left behind, the file looks moved to
// them for good, while its equal mtime keeps the census from reading it.
// The write is one upsert, so a failure leaves the prior rows in place; it
// returns the files whose rows were not written with the error.
func (idx *Indexer) persistInertFileMeta(inertMeta map[string]graph.FileMetaRow) ([]string, error) {
	fw, ok := idx.graph.(graph.FileMetaWriter)
	if !ok || len(inertMeta) == 0 {
		return nil, nil
	}
	paths := make([]string, 0, len(inertMeta))
	for _, row := range inertMeta {
		paths = append(paths, row.FilePath)
	}
	// A failed read leaves stored empty and writes every row, the safe side.
	var stored map[string]graph.FileMetaRow
	if reader, ok := idx.graph.(graph.FileMetaPathReader); ok {
		stored, _ = reader.FileMetasByPaths(idx.repoPrefix, paths)
	}
	rows := make([]graph.FileMetaRow, 0, len(inertMeta))
	files := make([]string, 0, len(inertMeta))
	for filePath, row := range inertMeta {
		if prior, found := stored[row.FilePath]; found && prior.ContentHash == row.ContentHash && prior.Size == row.Size {
			continue
		}
		rows = append(rows, row)
		files = append(files, filePath)
	}
	if err := fw.SetFileMetas(idx.repoPrefix, rows); err != nil {
		return files, fmt.Errorf("persist inert file metadata: %w", err)
	}
	return nil, nil
}

// withoutReceipts drops the receipts of the given files.
func withoutReceipts(receipts []fileReadReceipt, files []string) []fileReadReceipt {
	drop := make(map[string]struct{}, len(files))
	for _, filePath := range files {
		drop[filePath] = struct{}{}
	}
	kept := receipts[:0]
	for _, receipt := range receipts {
		if _, dropped := drop[receipt.absPath]; !dropped {
			kept = append(kept, receipt)
		}
	}
	return kept
}

// recordFileReadVersionsBatched advances only receipts whose exact parsed
// version is still on disk after the graph/sidecar commit. One os.Stat per file
// is required to close the concurrent-write window; persistence remains one
// set-oriented SQLite write for the whole bounded chunk.
//
// A sample-pinned working-tree build (Indexer.contentProof) keeps a receipt a
// later save made stale when the bytes it parsed are its sample's content for
// the file: the payload describes the sample, which is the state the build
// publishes, so the save is the next build's change rather than a tear of this
// one. Its own version is still the one stamped. A receipt whose bytes are
// not the sample's content for a file the sample holds tears the build at
// once, however settled the file looks: the save landed between the sample
// and the read, so the payload can never pass the fence.
func (idx *Indexer) recordFileReadVersionsBatched(receipts []fileReadReceipt) (fresh, stale []string) {
	if len(receipts) == 0 {
		return nil, nil
	}
	mtimes := make(map[string]int64, len(receipts))
	keep := func(receipt fileReadReceipt) {
		idx.contentProof.record(receipt.absPath, receipt.rawSHA256)
		if receipt.readVersion.valid {
			mtimes[receipt.mtimeKey] = receipt.readVersion.mtime
		}
		fresh = append(fresh, receipt.absPath)
		idx.noteFileIndexFailure(receipt.absPath, nil)
	}
	// A torn read is recorded unproven, except bytes that contradict the
	// sample, which stay recorded so the fence refuses them too.
	tear := func(receipt fileReadReceipt, err error) {
		sum := ""
		if idx.contentProof.contradicts(receipt.absPath, receipt.rawSHA256) {
			sum = receipt.rawSHA256
		}
		idx.contentProof.record(receipt.absPath, sum)
		idx.noteFileIndexFailure(receipt.absPath, err)
		stale = append(stale, receipt.absPath)
	}
	for _, receipt := range receipts {
		if !receipt.readVersion.valid {
			if idx.contentProof.holdsSample(receipt.absPath, receipt.rawSHA256) {
				keep(receipt)
				continue
			}
			tear(receipt, errFileVersionChanged)
			continue
		}
		if receipt.readVersion.snapshot {
			// Read from an immutable content source: nothing on disk to
			// restat, and no working-tree mtime to advance the ledger to.
			fresh = append(fresh, receipt.absPath)
			idx.noteFileIndexFailure(receipt.absPath, nil)
			continue
		}
		current, err := os.Stat(receipt.absPath)
		if err != nil {
			tear(receipt, err)
			continue
		}
		if !sameFileVersion(receipt.readVersion.info, current) {
			if idx.contentProof.holdsSample(receipt.absPath, receipt.rawSHA256) {
				keep(receipt)
				continue
			}
			tear(receipt, errFileVersionChanged)
			continue
		}
		if idx.contentProof.contradicts(receipt.absPath, receipt.rawSHA256) {
			tear(receipt, errFileVersionChanged)
			continue
		}
		keep(receipt)
		receipt.readVersion.relationsRead.accept(receipt.absPath, receipt.readVersion)
	}
	if len(mtimes) == 0 {
		return fresh, stale
	}
	idx.mtimeMu.Lock()
	idx.ensureFileMtimesWritableLocked()
	for path, mtime := range mtimes {
		idx.fileMtimes[path] = mtime
	}
	idx.mtimeMu.Unlock()
	if writer, ok := idx.graph.(graph.FileMtimeWriter); ok {
		if err := writer.BulkSetFileMtimes(idx.repoPrefix, mtimes); err != nil {
			idx.markFileMtimePersistenceDirty()
			idx.logger.Warn("persist file mtimes failed",
				zap.String("repo", idx.repoPrefix), zap.Int("files", len(mtimes)), zap.Error(err))
		}
	}
	return fresh, stale
}

func (idx *Indexer) materializeDataflowParamsForStages(stages []*incrementalBatchStage) {
	fromSet := make(map[string]struct{})
	fileSet := make(map[string]struct{}, len(stages))
	for _, stage := range stages {
		fileSet[stage.graphPath] = struct{}{}
		for _, node := range stage.result.Nodes {
			if node != nil && node.ID != "" {
				fromSet[node.ID] = struct{}{}
			}
		}
		for _, edge := range stage.result.Edges {
			if edge != nil && (edge.Kind == graph.EdgeArgOf || edge.Kind == graph.EdgeReturnsTo) && edge.From != "" {
				fromSet[edge.From] = struct{}{}
			}
		}
	}
	froms := make([]string, 0, len(fromSet))
	for id := range fromSet {
		froms = append(froms, id)
	}
	var edges []*graph.Edge
	for _, outgoing := range idx.graph.GetOutEdgesByNodeIDs(froms) {
		for _, edge := range outgoing {
			if edge == nil {
				continue
			}
			if _, changedFile := fileSet[edge.FilePath]; !changedFile {
				continue
			}
			if edge.Kind == graph.EdgeArgOf || edge.Kind == graph.EdgeReturnsTo {
				edges = append(edges, edge)
			}
		}
	}
	rewriteDataflowBatchLegs(idx.graph, edges, nil, idx.dataflowParams, nil)
}

// materializeDataflowParamsForFiles is the receipt-frontier counterpart of the
// stage helper above. It reconstructs the small amount of post-resolve state it
// needs from SQLite in bounded set-oriented reads, so a 1,000-file branch
// switch does not retain 1,000 parse trees or issue one query per file.
func (idx *Indexer) materializeDataflowParamsForFiles(graphPaths []string) {
	graphPaths = appendUniqueSorted(nil, graphPaths...)
	legs := newRefFactLegs(idx.writeCounterMark)
	writes := idx.writeCounterMark()
	defer func() {
		if idx.logger != nil && len(graphPaths) > 0 {
			fields := append(legs.fields(len(graphPaths)), writeCounterFields("dataflow_", idx.writeCounterMark().Since(writes))...)
			if p := idx.dataflowParams; p != nil {
				fields = append(fields, zap.Int("param_hits", p.hits), zap.Int("param_misses", p.misses))
			}
			idx.logger.Info("dataflow: params materialized", fields...)
		}
	}()
	for start := 0; start < len(graphPaths); start += deletedBatchFiles {
		end := min(start+deletedBatchFiles, len(graphPaths))
		paths := graphPaths[start:end]
		edges := callDataflowEdgesAt(idx.graph, paths)
		legs.lap("out_edges")
		rewriteDataflowBatchLegs(idx.graph, edges, legs, idx.dataflowParams, nil)
	}
}

func (idx *Indexer) enrichAndMarkIncrementalStages(
	stages []*incrementalBatchStage,
	markerBatch *reparsePendingEnrichmentBatch,
) {
	providersPresent := idx.semanticMgr != nil && idx.semanticMgr.Enabled() && idx.semanticMgr.HasProviders()
	pending := make(map[string]bool, len(stages))
	eligible := make([]*incrementalBatchStage, 0, len(stages))
	for _, stage := range stages {
		omitSecondarySourceScans := extractionDispositionFor(stage.result).omitSecondarySourceScans()
		pending[stage.graphPath] = providersPresent && !omitSecondarySourceScans
		if !omitSecondarySourceScans {
			eligible = append(eligible, stage)
		}
	}
	watchEnrichment := providersPresent && len(eligible) > 0 &&
		!idx.deferGlobalPasses.Load() && idx.semanticMgr.EnrichesOnWatch() &&
		(markerBatch == nil || !markerBatch.deferResolverCatchup)
	if watchEnrichment {
		paths := make([]string, 0, len(eligible))
		for _, stage := range eligible {
			paths = append(paths, stage.graphPath)
		}
		idx.observeIncrementalCatchup("semantic", paths)
		byLanguage := make(map[string][]string)
		for _, stage := range eligible {
			language := ""
			for _, node := range stage.result.Nodes {
				if node != nil && node.Kind == graph.KindFile {
					language = node.Language
					break
				}
			}
			if language != "" {
				byLanguage[language] = append(byLanguage[language], stage.graphPath)
			}
		}
		for language, paths := range byLanguage {
			if _, err := idx.semanticMgr.EnrichFiles(
				idx.graph, idx.repoPrefix, idx.rootPath, language, paths,
			); err != nil {
				idx.logger.Debug("indexer: batched incremental semantic enrichment failed",
					zap.String("language", language), zap.Int("files", len(paths)), zap.Error(err))
				continue
			}
			for _, path := range paths {
				pending[path] = false
			}
		}
	}
	for graphPath, value := range pending {
		if value {
			continue // stamped in the structural fact write
		}
		if markerBatch == nil {
			idx.setReparsePendingEnrichment(graphPath, value)
			continue
		}
		if markerBatch.add(graphPath, value) {
			idx.flushReparsePendingEnrichment(markerBatch)
		}
	}
}

// priorSymbolShapesFromView returns the per-stable-key PRE-EDIT shapes of one
// stage's referenceable definitions — the only part of the affected-by
// snapshot the restub frontier reads.
//
// It prefers the snapshot the affected-by pass already built for this stage
// (byte-identical: snapshotAffectedByFromView composes its shapes with the
// same loop semanticShapeSet runs, over the same adjacency). When there is
// none, it derives the shapes alone rather than rebuilding the whole snapshot,
// whose refSources walk is O(in-edges of every prior node) and whose idsByKey
// the frontier never consults.
//
// An empty result means the stage defines no referenceable symbol, which is
// exactly the condition snapshotAffectedByFromView reports by returning nil.
func priorSymbolShapesFromView(
	stage *incrementalBatchStage,
	view incrementalPriorView,
) map[string]symbolShape {
	if stage == nil {
		return nil
	}
	if stage.abSnap != nil {
		return stage.abSnap.symbols
	}
	refNodes := semanticShapeNodes(stage.priorNodes)
	if len(refNodes) == 0 {
		return nil
	}
	return semanticShapeSet(refNodes, symbolShapeAdjacency{
		inEdges:  view.inByNode,
		outEdges: view.outByNode,
		nodes:    view.nodesByID,
	})
}

func snapshotAffectedByFromView(nodes []*graph.Node, view incrementalPriorView) *affectedBySnapshot {
	ownIDs := make(map[string]struct{}, len(nodes))
	for _, node := range nodes {
		if node != nil {
			ownIDs[node.ID] = struct{}{}
		}
	}
	refNodes := semanticShapeNodes(nodes)
	if len(refNodes) == 0 {
		return nil
	}
	adj := symbolShapeAdjacency{
		inEdges: view.inByNode, outEdges: view.outByNode,
		nodes: view.nodesByID,
	}
	snap := &affectedBySnapshot{
		symbols:    semanticShapeSet(refNodes, adj),
		refSources: make(map[string]map[string]struct{}),
		idsByKey:   make(map[string][]string),
	}
	keyByID := make(map[string]string, len(refNodes))
	for _, node := range refNodes {
		key := stableSymbolKey(node)
		snap.idsByKey[key] = append(snap.idsByKey[key], node.ID)
		keyByID[node.ID] = key
	}
	for nodeID, key := range keyByID {
		for _, edge := range view.inByNode[nodeID] {
			if edge == nil || !graph.IsResolvableRefEdge(edge.Kind) {
				continue
			}
			if _, own := ownIDs[edge.From]; own {
				continue
			}
			if snap.refSources[key] == nil {
				snap.refSources[key] = make(map[string]struct{})
			}
			snap.refSources[key][edge.From] = struct{}{}
		}
	}
	return snap
}

func affectedByDeltaFromExtraction(
	snap *affectedBySnapshot,
	nodes []*graph.Node,
	edges []*graph.Edge,
) []string {
	if snap == nil {
		return nil
	}
	nodes, edges = storedExtractionIdentities(nodes, edges)
	return semanticShapeDelta(snap.symbols, semanticShapeSet(nodes, symbolShapeAdjacencyFromExtraction(nodes, edges)))
}

// affectedByBatchPlan is the file set one affected-by pass will re-resolve,
// plus everything needed to bound that set and to say so when the bound bites.
// They travel together on purpose: a consumer that acts on the files has to be
// able to tell a complete fan-out from a truncated one.
type affectedByBatchPlan struct {
	files []string
	// maxFiles is the whole-batch bound this plan must be cut to. It rides on
	// the plan so every site that applies the bound applies the SAME one
	// without needing the Indexer's config in hand.
	maxFiles int
	// notify surfaces a cut. It is stamped by planAffectedByStages — the one
	// constructor that holds the Indexer — so the fact is reported wherever
	// the bound is applied, including at call sites that discard the bounded
	// plan (indexer.go's exceptional-file merge does exactly that).
	//
	// "Reported" now means carried, not logged: reportAffectedByTruncation
	// puts the fact on the MUTATION RECEIPT of the window the pass is running
	// in (affected_by.go carryAffectedByTruncationOnReceipt) and on the
	// per-mutation observation the calling watcher is holding
	// (observeDerivedFanoutPass). Every batch site that applies this bound —
	// reresolveAffectedByStages and mergeDeferredAffected, both reached from
	// commitStructuralIncrementalBatch — runs inside both, so a plan built
	// without this stamp loses the mutation's verdict as well as the log line.
	notify func(affectedByTruncation)
	// truncation is the completeness fact for this plan: zero until the bound
	// has been applied, set once it has.
	truncation affectedByTruncation
}

// bounded applies the whole-batch bound, reports a cut exactly once, and
// returns the plan the pass will actually execute. p.files must already be
// sorted.
func (p affectedByBatchPlan) bounded() affectedByBatchPlan {
	files, truncation := boundAffectedByFiles(p.files, p.maxFiles)
	// Notify on EVERY application, not only on a cut. reportAffectedByTruncation
	// still logs and carries the truncated case alone; what the complete case
	// adds is the fact that this pass ran at all, which is the only thing that
	// lets a caller tell a finished fan-out from one that was never attempted.
	if p.notify != nil {
		p.notify(truncation)
	}
	return affectedByBatchPlan{
		files: files, maxFiles: p.maxFiles, notify: p.notify, truncation: truncation,
	}
}

// mergeDeferredAffected folds one structural chunk's affected set into the
// batch-wide union and re-applies the whole-batch bound to the accumulated
// result, returning the cumulative plan.
//
// Re-applying the bound on every merge is what makes this a bound on the
// BATCH rather than on the chunk: a deferred reindex commits its stages in
// chunks, and a per-chunk bound over C chunks re-resolves — and re-persists
// reference facts for — up to C*cap files. Because the bound keeps the
// lexicographically smallest cap entries, pruning incrementally lands on
// exactly the set one bound over the complete union would have kept.
//
// The pruned entries leave the carrier too. Leaving them would let a file the
// bound already rejected re-enter on the next merge and push the union back
// over the cap.
func (b *reparsePendingEnrichmentBatch) mergeDeferredAffected(
	plan affectedByBatchPlan,
) affectedByBatchPlan {
	if b == nil {
		return plan.bounded()
	}
	if len(plan.files) > 0 && b.deferredAffectedFiles == nil {
		b.deferredAffectedFiles = make(map[string]struct{}, len(plan.files))
	}
	for _, filePath := range plan.files {
		if filePath != "" {
			b.deferredAffectedFiles[filePath] = struct{}{}
		}
	}
	union := b.deferredAffectedUnion()
	union.maxFiles, union.notify = plan.maxFiles, plan.notify
	bounded := union.bounded()
	if bounded.truncation.Truncated {
		kept := make(map[string]struct{}, len(bounded.files))
		for _, filePath := range bounded.files {
			kept[filePath] = struct{}{}
		}
		b.deferredAffectedFiles = kept
	}
	return bounded
}

// deferredAffectedUnion is the accumulated union in sorted order.
func (b *reparsePendingEnrichmentBatch) deferredAffectedUnion() affectedByBatchPlan {
	if b == nil {
		return affectedByBatchPlan{}
	}
	files := make([]string, 0, len(b.deferredAffectedFiles))
	for filePath := range b.deferredAffectedFiles {
		files = append(files, filePath)
	}
	sort.Strings(files)
	return affectedByBatchPlan{files: files}
}

// deferredAffectedPlan is what the deferred resolution catch-up executes. The
// union it returns is already bounded and already reported:
// mergeDeferredAffected re-applies the whole-batch bound on every chunk, so
// the catch-up — which also persists reference facts for these files — never
// widens past the cap, and the cut is not reported a second time here.
func (b *reparsePendingEnrichmentBatch) deferredAffectedPlan() affectedByBatchPlan {
	return b.deferredAffectedUnion()
}

// takeForeignDeferredAffected removes and returns any deferred affected files
// owned by another repository that appear in foreignGroups. Returns nil with
// zero allocations when b is nil, repoPrefix is empty, or no deferred affected
// files match.
func (b *reparsePendingEnrichmentBatch) takeForeignDeferredAffected(repoPrefix string, foreignGroups ...[]string) []string {
	if b == nil || repoPrefix == "" || len(b.deferredAffectedFiles) == 0 {
		return nil
	}
	var foreign []string
	for _, group := range foreignGroups {
		for _, f := range group {
			if f == "" || graph.RepoPrefixOfID(f) == repoPrefix {
				continue
			}
			if _, ok := b.deferredAffectedFiles[f]; ok {
				delete(b.deferredAffectedFiles, f)
				foreign = append(foreign, f)
			}
		}
	}
	if len(foreign) == 0 {
		return nil
	}
	sort.Strings(foreign)
	return foreign
}

func (idx *Indexer) planAffectedByStages(stages []*incrementalBatchStage) affectedByBatchPlan {
	targetOwners := make(map[string]map[string]struct{})
	sourceOwners := make(map[string]map[string]struct{})
	filesByChanged := make(map[string]map[string]struct{})
	for _, stage := range stages {
		delta := affectedByDeltaFromExtraction(stage.abSnap, stage.result.Nodes, stage.result.Edges)
		if hook := idx.affectedByDeltaHook; hook != nil {
			hook(stage.graphPath, delta)
		}
		if len(delta) == 0 {
			continue
		}
		filesByChanged[stage.graphPath] = make(map[string]struct{})
		for _, key := range delta {
			for _, targetID := range stage.abSnap.idsByKey[key] {
				if targetOwners[targetID] == nil {
					targetOwners[targetID] = make(map[string]struct{})
				}
				targetOwners[targetID][stage.graphPath] = struct{}{}
			}
			for sourceID := range stage.abSnap.refSources[key] {
				if sourceOwners[sourceID] == nil {
					sourceOwners[sourceID] = make(map[string]struct{})
				}
				sourceOwners[sourceID][stage.graphPath] = struct{}{}
			}
		}
	}
	if len(filesByChanged) == 0 {
		// Still carry the bound and the reporter: an empty chunk merged into
		// a deferred batch must not hand mergeDeferredAffected a zero cap and
		// leave the accumulated union unbounded.
		return idx.emptyAffectedByPlan()
	}

	if reader, ok := idx.graph.(graph.RefFactsReader); ok && len(targetOwners) > 0 {
		targetIDs := make([]string, 0, len(targetOwners))
		for id := range targetOwners {
			targetIDs = append(targetIDs, id)
		}
		byFile, err := reader.LoadRefFactsByTargets(idx.repoPrefix, targetIDs)
		if err != nil {
			idx.logger.Debug("affected-by: batched ref-facts reverse lookup failed", zap.Error(err))
		} else {
			for filePath, facts := range byFile {
				for _, fact := range facts {
					for changedPath := range targetOwners[fact.ToID] {
						if filePath != "" && filePath != changedPath {
							filesByChanged[changedPath][filePath] = struct{}{}
						}
					}
				}
			}
		}
	}
	if len(sourceOwners) > 0 {
		sourceIDs := make([]string, 0, len(sourceOwners))
		for id := range sourceOwners {
			sourceIDs = append(sourceIDs, id)
		}
		for sourceID, node := range idx.graph.GetNodesByIDs(sourceIDs) {
			if node == nil || node.FilePath == "" {
				continue
			}
			for changedPath := range sourceOwners[sourceID] {
				if node.FilePath != changedPath {
					filesByChanged[changedPath][node.FilePath] = struct{}{}
				}
			}
		}
	}

	// The union is returned UNBOUNDED and carries no completeness fact. The
	// bound belongs to the batch, not to this stage set: a caller that runs
	// the pass now bounds it here (reresolveAffectedByStages), and a caller
	// that defers it merges this union into the batch-wide one and bounds
	// that (mergeDeferredAffected). Bounding per changed path — which is what
	// this function used to do — meant a batch of N changed paths re-resolved
	// up to N*cap files and said nothing about it.
	union := make(map[string]struct{})
	for _, fileSet := range filesByChanged {
		for filePath := range fileSet {
			if filePath != "" {
				union[filePath] = struct{}{}
			}
		}
	}
	files := make([]string, 0, len(union))
	for filePath := range union {
		files = append(files, filePath)
	}
	sort.Strings(files)
	plan := idx.emptyAffectedByPlan()
	plan.files = files
	return plan
}

// emptyAffectedByPlan is a plan carrying no files but the batch's bound and
// its reporter, so every plan this Indexer hands out bounds the same way.
func (idx *Indexer) emptyAffectedByPlan() affectedByBatchPlan {
	return affectedByBatchPlan{
		maxFiles: idx.affectedByMaxFiles(),
		notify: func(fact affectedByTruncation) {
			idx.reportAffectedByTruncation("incremental_batch", fact)
		},
	}
}

func (idx *Indexer) executeAffectedByPlan(plan affectedByBatchPlan) *resolver.ResolveStats {
	if len(plan.files) == 0 {
		return nil
	}
	stats := idx.rebindAffectedFiles(plan.files)
	idx.synthesizeAffectedExternalCalls(plan.files)
	return stats
}

func (idx *Indexer) rebindAffectedFiles(files []string) *resolver.ResolveStats {
	idx.observeIncrementalCatchup("affected_by", files)
	// The affected files are referrers of the changed declarations: their own
	// references re-bind, while the references parked on the names they
	// declare did not move (ResolveFilesOutgoing).
	stats := idx.resolver.ResolveFilesOutgoing(files)
	// A changed contract moved the referrers' arguments back to the callee
	// (argOfIntoSurvivingOwner); map them onto its current parameters.
	idx.materializeDataflowParamsForFiles(files)
	return stats
}

func (idx *Indexer) synthesizeAffectedExternalCalls(files []string) {
	started := time.Now()
	landed := resolver.SynthesizeExternalCallsForFiles(idx.graph, idx.externalCallSynthesisEnabled(), files)
	if ce := idx.logger.Check(zap.DebugLevel, "indexer: external calls of dependent files"); ce != nil {
		ce.Write(zap.String("repo", idx.repoPrefix), zap.Int("files", len(files)),
			zap.Int("landed", landed), zap.Duration("elapsed", time.Since(started)))
	}
}

func (idx *Indexer) reresolveAffectedByStages(stages []*incrementalBatchStage) *resolver.ResolveStats {
	// The plan (the changed declarations' referrers, read from the reference
	// facts) is its own observed stage.
	idx.observeIncrementalCatchup("affected_plan", nil)
	plan := idx.planAffectedByStages(stages).bounded()
	stats := idx.executeAffectedByPlan(plan)
	if len(plan.files) > 0 {
		idx.observeIncrementalCatchup("ref_facts", plan.files)
		idx.persistRefFactsForFiles(plan.files)
	}
	return stats
}

type fileEvictionReason uint8

const (
	evictForDeletion fileEvictionReason = iota
	evictForFailureEnvelope
)

type forcedFileEviction struct {
	result       *IndexResult
	batch        *reparsePendingEnrichmentBatch
	nodesRemoved int
	edgesRemoved int
}

// evictFileIncrementalRaw forcibly removes one canonical repository-relative
// path even when it still exists on disk. The caller already owns the stable
// repository lane. It reuses the bounded deletion core so every graph/search
// sidecar and mtime is removed and returns the exact invalidation frontier for
// the resolver/semantic/derived tail.
func (idx *Indexer) evictFileIncrementalRaw(relPath string) forcedFileEviction {
	return idx.evictFileIncrementalRawMode(relPath, evictForDeletion)
}

func (idx *Indexer) evictFileIncrementalRawMode(relPath string, reason fileEvictionReason) forcedFileEviction {
	batch := &reparsePendingEnrichmentBatch{deferResolverCatchup: true, readsNoFiles: true}
	result := &IndexResult{}
	if idx == nil || relPath == "" {
		return forcedFileEviction{result: result, batch: batch}
	}
	if closureJSTSPath(relPath) {
		inputs, err := idx.refreshResolutionInputs(idx.rootPath, relPath)
		if errors.Is(err, os.ErrNotExist) {
			// An authoritative eviction survives the checkout. Invalidate the
			// old certificate without claiming to have observed new inputs.
			err = idx.invalidateResolutionDigest()
		} else if err == nil {
			err = idx.fenceResolutionWrites(inputs, true)
		}
		if err != nil {
			// This return skips finishResolutionPass: a warmup this eviction
			// overtook stays held until the next mutation that succeeds.
			idx.unpinResolution()
			result.mutationErr = err
			return forcedFileEviction{result: result, batch: batch}
		}
		// Eviction catches up its own frontier, not a pending config edit.
		batch.resolution = resolutionCompletion{
			inputs:      inputs,
			success:     !idx.resolutionInputsChanged && idx.resolutionRetry == nil,
			retryScoped: idx.resolutionRetry != nil && idx.resolutionRetry.scopedOnly && !idx.resolutionInputsChanged,
		}
	}
	// Explicit eviction is intentionally unconditional. Ownership sidecars may
	// be partially missing after an interrupted or older indexing pass; the
	// bounded deletion core is idempotent and must still clear orphan mtimes,
	// search content, ref facts, contracts, and enrichment state.
	dependencyFiles := idx.semanticDependencyFrontierForDeletedFiles([]string{relPath})
	// Once source ownership edges disappear, a reopened registry cannot
	// recover this file's records from a sibling's canonical scalar payload.
	idx.ensureIncrementalContractRegistry()
	var invalidation DerivedInvalidationPlan
	nodesRemoved, edgesRemoved, parked, _, err := idx.evictFilesBatchedWithCallers([]string{relPath}, &invalidation, batch, reason)
	if err != nil {
		idx.unpinResolution() // an overtaken warmup stays held, as above
		result.mutationErr = err
		return forcedFileEviction{result: result, batch: batch}
	}
	invalidation.Files = appendUniqueSorted(invalidation.Files, parked...)
	graphPath := idx.prefixPath(relPath)
	idx.removeIncrementalContractsForFile(graphPath, &invalidation)
	idx.refreshParsedManifests(batch, nil, []string{relPath}, &invalidation)
	invalidation.Files = appendUniqueSorted(invalidation.Files, dependencyFiles...)

	idx.noteTrigramDirty(filepath.ToSlash(relPath))
	idx.indexGen.Add(1)
	nodes, edges := idx.repoNodeEdgeCount()
	result.NodeCount = nodes
	result.EdgeCount = edges
	result.FileCount = idx.trackedFileCount()
	result.DeletedFileCount = 1
	result.DerivedInvalidation = invalidation
	idx.markPendingEnrichFiles(invalidation.Files)
	return forcedFileEviction{
		result:       result,
		batch:        batch,
		nodesRemoved: nodesRemoved,
		edgesRemoved: edgesRemoved,
	}
}

func (idx *Indexer) removeIncrementalContractsForFile(graphPath string, plan *DerivedInvalidationPlan) {
	reg := idx.ensureIncrementalContractRegistry()
	prior := reg.ByFile(graphPath)
	idx.contractCacheMu.Lock()
	delete(idx.contractCache, graphPath)
	idx.contractCacheMu.Unlock()
	if len(prior) == 0 {
		return
	}

	priorIDs := make(map[string]struct{}, len(prior))
	refresh := contractRefreshResult{Changed: true}
	refresh.addFrontier(prior)
	for _, contract := range prior {
		if contract.ID != "" {
			priorIDs[contract.ID] = struct{}{}
		}
	}
	refresh.Groups = mergeContractGroups(nil, refresh.Groups...)
	refresh.SymbolIDs = appendUniqueSorted(nil, refresh.SymbolIDs...)
	reg.ReplaceFile(graphPath, nil)
	idx.commitIncrementalContractFiles(reg, []string{graphPath}, priorIDs)

	plan.Flags |= DerivedInvalidatesContracts
	plan.ContractGroups = mergeContractGroups(plan.ContractGroups, refresh.Groups...)
	plan.ContractSymbolIDs = appendUniqueSorted(plan.ContractSymbolIDs, refresh.SymbolIDs...)
}

func (idx *Indexer) evictDeletedFilesBatched(deleted []string, plan *DerivedInvalidationPlan, markerBatch *reparsePendingEnrichmentBatch) (nodesRemoved, edgesRemoved int, parked []string, err error) {
	nodesRemoved, edgesRemoved, parked, _, err = idx.evictFilesBatchedWithCallers(deleted, plan, markerBatch, evictForDeletion)
	return nodesRemoved, edgesRemoved, parked, err
}

func (idx *Indexer) evictFilesBatchedWithCallers(
	deleted []string,
	plan *DerivedInvalidationPlan,
	markerBatch *reparsePendingEnrichmentBatch,
	reason fileEvictionReason,
) (nodesRemoved, edgesRemoved int, parked, renamedCallers []string, err error) {
	if len(deleted) == 0 {
		return 0, 0, nil, nil, nil
	}
	deletedGraphPaths := make([]string, len(deleted))
	for i, relPath := range deleted {
		deletedGraphPaths[i] = idx.prefixPath(relPath)
	}
	endFiles := idx.structuralReplace.beginFiles(deletedGraphPaths)
	defer endFiles()
	defer idx.flushFileIndexFailures()
	idx.goModuleSourceMu.Lock()
	// A recovery that read one of these files before the eviction must not
	// store it with stat trust: the file can return with the same stat.
	idx.goModuleSourceEpoch++
	for _, path := range deleted {
		delete(idx.goModuleSourceCache, path)
	}
	idx.goModuleSourceMu.Unlock()
	// A failure envelope evicts stale graph rows, not the file's diagnostics.
	// Only a deletion or a later successful save clears the failure.
	if reason == evictForDeletion {
		if markerBatch != nil && markerBatch.reconcilePublication != nil {
			markerBatch.reconcilePublication.captureDeletions(deleted)
		}
		for _, path := range deleted {
			idx.noteFileIndexFailure(filepath.Join(idx.rootPath, filepath.FromSlash(path)), nil)
		}
	}
	for start := 0; start < len(deleted); start += deletedBatchFiles {
		end := min(start+deletedBatchFiles, len(deleted))
		relPaths := deleted[start:end]
		graphPaths := make([]string, len(relPaths))
		for i, relPath := range relPaths {
			graphPaths[i] = idx.prefixPath(relPath)
		}
		nodesByFile := idx.graph.GetFileNodesByPaths(graphPaths)
		stages := make([]*incrementalBatchStage, 0, len(graphPaths))
		var nodeIDs, ftsNodeIDs []string
		for _, graphPath := range graphPaths {
			priorNodes := nodesByFile[graphPath]
			stage := &incrementalBatchStage{graphPath: graphPath, priorNodes: priorNodes}
			stages = append(stages, stage)
			markerBatch.noteDeletedNames(graphPath, priorNodes)
			priorDerived := storedDerivedFingerprints(priorNodes)
			deletedPlan := derivedPlanForDelta(
				priorDerived, derivedFingerprints{}, true, graphPath, priorNodes, nil,
			)
			deletedPlan.LegacyFallback = !priorDerived.complete()
			plan.Merge(deletedPlan)
		}
		view := loadIncrementalPriorView(idx.graph, stages)
		view.inByNode = withoutEdgesRecordedAt(view.inByNode, idx.deletionReparsePaths)
		plan.ContractBridgeNodeIDs = appendUniqueSorted(
			plan.ContractBridgeNodeIDs,
			contractBridgeNodeIDsFromPriorView(stages, view)...,
		)
		// Deletion stages carry no fresh extraction, so the restub frontier
		// is conservative for all of them and every surviving in-edge is
		// parked — the pre-gate behaviour, which is also the only correct one
		// here: nothing comes back to bind to.
		//
		// Only the links of a shared annotation node are re-stated on this
		// path, by the AddBatch after the eviction. Those are two separate
		// writes, so a reader between them briefly sees the annotation with no
		// uses. Any other carried edge is deleted for good: it means a deletion
		// stage stopped being conservative, which would destroy those edges with
		// no compile error to show for it — so the assumption is checked, not
		// just documented.
		carried, npmConsumers, batchRenamed, err := restubIncomingRefsFromViewWithCallers(idx.graph, stages, view, markerBatch)
		if err != nil {
			return nodesRemoved, edgesRemoved, parked, renamedCallers, err
		}
		for graphPath, priorNodes := range nodesByFile {
			if rel, ok := idx.graphPathRelKey(graphPath); ok && markerBatch != nil {
				idx.captureManifest(markerBatch, rel, priorNodes)
			}
			for _, node := range priorNodes {
				if node == nil {
					continue
				}
				nodeIDs = append(nodeIDs, node.ID)
				if node.Kind != graph.KindContract {
					ftsNodeIDs = append(ftsNodeIDs, node.ID)
				}
				idx.removeFromSearch(node)
			}
		}
		var shared []*graph.Node
		var deletedPartials []resolver.PriorCSharpPartial
		for _, stage := range stages {
			shared = append(shared, stage.sharedNodes...)
			deletedPartials = append(deletedPartials, resolver.CollectPriorCSharpPartials(stage.priorNodes, view.outByNode, view.partialParentOutByNode)...)
		}
		sharedLinks := edgesTouching(carried, shared)
		if len(carried) > len(sharedLinks) {
			idx.logger.Error("indexer: deletion restub carried in-edges with no re-state path",
				zap.String("repo", idx.repoPrefix),
				zap.Int("carried", len(carried)-len(sharedLinks)),
				zap.Int("files", len(graphPaths)))
		}
		if len(npmConsumers) > 0 && markerBatch != nil {
			markerBatch.npmConsumerFiles = appendUniqueSorted(markerBatch.npmConsumerFiles, npmConsumers...)
		}
		if len(batchRenamed) > 0 {
			renamedCallers = appendUniqueSorted(renamedCallers, batchRenamed...)
			if markerBatch != nil {
				markerBatch.renamedRequireCallers = appendUniqueSorted(markerBatch.renamedRequireCallers, batchRenamed...)
			}
		}
		if markerBatch != nil {
			plan.TypeIDs = appendUniqueSorted(plan.TypeIDs, markerBatch.methodOwners...)
		}
		idx.deleteEnrichmentByNodeIDs(nodeIDs)
		// Canonical FTS lifetime is decided with its owners in the backend.
		idx.deleteSymbolFTS(ftsNodeIDs)
		idx.deleteRefFactsForFiles(idx.repoPrefix, graphPaths)
		idx.clearIncrementalContent(graphPaths)
		idx.noteStdlibStubCandidates(&view, graphPaths...)
		deletedReexports := idx.pythonDeletedReexportChanges(graphPaths)
		var workspaceIDs []string
		for _, path := range graphPaths {
			if rel, ok := idx.graphPathRelKey(path); ok {
				workspaceIDs = append(workspaceIDs, idx.workspaceReplacementIDs(rel)...)
			}
		}
		var nodes, edges int
		if len(workspaceIDs) > 0 {
			nodes, edges = idx.graph.(graph.FileIdentityBatchEvicter).EvictFilesWithNodeIDs(graphPaths, appendUniqueSorted(nil, workspaceIDs...))
			edges += evictDetachedRecordedEdges(idx.graph, graphPaths)
		} else {
			nodes, edges = evictFilesBatched(idx.graph, graphPaths)
		}
		if len(shared) > 0 {
			idx.graph.AddBatch(shared, sharedLinks)
			idx.indexSharedNodes(stages)
		}
		if len(deletedPartials) > 0 && idx.resolver != nil {
			affected, rebindNames, reconcileErr := idx.resolver.ReconcileCSharpPartialTypes(deletedPartials)
			if reconcileErr != nil && idx.bindingWriteErr == nil {
				idx.bindingWriteErr = reconcileErr
			}
			if len(affected) > 0 && plan != nil {
				plan.TypeIDs = appendUniqueSorted(plan.TypeIDs, affected...)
				plan.Flags |= DerivedInvalidatesDeclarations
				plan.CSharpHierarchyChanged = true
				plan.HierarchyUnchanged = nil
			}
			if len(rebindNames) > 0 {
				if markerBatch != nil && markerBatch.deferResolverCatchup {
					markerBatch.rebindPartialNames = appendUniqueSorted(markerBatch.rebindPartialNames, rebindNames...)
				} else if markerBatch != nil {
					markerBatch.recordResolveStats(idx.resolver.ResolveIncomingForNames(rebindNames, []string{idx.repoPrefix}))
				} else {
					idx.resolver.ResolveIncomingForNames(rebindNames, []string{idx.repoPrefix})
				}
			}
		}
		parked = append(parked, idx.parkModuleDependents(deletionJSModuleDeltas(graphPaths), markerBatch.priorJSForwardersOf(), markerBatch)...)
		if markerBatch == nil || !markerBatch.readsNoFiles {
			parked = append(parked, idx.parkPythonReexportDependents(deletedReexports, markerBatch)...)
		}
		for _, stage := range stages {
			parked = append(parked, stage.bindingCallers...)
		}
		// This is an authoritative deletion, including legacy files without
		// accepted inventory. Establish the graph tombstone before sidecar
		// cleanup so constant ownership cannot restore a live file receipt.
		idx.deleteIncrementalSidecars(graphPaths)
		if reason == evictForDeletion && markerBatch != nil && markerBatch.reconcilePublication != nil {
			for _, rel := range relPaths {
				markerBatch.reconcilePublication.applied(filepath.Join(idx.rootPath, filepath.FromSlash(rel)))
			}
		}
		nodesRemoved += nodes
		edgesRemoved += edges
	}
	idx.mtimeMu.Lock()
	idx.ensureFileMtimesWritableLocked()
	for _, relPath := range deleted {
		delete(idx.fileMtimes, relPath)
	}
	idx.mtimeMu.Unlock()
	if reason == evictForDeletion {
		idx.clearRecoveredParseErrors(nil, nil, deleted)
	}
	return nodesRemoved, edgesRemoved, appendUniqueSorted(nil, parked...), renamedCallers, nil
}

func (idx *Indexer) deleteEnrichmentByNodeIDs(nodeIDs []string) {
	if len(nodeIDs) == 0 {
		return
	}
	if writer, ok := idx.graph.(graph.ChurnEnrichmentWriter); ok {
		_ = writer.DeleteChurn(nodeIDs)
	}
	if writer, ok := idx.graph.(graph.CoverageEnrichmentWriter); ok {
		_ = writer.DeleteCoverage(nodeIDs)
	}
	if writer, ok := idx.graph.(graph.ReleaseEnrichmentWriter); ok {
		_ = writer.DeleteReleases(nodeIDs)
	}
	if writer, ok := idx.graph.(graph.BlameEnrichmentWriter); ok {
		_ = writer.DeleteBlame(nodeIDs)
	}
}

func (idx *Indexer) deleteIncrementalSidecars(graphPaths []string) {
	// Delta constant deletion may establish accepted ownership while the
	// graph file is still live. Retire inventory last so a true file deletion
	// cannot restore physical metadata underneath the later tombstone.
	if writer, ok := idx.graph.(graph.ConstantValueWriter); ok {
		_ = writer.DeleteConstantValuesByFiles(idx.repoPrefix, graphPaths)
	}
	if writer, ok := idx.graph.(graph.FileMetaWriter); ok {
		_ = writer.DeleteFileMetasByFiles(idx.repoPrefix, graphPaths)
	}
}

func (idx *Indexer) clearIncrementalContent(graphPaths []string) {
	searcher := idx.contentSearcher()
	if searcher == nil || len(graphPaths) == 0 {
		return
	}
	if replacer, ok := searcher.(graph.ContentFTSBatchReplacer); ok {
		replacements := make([]graph.ContentFTSFileReplacement, len(graphPaths))
		for i, graphPath := range graphPaths {
			replacements[i].FilePath = graphPath
		}
		if err := replacer.ReplaceContentFiles(idx.repoPrefix, replacements); err != nil {
			idx.logger.Debug("indexer: delete content batch failed", zap.Error(err))
		}
		return
	}
	for _, graphPath := range graphPaths {
		_ = searcher.WipeContentFile(graphPath)
	}
}

// pythonReexportUnchangedReaders lists the stages read again only as readers
// of a changed re-export, with unchanged bytes.
func pythonReexportUnchangedReaders(stages []*incrementalBatchStage) []string {
	var paths []string
	for _, stage := range stages {
		if stage != nil && stage.pythonReexportUnchanged {
			paths = append(paths, stage.graphPath)
		}
	}
	return paths
}
