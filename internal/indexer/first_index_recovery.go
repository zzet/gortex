package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/progress"
)

// ColdRecoveryInputError refuses unverifiable historical progress without
// deleting it or silently re-extracting its language graph.
type ColdRecoveryInputError struct{ Path, Reason string }

func (e *ColdRecoveryInputError) Error() string {
	return fmt.Sprintf("cold recovery input refused for %s: %s", e.Path, e.Reason)
}

// coldProgressStore restricts absent-state recovery to durable primary stores.
// A provenance-only in-memory adapter has no restart ledger, and positive
// generations have their own build/acceptance owner and sparse payload rules.
func coldProgressStore(store graph.Store) bool {
	if _, ok := store.(graph.FileMtimeReader); !ok {
		return false
	}
	if _, ok := store.(graph.FileMtimeWriter); !ok {
		return false
	}
	if scoped, ok := store.(interface{ ViewGeneration() int64 }); ok && scoped.ViewGeneration() > 0 {
		return false
	}
	return true
}

// Only entries that can run a complete cold pipeline may publish its census.
// Topology covers initial track, restart reconcile and CompleteColdIndexes;
// readiness is armed by those bodies, not by point or watcher mutations.
func ownsColdCompletion(entry OutputMutationEntry) bool {
	return entry == OutputEntryIndexCtx || entry == OutputEntryIndexRepo || entry == OutputEntryRepositoryTopology
}

func (idx *Indexer) validateColdProgress(ctx context.Context, mtimes map[string]int64, excluded []string) error {
	skip := make(map[string]bool, len(excluded))
	for _, path := range excluded {
		skip[path] = true
	}
	reader, ok := idx.graph.(graph.FileMetaPathReader)
	if !ok {
		return &ColdRecoveryInputError{idx.repoPrefix, "metadata reader unavailable"}
	}
	paths := make([]string, 0, len(mtimes))
	for path := range mtimes {
		if !skip[path] && !idx.isIncrementalContractManifest(filepath.Join(idx.rootPath, filepath.FromSlash(path))) {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	for start := 0; start < len(paths); start += 64 {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := paths[start:min(start+64, len(paths))]
		keys := make([]string, len(chunk))
		for i, path := range chunk {
			keys[i] = idx.prefixPath(path)
		}
		metadata, err := reader.FileMetasByPaths(idx.repoPrefix, keys)
		if err != nil {
			return err
		}
		nodes := idx.graph.GetFileNodesByPaths(keys)
		for i, path := range chunk {
			key := keys[i]
			meta, present := metadata[key]
			if !present || meta.ContentHash == "" {
				return &ColdRecoveryInputError{path, "missing accepted file metadata"}
			}
			source, version, err := idx.readFileWithVersion(filepath.Join(idx.rootPath, filepath.FromSlash(path)))
			if err != nil {
				return err
			}
			if !version.valid || (!version.snapshot && version.mtime != mtimes[path]) {
				return &ColdRecoveryInputError{path, "source version changed"}
			}
			source = idx.transforms.run(path, source)
			if len(source) != meta.Size || contentHashForSource(source) != meta.ContentHash {
				return &ColdRecoveryInputError{path, "source differs from accepted metadata"}
			}
			if len(nodes[key]) == 0 {
				return &ColdRecoveryInputError{path, "missing committed graph"}
			}
			language := ""
			for _, node := range nodes[key] {
				if node.Language != "" {
					language = node.Language
					break
				}
			}
			if language == "go" {
				tree := contracts.ParseTreeForLang("go", source)
				expected, projectionErr := languages.GoConstantValuesFromAST(tree, nodes[key])
				tree.Release()
				if projectionErr != nil {
					return &ColdRecoveryInputError{path, projectionErr.Error()}
				}
				ids := make([]string, 0, len(nodes[key]))
				for _, node := range nodes[key] {
					ids = append(ids, node.ID)
				}
				actual, err := graph.ConstantValuesByNodeIDsContext(ctx, idx.graph, ids)
				if err != nil {
					return err
				}
				wanted := make(map[string]string, len(expected))
				for _, value := range expected {
					wanted[value.NodeID] = value.Value
				}
				if len(actual) != len(wanted) {
					return &ColdRecoveryInputError{path, "constant input set differs from accepted source"}
				}
				for id, value := range wanted {
					if got, found := actual[id]; !found || got != value {
						return &ColdRecoveryInputError{path, "constant input differs from accepted source: " + id}
					}
				}
			}
			if journal := idx.contractCoreInputs; journal != nil {
				backend, ok := journal.backend.(*contractCoreStorageBackend)
				if !ok {
					return &ColdRecoveryInputError{path, "primary contract receipt backend unavailable"}
				}
				if err := backend.validateRetainedReceipt(ctx, idx, key, language, source); err != nil {
					return err
				}
			}
		}
	}
	return ctx.Err()
}

// finishRecoveredGraphTopologyHeld reuses the normal cold stage implementations.
// Its caller owns the repository lane and topology; batch callers defer these
// stages to the existing warmup owner instead of nesting a second pipeline.
func (mi *MultiIndexer) finishRecoveredGraphTopologyHeld(ctx context.Context, idx *Indexer) error {
	idx.runDeferredGoMod()
	if err := idx.contractInputError(); err != nil {
		return err
	}
	scope := map[string]struct{}{idx.repoPrefix: {}}
	if err := mi.runMasterResolveHookedContext(ctx, scope, true, nil); err != nil {
		return err
	}
	idx.runDeferredEnrich()
	if idx.semanticMgr != nil && idx.semanticMgr.Enabled() && idx.semanticMgr.HasProviders() && idx.pendingEnrich.Load() {
		return fmt.Errorf("cold recovery: semantic enrichment incomplete for %s", idx.repoPrefix)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	idx.runDeferredContractsAndReleaseSemanticState()
	if err := idx.contractInputError(); err != nil {
		return err
	}
	if err := mi.runMasterResolveHookedContext(ctx, scope, true, nil); err != nil {
		return err
	}
	if err := mi.runCrossRepoResolveContext(ctx, true); err != nil {
		return err
	}
	mi.runGlobalGraphPassesTopologyHeld(ctx, scope, false)
	return idx.finishColdCompletionGraph(ctx)
}

func (idx *Indexer) finishColdCompletionGraph(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := idx.contractInputError(); err != nil {
		return err
	}
	if b := idx.pendingColdManifests; b != nil {
		b.graphReady = true
		b.census = idx.FileMtimes()
		if !b.contractsReady {
			return fmt.Errorf("cold recovery: manifest consumers incomplete")
		}
		idx.finishColdManifests(b)
		if b.failed {
			return errColdManifestIncomplete
		}
	}
	if err := idx.populateSymbolFTS(progress.FromContext(ctx)); err != nil {
		return err
	}
	if err := idx.markSymbolFTSNormalization(idx.graph); err != nil {
		return err
	}

	idx.coldCompletionReady.Store(true)
	return ctx.Err()
}

// Called only after the owning output/source receipt and contract inputs accept.
func (idx *Indexer) publishColdCompletion(ctx context.Context) error {
	if !idx.coldCompletionPending.Load() || !idx.coldCompletionReady.Load() {
		return nil
	}
	// A failed publication stays pending, but never arms an implicit retry.
	defer idx.coldCompletionReady.Store(false)
	if err := ctx.Err(); err != nil {
		return err
	}

	nodes, edges := idx.repoNodeEdgeCount()
	if err := idx.persistRepoIndexStateChecked(nil, idx.rootPath, idx.coldCompletionWorkspaceFP, nodes, edges); err != nil {
		return err
	}
	idx.coldCompletionPending.Store(false)
	// Record this attempt while its publication lane is still held. A later
	// mutation may change pending again before the batch caller resumes.
	if outcome, ok := ctx.Value(coldIndexCompletionKey{}).(*ColdIndexCompletion); ok {
		outcome.Completed = true
	}
	return nil
}

func (b *contractCoreStorageBackend) validateRetainedReceipt(ctx context.Context, idx *Indexer, path, language string, source []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.flushColdRows(ctx); err != nil {
		return err
	}
	row, found, err := b.store.ContractBoundaryReceiptContext(ctx, b.repo, b.checkout, path)
	if err != nil {
		return err
	}
	if !found || row == nil {
		return &ColdRecoveryInputError{path, "missing accepted parser contract receipt"}
	}
	var decoded contractBoundaryReceipt
	if err := json.Unmarshal(row.Payload, &decoded); err != nil {
		return &ColdRecoveryInputError{path, "invalid contract receipt payload"}
	}
	if decoded.Language != language {
		return &ColdRecoveryInputError{path, fmt.Sprintf("contract language mismatch: receipt=%s graph=%s", decoded.Language, language)}
	}
	if _, err := idx.contractFollowupPolicyMode(language, decoded.Policy); err != nil {
		return &ColdRecoveryInputError{path, "contract extraction policy changed"}
	}
	candidate := *row
	candidate.Accepted = true // validation only; actual acceptance remains behind the output fence
	if _, usable := reuseContractBaselineCurrentReceipt(idx, ContractFollowupFile{RepoPrefix: b.repo, Path: path, Language: language}, ContractAcceptedSource{Bytes: source, SourceFingerprint: contractInputHash(source)}, &candidate); !usable {
		return &ColdRecoveryInputError{path, "contract receipt does not prove current accepted parser inputs"}
	}
	if b.recoveryBaseline == nil {
		b.recoveryBaseline = make(map[string]string)
	}
	b.recoveryBaseline[path] = row.Fingerprint
	if !row.Accepted {
		compact := *row
		compact.Payload, compact.LookupKeys, compact.ProducedKeys, compact.Previous = nil, nil, nil, nil
		compact.Scope = graph.ContractWorkScope{}
		b.staged[path] = compact
	}
	return nil
}

// The source proof was made once for retained progress before reconciliation;
// newly parsed files crossed the checked graph/sidecar acknowledgement barrier.
// Build the final namespace identity from receipt stamps, without reopening or
// parsing source. Acceptance still compares each unaccepted row under its CAS.
func (b *contractCoreStorageBackend) prepareColdBaseline(ctx context.Context, idx *Indexer) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.flushColdRows(ctx); err != nil {
		return err
	}
	paths := make([]string, 0)
	for path := range idx.publishFileMtimes() {
		if !idx.isIncrementalContractManifest(filepath.Join(idx.rootPath, filepath.FromSlash(path))) {
			paths = append(paths, idx.prefixPath(path))
		}
	}
	sort.Strings(paths)
	b.recoveryBaseline = make(map[string]string, len(paths))
	for start := 0; start < len(paths); start += 64 {
		chunk := paths[start:min(start+64, len(paths))]
		stamps, err := b.store.ContractBoundaryReceiptStampsContext(ctx, b.repo, b.checkout, chunk)
		if err != nil {
			return err
		}
		for _, path := range chunk {
			stamp, found := stamps[path]
			if !found {
				return &ColdRecoveryInputError{path, "missing parser receipt at completion"}
			}
			b.recoveryBaseline[path] = stamp.Fingerprint
			if !stamp.Accepted {
				b.staged[path] = graph.ContractBoundaryReceipt{RepoPrefix: b.repo, CheckoutID: b.checkout, FilePath: path, Version: contractBoundaryReceiptVersion, Fingerprint: stamp.Fingerprint, SourceFingerprint: stamp.SourceFingerprint}
			}
		}
	}
	b.recoveryProven = true
	return ctx.Err()
}

func (idx *Indexer) prepareColdCompletionAcceptance(ctx context.Context) error {
	if !idx.coldCompletionPending.Load() || !idx.coldCompletionReady.Load() {
		return nil
	}
	if len(idx.fileIndexFailurePaths()) > 0 {
		return fmt.Errorf("cold completion: failed files remain")
	}
	if err := idx.contractInputError(); err != nil {
		return err
	}

	if rebuilder, ok := idx.graph.(graph.RefFactsRebuilder); ok {
		if err := rebuilder.RebuildRefFactsForRepos([]string{idx.repoPrefix}); err != nil {
			return err
		}
	}
	if journal := idx.contractCoreInputs; journal != nil {
		if backend, ok := journal.backend.(*contractCoreStorageBackend); ok {
			if err := backend.prepareColdBaseline(ctx, idx); err != nil {
				return err
			}
		}
	}
	return nil
}

func (idx *Indexer) coldRecoverySource(path string) ([]byte, error) {
	rel := strings.TrimPrefix(path, idx.repoPrefix+"/")
	source, version, err := idx.readFileWithVersion(filepath.Join(idx.rootPath, filepath.FromSlash(rel)))
	if err != nil {
		return nil, err
	}
	if !version.valid {
		return nil, errFileVersionChanged
	}
	source = idx.transforms.run(rel, source)
	// Parser metadata hashes transformed bytes, not the raw source/receipt domain.
	// Check this already-consumed input, never rescan the repository at publication.
	if !idx.isIncrementalContractManifest(filepath.Join(idx.rootPath, filepath.FromSlash(rel))) {
		reader, ok := idx.graph.(graph.FileMetaPathReader)
		if !ok {
			return nil, &ColdRecoveryInputError{path, "metadata reader unavailable"}
		}
		key := idx.prefixPath(rel)
		rows, err := reader.FileMetasByPaths(idx.repoPrefix, []string{key})
		if err != nil {
			return nil, err
		}
		meta, found := rows[key]
		// Auxiliary contract configuration without parser output has no parser
		// identity to compare. Do not invent one or refuse that existing read.
		if !found && len(idx.graph.GetFileNodesByPaths([]string{key})[key]) == 0 {
			return source, nil
		}
		if !found || meta.ContentHash == "" {
			return nil, &ColdRecoveryInputError{path, "missing accepted file metadata"}
		}
		if len(source) != meta.Size || contentHashForSource(source) != meta.ContentHash {
			return nil, &ColdRecoveryInputError{path, "consumed source differs from accepted parser input"}
		}
	}
	return source, nil
}

// PendingColdIndexes identifies repositories whose cold completion is unpublished.
func (mi *MultiIndexer) PendingColdIndexes() []string {
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	var prefixes []string
	for prefix, idx := range mi.indexers {
		if idx.coldCompletionPending.Load() {
			prefixes = append(prefixes, prefix)
		}
	}
	sort.Strings(prefixes)
	return prefixes
}

// CompleteColdIndexes is the batch owner's final publication boundary, after
// resolve, deferred contracts/enrichment, global derivation and backfill.
// ResetBatch alone cannot satisfy the derived-stage attestation.
func (mi *MultiIndexer) CompleteColdIndexes(ctx context.Context) error {
	_, err := mi.CompleteColdIndexesWithResults(ctx)
	return err
}

type coldIndexCompletionKey struct{}

// ColdIndexCompletion records one repository's final publication attempt.
// A nil error alone is not a publication receipt: callers must check Completed.
type ColdIndexCompletion struct {
	RepoPrefix string
	Completed  bool
	Err        error
}

// CompleteColdIndexesWithResults preserves committed outcomes across local
// failures. Cancellation of the caller stops the batch; a local error does not.
func (mi *MultiIndexer) CompleteColdIndexesWithResults(ctx context.Context) ([]ColdIndexCompletion, error) {
	mi.mu.RLock()
	pending := make([]*Indexer, 0)
	for _, idx := range mi.indexers {
		if idx.coldCompletionPending.Load() {
			pending = append(pending, idx)
		}
	}
	mi.mu.RUnlock()
	sort.Slice(pending, func(i, j int) bool { return pending[i].repoPrefix < pending[j].repoPrefix })
	var outcomes []ColdIndexCompletion
	var failures []error
	for _, idx := range pending {
		if err := ctx.Err(); err != nil {
			return outcomes, errors.Join(append(failures, err)...)
		}
		outcome := ColdIndexCompletion{RepoPrefix: idx.repoPrefix}
		attemptCtx := context.WithValue(ctx, coldIndexCompletionKey{}, &outcome)
		err := mi.coordinateRepositoryTopologyMutation(attemptCtx, idx, func() error {
			if idx.deferResolve.Load() || idx.deferGlobalPasses.Load() || !idx.coldCompletionDerived.Load() {
				return fmt.Errorf("cold completion: batch derivations incomplete for %s", idx.repoPrefix)
			}
			if idx.pendingContractReg != nil {
				return fmt.Errorf("cold completion: contract tail incomplete for %s", idx.repoPrefix)
			}
			if idx.semanticMgr != nil && idx.semanticMgr.Enabled() && idx.semanticMgr.HasProviders() && idx.pendingEnrich.Load() {
				return fmt.Errorf("cold completion: enrichment incomplete for %s", idx.repoPrefix)
			}
			if journal := idx.contractCoreInputs; journal != nil {
				if backend, ok := journal.backend.(*contractCoreStorageBackend); ok {
					if err := backend.beginFullCoreNamespace(ctx); err != nil {
						return err
					}
				}
			}
			finish := mi.beginRepositoryTopologyMutation(ctx)
			defer finish(true)
			return idx.finishColdCompletionGraph(ctx)
		})
		if err != nil {
			err = fmt.Errorf("cold completion for %s: %w", idx.repoPrefix, err)
			failures = append(failures, err)
		}
		outcome.Err = err
		outcomes = append(outcomes, outcome)
	}
	if err := ctx.Err(); err != nil {
		failures = append(failures, err)
	}
	return outcomes, errors.Join(failures...)
}

func (idx *Indexer) prepareRecoveredDeferredInputs(ctx context.Context) error {
	var census *coldManifestCensus
	for _, name := range []string{"go.mod", "go.work"} {
		path := filepath.Join(idx.rootPath, name)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if adm := idx.admitFileInOpenDir(idx.rootPath, path, info.Size(), info.Mode()); adm.manifest {
			idx.captureColdManifest(&census, ctx, path, nil)
		}
	}
	if census != nil && census.failed {
		return errColdManifestIncomplete
	}
	reg, err := idx.collectRepoContracts(ctx, true)
	if err != nil {
		return err
	}
	idx.pendingContractReg = reg
	idx.deferredGoModDone = false
	idx.markPendingEnrichFull()
	return nil
}
