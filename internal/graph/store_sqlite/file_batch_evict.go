package store_sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

const (
	evictFilePredicate         = `file_path = ?`
	evictFilesPredicate        = `file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))`
	evictRepoPredicate         = `repo_prefix = ?`
	evictNonEmptyRepoPredicate = `repo_prefix = ? AND repo_prefix <> ''`
)

// evictScope selects whether an eviction is bound to the handle's payload view
// generation. File replacement and ordinary repository reindexing retire only
// rows written through the calling handle. Authoritative untrack is the sole
// repository path that selects every generation, matching store_purge.go.
type evictScope bool

const (
	evictThisGeneration evictScope = true
	evictAllGenerations evictScope = false
)

// EvictFiles removes a bounded file replacement set in one transaction. The
// two edge deletes deliberately use indexed endpoint predicates instead
// of an OR expression. Ordinary node frontiers stay in SQLite; only affected
// shared contract records are read to preserve surviving owners.
func (s *Store) EvictFiles(filePaths []string) (nodesRemoved, edgesRemoved int) {
	return s.EvictFilesWithNodeIDs(filePaths, nil)
}

// EvictFilesWithNodeIDs adds only the caller's exact legacy ordinary IDs, not
// every shared target anchored to their old file spelling.
func (s *Store) EvictFilesWithNodeIDs(filePaths, nodeIDs []string) (nodesRemoved, edgesRemoved int) {
	paths := uniqueEvictPaths(filePaths)
	if len(paths) == 0 {
		return 0, 0
	}
	pathsJSON, ok := projectionJSON(paths)
	if !ok {
		return 0, 0
	}
	nodesRemoved, edgesRemoved, err := s.evictByPredicateResult(evictFilesPredicate, pathsJSON, evictThisGeneration, nodeIDs...)
	if err != nil {
		panicOnFatal(err)
		return 0, 0
	}
	return nodesRemoved, edgesRemoved
}

// uniqueEvictPaths drops empty and repeated paths, keeping first-seen order.
func uniqueEvictPaths(filePaths []string) []string {
	paths := make([]string, 0, len(filePaths))
	seen := make(map[string]struct{}, len(filePaths))
	for _, filePath := range filePaths {
		if filePath == "" {
			continue
		}
		if _, duplicate := seen[filePath]; duplicate {
			continue
		}
		seen[filePath] = struct{}{}
		paths = append(paths, filePath)
	}
	return paths
}

// EvictFilesWithNodeIDsAndFence is EvictFilesWithNodeIDs that also clears
// fenceRepo's TS alias digest in the eviction's own transaction, so a
// structural save fences resolution without a separate WAL commit. Unlike
// EvictFilesWithNodeIDs it returns write errors instead of panicking: a
// refused write leaves the graph and the digest as they were. A nil error
// always means the cleared digest is durable.
//
// A caller that has the files' new rows at hand uses ReplaceFiles.
func (s *Store) EvictFilesWithNodeIDsAndFence(filePaths, nodeIDs []string, fenceRepo string) (nodesRemoved, edgesRemoved int, err error) {
	paths := uniqueEvictPaths(filePaths)
	if len(paths) == 0 {
		return 0, 0, s.SetTSAliasDigest(fenceRepo, "")
	}
	pathsJSON, ok := projectionJSON(paths)
	if !ok {
		return 0, 0, s.SetTSAliasDigest(fenceRepo, "")
	}
	return s.evictByPredicateFenced(evictFilesPredicate, pathsJSON, evictThisGeneration, true, fenceRepo, nodeIDs...)
}

// keptEdgeKeysJSON encodes the logical keys (the edges UNIQUE columns but
// view_gen) of the edges an eviction keeps; "" for none. An edge with no file
// of its own is not kept: a receipt describes it by its source's file, which
// only the AddBatch reads.
func keptEdgeKeysJSON(keep []*graph.Edge) (string, error) {
	keys := make([][5]any, 0, len(keep))
	for _, e := range keep {
		if e != nil && e.FilePath != "" {
			keys = append(keys, [5]any{e.From, e.To, string(e.Kind), e.FilePath, e.Line})
		}
	}
	if len(keys) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(keys)
	return string(raw), err
}

// notKeptEdgeSQL leaves out the edges of keptEdgeKeysJSON. NOT IN would do the
// same, but it has to tell "not in the list" from "the list has a NULL", which
// json_extract could return: SQLite then reads the whole list for every edge
// that isn't in it, over a second for a large file. keptEdgeKeysJSON writes no NULL.
const notKeptEdgeSQL = ` AND ((from_key, to_key, kind, file_key, line) IN (SELECT source.key, target.key, json_extract(kept.value, '$[2]'), path.key, json_extract(kept.value, '$[4]')
  FROM json_each(?) AS kept
  CROSS JOIN symbol_ids AS source ON source.text = json_extract(kept.value, '$[0]')
  CROSS JOIN symbol_ids AS target ON target.text = json_extract(kept.value, '$[1]')
  CROSS JOIN edge_paths AS path ON path.text = json_extract(kept.value, '$[3]'))) IS NOT TRUE`

// evictByPredicate is the common SQLite-native scope eviction path. The
// predicate is always one of the package constants above, never caller SQL.
// The scope also selects the exact-receipt path: a this-generation eviction
// names a bounded set of nodes that can be described exactly to active
// mutation receipts, while an all-generations repo sweep fails the receipt
// closed as before.
func (s *Store) evictByPredicate(predicate string, arg any, scope evictScope) (nodesRemoved, edgesRemoved int) {
	nodesRemoved, edgesRemoved, err := s.evictByPredicateResult(predicate, arg, scope)
	if err != nil {
		panicOnFatal(err)
		return 0, 0
	}
	return nodesRemoved, edgesRemoved
}

// evictByPredicateResult keeps the entire binding/edge/node change in one
// IMMEDIATE transaction. Ordinary node IDs remain in SQLite; the bounded
// contract-only plan freezes shared canonical retention before the two indexed
// edge deletes. Active observation receipts additionally read doomed identities:
// the exact-receipt path while a mutation receipt is active, a bounded
// this-generation file eviction reads the doomed nodes' identities first (same
// pattern as mutationNodeIdentitiesTx — paid only while receipts observe) so
// the receipt can stay complete instead of forcing the whole-graph fallback
// resolve.
func (s *Store) evictByPredicateResult(predicate string, arg any, scope evictScope, extraNodeIDs ...string) (nodesRemoved, edgesRemoved int, retErr error) {
	return s.evictByPredicateFenced(predicate, arg, scope, false, "", extraNodeIDs...)
}

// evictByPredicateFenced is evictByPredicateResult that, when clearAliasFence
// is set, also clears fenceRepo's ts_alias_state digest in the same
// transaction. The flag is explicit because a single-repo fenceRepo is "".
func (s *Store) evictByPredicateFenced(predicate string, arg any, scope evictScope, clearAliasFence bool, fenceRepo string, extraNodeIDs ...string) (nodesRemoved, edgesRemoved int, retErr error) {
	// An administrative sweep changes every view, regardless of the calling
	// handle. Base invalidation advances every view's mutation witness too.
	if scope == evictAllGenerations && s.viewGen != baseViewGeneration {
		return s.atBase().evictByPredicateFenced(predicate, arg, scope, clearAliasFence, fenceRepo, extraNodeIDs...)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.beginWrite()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after Commit is a no-op
	done, err := s.evictTx(context.Background(), tx, predicate, arg, scope, clearAliasFence, fenceRepo, FileReplacement{NodeIDs: extraNodeIDs})
	if err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	s.finishEvictionLocked(done)
	return done.nodesRemoved, done.edgesRemoved, nil
}

// eviction is what evictTx did, for finishEvictionLocked to publish once its
// transaction has committed.
type eviction struct {
	scope                      evictScope
	nodesRemoved, edgesRemoved int
	changed                    bool
	bindingsChanged            bool
	invalidatedAnalysis        bool
	// detached says edges recorded in a replaced file under no node of its
	// were rewritten.
	detached bool
	// receipt describes the change; nil fails active receipts closed.
	receipt *sqliteMutationReceiptAccumulator
}

// evictTx runs an eviction's writes in tx, under writeMu. next names the rows
// of a bounded file eviction that stay in place, if any.
func (s *Store) evictTx(ctx context.Context, tx *sql.Tx, predicate string, arg any, scope evictScope, clearAliasFence bool, fenceRepo string, next FileReplacement) (done eviction, err error) {
	done.scope = scope
	extraNodeIDs := next.NodeIDs
	replacing := scope == evictThisGeneration && len(next.Nodes) > 0
	if err := s.runEvictWriteHook(clearAliasFence); err != nil {
		return done, err
	}
	if scope == evictAllGenerations {
		if err := rejectBareOwnerPrefixRemoval(ctx, tx, arg); err != nil {
			return done, err
		}
	}
	// The fence goes first, ahead of the no-candidate early commit below, so a
	// batch of only new files clears the certificate as durably as one that
	// replaces rows.
	if clearAliasFence {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO ts_alias_state (view_gen, repo_prefix, digest) VALUES (?, ?, '')`, s.viewGen, fenceRepo); err != nil {
			return done, err
		}
	}
	// A generation-scoped eviction appends the residual conjunct to every
	// predicate and binds the handle's generation once per placeholder. A
	// repo-administration eviction leaves all three statements byte-identical
	// to what they were before generations existed, so it still reaches every
	// generation's rows in one pass.
	// The edge delete carries the conjunct twice: once inside the candidate-node
	// subquery and once on the edge row itself, so an edge cannot be dragged out
	// of another generation by a node id this one also uses.
	scoped, scopeArgs := predicate, []any{arg}
	edgeScope := ""
	if scope == evictThisGeneration {
		scoped += ` AND view_gen = ?`
		scopeArgs = append(scopeArgs, s.viewGen)
		edgeScope = ` AND view_gen = ?`
	}
	extraJSON := ""
	if len(extraNodeIDs) > 0 {
		var ok bool
		extraJSON, ok = projectionJSON(extraNodeIDs)
		if !ok || scope != evictThisGeneration {
			return done, errors.New("invalid bounded file identity eviction")
		}
	}
	candidateScoped, candidateArgs := fileIdentityEvictionScope(scoped, scopeArgs, extraJSON, s.viewGen)
	// The binding sidecar follows the node/edge scope: an unscoped sweep would
	// strand bindings against nodes that no longer exist, and a scoped one must
	// not touch another generation's bindings for the same path.
	bindingsResult, err := tx.ExecContext(ctx, `DELETE FROM semantic_binding_types WHERE `+scoped, scopeArgs...)
	if err != nil {
		return done, err
	}
	done.bindingsChanged = semanticBindingWriteChanged(bindingsResult)
	if extraJSON != "" {
		// A compiler binding belongs to the physical source file, even when
		// its old node IDs or scalar path used a native separator spelling.
		result, err := tx.ExecContext(ctx, `DELETE FROM semantic_binding_types
WHERE file_path IN (SELECT file_path FROM nodes WHERE id IN
  (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND view_gen = ?`,
			extraJSON, s.viewGen, s.viewGen)
		if err != nil {
			return done, err
		}
		done.bindingsChanged = semanticBindingWriteChanged(result) || done.bindingsChanged
	}
	// File eviction is also used while reparsing. Keep its failure ledger until
	// the indexer confirms that indexing succeeded or the file was deleted.
	// A whole-repository eviction also removes every enrichment edge and stamp
	// the repository carried, so a recorded enrichment resume point no longer
	// describes the graph; it goes in the same transaction, durably, before a
	// later run could honour it.
	if predicate == evictRepoPredicate || predicate == evictNonEmptyRepoPredicate {
		if _, err := tx.ExecContext(ctx, `DELETE FROM file_index_failures WHERE `+scoped, scopeArgs...); err != nil {
			return done, err
		}
		// The indexer's resumeUntrusted latch (runDeferredEnrich) relies on this.
		if _, err := tx.ExecContext(ctx, `DELETE FROM enrichment_resume WHERE `+scoped, scopeArgs...); err != nil {
			return done, err
		}
	}
	// A repository's first cold drain has no existing nodes, but the incoming
	// edge DELETE can still scan the growing edge table while its index is
	// deferred. Prove emptiness in the same writer transaction and generation
	// as the deletes: persisted repository counters are not a freshness proof.
	// Sidecar cleanup stays above this guard because bindings and failures can
	// outlive every candidate node.
	var hasCandidates bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM nodes WHERE `+candidateScoped+` LIMIT 1)`, candidateArgs...).Scan(&hasCandidates); err != nil {
		return done, err
	}
	keep := next.Keep
	files := append(slices.Clone(next.Paths), next.LegacyPaths...)
	if replacing {
		var kept replacedRows
		if err := s.replaceDetachedEdgesTx(ctx, tx, files, `SELECT id FROM nodes WHERE `+candidateScoped, candidateArgs, next.Edges, &kept); err != nil {
			return done, err
		}
		done.detached = kept.edgesRemoved > 0 || len(kept.edges) > 0
		done.edgesRemoved += kept.edgesRemoved
		keep = append(slices.Clone(keep), kept.edges...)
	}
	keepJSON, err := keptEdgeKeysJSON(keep)
	if err != nil {
		return done, err
	}
	if !hasCandidates {
		done.changed = done.detached
		return done, nil
	}

	// File eviction may retain shared canonicals or retire off-file targets
	// whose final source owner is removed. Repository eviction is unchanged.
	nodeScoped, nodeArgs := candidateScoped, append([]any(nil), candidateArgs...)
	plan := contractFileEvictionPlan{}
	if scope == evictThisGeneration && (predicate == evictFilePredicate || predicate == evictFilesPredicate) {
		plan, err = s.planContractFileEvictionTx(tx, predicate, arg, candidateScoped, candidateArgs, extraJSON)
		if err != nil {
			return done, err
		}
		if plan.affectedJSON != "" {
			nodeScoped = `((` + candidateScoped + `) AND kind <> ?) OR (id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND kind = ? AND view_gen = ?)`
			nodeArgs = append(nodeArgs, string(graph.KindContract), plan.orphanJSON, string(graph.KindContract), s.viewGen)
		}
	}
	// Node subqueries and their edge-generation residual bind independently.
	edgeArgs := append(append([]any(nil), nodeArgs...), s.viewGen)
	if scope != evictThisGeneration {
		edgeArgs = append([]any(nil), nodeArgs...)
	}
	// A failure in this receipt-only read degrades the receipt to incomplete
	// (receiptDelta stays nil, the post-commit branch marks the fallback)
	// rather than blocking the eviction itself - the same choice
	// prepareSQLiteReindexReceiptTx makes for its identity read.
	//
	// The read is bound to the same generation scope as the eviction itself
	// (scoped/scopeArgs), so it describes exactly the rows this handle will
	// delete and never another generation's copy of the same path. Only a
	// this-generation file eviction is bounded enough to describe exactly; an
	// all-generations repo sweep never takes this path.
	var receiptDelta *sqliteMutationReceiptAccumulator
	if scope == evictThisGeneration && s.hasActiveMutationReceiptsLocked() {
		// The DELETEs below remove every edge touching a doomed node,
		// including edges whose SOURCE survives. restubIncomingRefs parks the
		// IsResolvableRefEdge kinds under a stub first, so those stay
		// described by the name and file frontiers; the rest -
		// accesses_field, arg_of, tests, imports, contains - are destroyed.
		//
		// An earlier revision probed for exactly that and failed the receipt
		// closed, forcing the whole-graph fallback resolve. The fallback
		// cannot repair it: it retargets edges that still exist and are
		// parked under a stub, and a deleted edge is neither. Both paths
		// reach the same graph, so the probe bought only the cost of the
		// larger pass, and on a real package it fired on nearly every
		// reindex. The eviction still describes its RESOLUTION delta
		// exactly, which is the only question a receipt answers; the
		// destruction is a real pre-existing defect tracked separately.
		delta := newSQLiteMutationReceiptAccumulator()
		rows, err := tx.QueryContext(ctx, `SELECT id, kind, name, qual_name, file_path FROM nodes WHERE `+nodeScoped, nodeArgs...)
		if err == nil {
			for rows.Next() {
				var id, kind, name, qualName, filePath string
				if err = rows.Scan(&id, &kind, &name, &qualName, &filePath); err != nil {
					break
				}
				recordSQLiteEvictedNode(delta, id, kind, name, qualName, filePath)
			}
			if err == nil {
				err = rows.Err()
			}
			_ = rows.Close()
		}
		if err == nil {
			// The re-add finds a kept edge present and records nothing for
			// it, but the eviction still took whatever was derived from it
			// (a cross-repository edge beside it, say). Its file is part of
			// the change exactly as when the edge was deleted and re-added.
			for _, e := range keep {
				if e != nil && e.FilePath != "" {
					recordSQLiteAddedEdge(delta, e, e.FilePath)
				}
			}
			// Resolution binds nothing to or through a row under no node, so the
			// files that record such rows describe their removal in full.
			if done.detached {
				for _, path := range files {
					delta.changedFiles[path] = struct{}{}
				}
			}
			receiptDelta = delta
		}
	}
	scalarChanges, ownerEdgesRemoved, err := s.applyContractFileEvictionTx(tx, plan)
	if err != nil {
		return done, err
	}
	done.edgesRemoved += ownerEdgesRemoved

	scopedNodes := `SELECT id FROM nodes WHERE ` + nodeScoped
	var kept replacedRows
	if replacing {
		if err := s.replaceOutgoingEdgesTx(ctx, tx, files, scopedNodes, edgeArgs, next, &kept); err != nil {
			return done, err
		}
		done.edgesRemoved += kept.edgesRemoved
	}
	scopedKeys := `SELECT key FROM symbol_ids WHERE text IN (` + scopedNodes + `)`
	for _, column := range []string{"from_key", "to_key"} {
		if replacing && column == "from_key" {
			continue
		}
		query, args := incidentEdgesDeleteSQL(column, scopedKeys, edgeScope), edgeArgs
		if column == "to_key" && keepJSON != "" {
			// A kept edge's source survives, so only the incoming delete
			// could reach it.
			query += notKeptEdgeSQL
			args = append(append([]any(nil), edgeArgs...), keepJSON)
		}
		if replacing {
			// An edge between two of the files' own nodes was decided above.
			query += ` AND from_key NOT IN (` + scopedKeys + `)`
			args = append(append([]any(nil), args...), nodeArgs...)
			if back, ok := projectionJSON(next.returningFiles()); ok {
				query += ` AND NOT (kind = ? AND to_key IN (SELECT key FROM symbol_ids WHERE text IN (SELECT value FROM json_each(?))))`
				args = append(args, string(graph.EdgeCoChange), back)
			}
		}
		result, err := countEdgeWrite(readIndexed(query, func(query string) (sql.Result, error) {
			return tx.ExecContext(ctx, query, args...)
		}))
		if err != nil {
			return done, err
		}
		removed, err := result.RowsAffected()
		if err != nil {
			return done, err
		}
		done.edgesRemoved += int(removed)
	}
	nodeDelete, deleteArgs := `DELETE FROM nodes WHERE `+nodeScoped, nodeArgs
	if replacing {
		if err := s.keepReplacedNodesTx(ctx, tx, nodeScoped, nodeArgs, next.Nodes, &kept); err != nil {
			return done, err
		}
		if len(kept.nodes) > 0 {
			keptJSON, err := json.Marshal(slices.Collect(maps.Keys(kept.nodes)))
			if err != nil {
				return done, err
			}
			nodeDelete = `DELETE FROM nodes WHERE (` + nodeScoped + `) AND id NOT IN (SELECT value FROM json_each(?))`
			deleteArgs = append(append([]any(nil), nodeArgs...), string(keptJSON))
		}
		if receiptDelta != nil {
			kept.recordReceipt(receiptDelta)
		}
	}
	result, err := countNodeWrite(tx.ExecContext(ctx, nodeDelete, deleteArgs...))
	if err != nil {
		return done, err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return done, err
	}
	done.nodesRemoved = int(removed)
	done.changed = done.nodesRemoved > 0 || done.edgesRemoved > 0 || scalarChanges > 0 || len(kept.nodes) > 0 || len(kept.edges) > 0 || done.detached
	if done.changed && s.analysisGenerationPresent {
		if err := s.invalidateAnalysisViewTx(tx); err != nil {
			return done, err
		}
		done.invalidatedAnalysis = true
	}
	if scalarChanges == 0 {
		done.receipt = receiptDelta
	}
	return done, nil
}

// finishEvictionLocked publishes a committed eviction. Callers hold writeMu.
func (s *Store) finishEvictionLocked(done eviction) {
	if done.invalidatedAnalysis {
		s.analysisGenerationPresent = s.analysisLatchRemaining
	}
	s.finishAnalysisMutationLocked(done.changed)
	if (done.changed || done.bindingsChanged) && done.scope == evictAllGenerations {
		s.payloadInputAdminRevision.Add(1)
	} else if done.bindingsChanged {
		s.noteContractUnknownSemanticBindingsLocked()
	}
	if done.changed {
		if done.receipt != nil {
			s.mergeMutationReceiptLocked(done.receipt)
		} else {
			s.markMutationReceiptsIncompleteLocked()
		}
	}
}

// recordSQLiteEvictedNode describes one doomed node to a receipt delta. An
// evicted resolver candidate is resolution-relevant the same way an added
// one is: pending references naming it elsewhere may resolve differently
// once it is gone (and, in the evict-then-readd reindex flow, the re-add
// records the successor identity), so its file joins the definition
// frontier and the stub names graph.ReceiptNamesForEvictedSymbol maps it to
// join the target set — mirroring recordSQLiteChangedNodeIdentity's
// treatment of a vanished old identity. A candidate kind without an exact
// stub mapping fails the receipt closed.
func recordSQLiteEvictedNode(acc *sqliteMutationReceiptAccumulator, id, kind, name, qualName, filePath string) {
	if acc == nil {
		return
	}
	if filePath != "" {
		acc.changedFiles[filePath] = struct{}{}
	}
	names, exact := graph.ReceiptNamesForEvictedSymbol(graph.NodeKind(kind), name, qualName)
	if !exact {
		acc.resolutionRelevant = true
		acc.noteIncomplete("evicted_import_candidate_kind")
		return
	}
	// An empty name set is not always proof of neutrality: a file node has no
	// stub key yet is an import candidate. See
	// graph.EvictedNodeNeedsResolutionFrontier.
	if len(names) == 0 && !graph.EvictedNodeNeedsResolutionFrontier(graph.NodeKind(kind)) {
		return
	}
	acc.resolutionRelevant = true
	if id != "" {
		acc.targetIDs[id] = struct{}{}
	}
	for _, stubName := range names {
		acc.targetNames[stubName] = struct{}{}
		acc.evictedNames[stubName] = struct{}{}
	}
	if filePath != "" {
		acc.definitionFiles[filePath] = struct{}{}
	} else {
		acc.noteIncomplete("evicted_node_without_exact_file")
	}
}

var (
	_ graph.FileBatchEvicter                 = (*Store)(nil)
	_ graph.CurrentGenerationRepoEvicter     = (*Store)(nil)
	_ graph.AllGenerationsRepoEvicter        = (*Store)(nil)
	_ graph.CheckedAllGenerationsRepoEvicter = (*Store)(nil)
)

// contractFileEvictionPlan freezes the bounded canonical frontier before any
// owner edge is deleted. Ordinary node rows stay in SQL; only endangered
// contract records and their incoming owner payloads are hydrated.
type contractFileEvictionPlan struct {
	affectedJSON  string
	orphanJSON    string
	orphanIDs     []string
	filesJSON     string
	scalarUpdates []*graph.Node
}

// contractFileEvictionFrontierSQL selects the contract records a file eviction
// endangers: contract nodes of the doomed files, and contract nodes their doomed
// source nodes own through provides/consumes/handles_route edges. The second
// arm follows only outgoing owners of doomed source nodes; an owner whose file
// matches but whose two endpoints both survive was outside EvictFiles' old
// frontier and remains outside it here.
//
// UNION ALL, not UNION: the list only feeds an IN test, so duplicates are
// irrelevant, and a de-duplicating UNION is planned as a sorted MERGE whose arms
// the planner drives from the generation indexes (id order for free), a scan of
// every node and every edge of the generation per save (4.8 s on a 946k-edge
// store).
func contractFileEvictionFrontierSQL(scoped string) string {
	affected := `SELECT id FROM nodes WHERE ` + scoped + `
UNION ALL
SELECT (SELECT text FROM symbol_ids WHERE key = to_key) FROM edges WHERE from_key IN (SELECT key FROM symbol_ids WHERE text IN (SELECT id FROM nodes WHERE ` + scoped + `))
  AND view_gen = ? AND kind IN (?, ?, ?)`
	return `SELECT ` + lookupNodeCols + ` FROM nodes
WHERE view_gen = ? AND kind = ? AND id IN (` + affected + `)`
}

// contractFileEvictionClosureSQL reads the provides/consumes/handles_route
// targets of a chunk of newly doomed contract owners. CROSS JOIN pins the
// doomed ids as the outer loop, so each one seeks its own outgoing edges. With
// the ids in an IN subquery the planner drove from edges_by_to on view_gen
// alone, reading every edge of the generation once per chunk (1.9 s cold on a
// large store, under 1 ms driven from the ids). The rows carry duplicates when
// several owners name one target; the caller's discovered set drops them.
const contractFileEvictionClosureSQL = `SELECT ` + qualifiedToText + ` FROM json_each(?) AS doomed
CROSS JOIN edges AS e ON e.from_key = (SELECT key FROM symbol_ids WHERE text = CAST(doomed.value AS TEXT))
WHERE e.view_gen = ? AND e.kind IN (?, ?, ?)`

func (s *Store) planContractFileEvictionTx(tx *sql.Tx, predicate string, arg any, scoped string, scopeArgs []any, extraIDsJSON string) (contractFileEvictionPlan, error) {
	var plan contractFileEvictionPlan
	if predicate != evictFilePredicate && predicate != evictFilesPredicate {
		return plan, nil
	}
	value, ok := arg.(string)
	if !ok {
		return plan, errors.New("invalid file eviction argument")
	}
	var files []string
	if predicate == evictFilePredicate {
		files = []string{value} // Direct EvictFile retains its empty-path semantics.
		plan.filesJSON, _ = projectionJSON(files)
	} else {
		plan.filesJSON = value
		if err := json.Unmarshal([]byte(value), &files); err != nil {
			return plan, err
		}
	}
	if extraIDsJSON != "" {
		rows, err := tx.Query(`SELECT DISTINCT file_path FROM nodes WHERE id IN
(SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?`, extraIDsJSON, s.viewGen)
		if err != nil {
			return plan, err
		}
		for rows.Next() {
			var path string
			if err := rows.Scan(&path); err != nil {
				_ = rows.Close()
				return plan, err
			}
			if path != "" {
				files = append(files, path)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return plan, err
		}
		if err := rows.Close(); err != nil {
			return plan, err
		}
		plan.filesJSON, _ = projectionJSON(files)
	}
	fileSet := make(map[string]struct{}, len(files))
	for _, path := range files {
		fileSet[path] = struct{}{}
	}
	args := []any{s.viewGen, string(graph.KindContract)}
	args = append(args, scopeArgs...)
	args = append(args, scopeArgs...)
	args = append(args, s.viewGen, string(graph.EdgeProvides), string(graph.EdgeConsumes), string(graph.EdgeHandlesRoute))
	//nolint:rowserrcheck // readNodes checks Err and closes every result below.
	rows, err := tx.Query(contractFileEvictionFrontierSQL(scoped), args...)
	if err != nil {
		return plan, err
	}
	nodes := make(map[string]*graph.Node)
	var ids []string
	readNodes := func(rows *sql.Rows) ([]string, error) {
		var added []string
		for rows.Next() {
			node, scanErr := scanNodeCursor(rows)
			if scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			if nodes[node.ID] != nil {
				continue
			}
			nodes[node.ID] = node
			ids = append(ids, node.ID)
			added = append(added, node.ID)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		return added, rows.Close()
	}
	pending, err := readNodes(rows)
	if err != nil {
		return plan, err
	}
	if len(pending) == 0 {
		return plan, nil
	}
	liveOwners := make(map[string]int)
	dependents := make(map[string][]string)
	doomed := make(map[string]bool)
	var orphanIDs []string
	discovered := make(map[string]bool, len(ids))
	for _, id := range ids {
		discovered[id] = true
	}
	// Every canonical is hydrated and has incoming owners read once. Every
	// newly doomed canonical's outgoing owners are followed once, in fixed
	// batches. This is an incident closure, never a scan of all ownership rows.
	// Doomed membership is monotone and fixed before any edge DELETE.
	for len(pending) > 0 {
		for start := 0; start < len(pending); start += 128 {
			chunkJSON, _ := projectionJSON(pending[start:min(start+128, len(pending))])
			rows, err = tx.Query(`SELECT (SELECT text FROM symbol_ids WHERE key = owner.to_key), (SELECT text FROM symbol_ids WHERE key = owner.from_key), source.repo_prefix, owner.meta
FROM edges AS owner
CROSS JOIN nodes AS source ON source.id = (SELECT text FROM symbol_ids WHERE key = owner.from_key) AND source.view_gen = ?
WHERE owner.to_key IN (SELECT key FROM symbol_ids WHERE text IN (SELECT CAST(value AS TEXT) FROM json_each(?)))
  AND owner.view_gen = ? AND owner.kind IN (?, ?, ?)
  AND source.file_path NOT IN (SELECT CAST(value AS TEXT) FROM json_each(?))
  AND owner.file_key NOT IN (SELECT key FROM edge_paths WHERE text IN (SELECT CAST(value AS TEXT) FROM json_each(?)))`,
				s.viewGen, chunkJSON, s.viewGen,
				string(graph.EdgeProvides), string(graph.EdgeConsumes), string(graph.EdgeHandlesRoute),
				plan.filesJSON, plan.filesJSON)
			if err != nil {
				return plan, err
			}
			for rows.Next() {
				var id, source, repo string
				var blob []byte
				if err := rows.Scan(&id, &source, &repo, &blob); err != nil {
					_ = rows.Close()
					return plan, err
				}
				if len(blob) > 0 {
					meta, err := decodeMeta(blob)
					if err != nil {
						_ = rows.Close()
						return plan, err
					}
					if claimed, explicit := meta["contract_owner_repo_prefix"].(string); explicit && claimed != repo {
						continue
					}
				}
				if !doomed[source] {
					liveOwners[id]++
				}
				dependents[source] = append(dependents[source], id)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return plan, err
			}
			if err := rows.Close(); err != nil {
				return plan, err
			}
		}
		queue := append([]string(nil), pending...)
		var newlyDoomed []string
		for head := 0; head < len(queue); head++ {
			id := queue[head]
			if doomed[id] {
				continue
			}
			node := nodes[id]
			_, fileRemoved := fileSet[node.FilePath]
			removed, _ := node.Meta["contract_owner_removed"].(bool)
			ownerBacked, _ := node.Meta["contract_owner_record"].(bool)
			if !fileRemoved && !removed && !ownerBacked {
				continue // A genuine outside-frontier legacy record survives.
			}
			if liveOwners[id] > 0 {
				continue
			}
			doomed[id] = true
			orphanIDs = append(orphanIDs, id)
			newlyDoomed = append(newlyDoomed, id)
			// A newly doomed off-file canonical is no longer a live source
			// owner for another already-loaded candidate.
			for _, dependent := range dependents[id] {
				liveOwners[dependent]--
				if liveOwners[dependent] == 0 {
					queue = append(queue, dependent)
				}
			}
		}
		pending = nil
		for start := 0; start < len(newlyDoomed); start += 128 {
			chunkJSON, _ := projectionJSON(newlyDoomed[start:min(start+128, len(newlyDoomed))])
			// Discover target IDs first so a high-fan-in canonical is not
			// repeatedly decoded when many doomed owners name it.
			rows, err = tx.Query(contractFileEvictionClosureSQL, chunkJSON, s.viewGen,
				string(graph.EdgeProvides), string(graph.EdgeConsumes), string(graph.EdgeHandlesRoute))
			if err != nil {
				return plan, err
			}
			var unseen []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					_ = rows.Close()
					return plan, err
				}
				if !discovered[id] {
					discovered[id] = true
					unseen = append(unseen, id)
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return plan, err
			}
			if err := rows.Close(); err != nil {
				return plan, err
			}
			for offset := 0; offset < len(unseen); offset += 128 {
				targetJSON, _ := projectionJSON(unseen[offset:min(offset+128, len(unseen))])
				//nolint:rowserrcheck // readNodes checks Err and closes every result below.
				rows, err = tx.Query(`SELECT `+lookupNodeCols+` FROM nodes
WHERE view_gen = ? AND kind = ?
  AND id IN (SELECT CAST(value AS TEXT) FROM json_each(?))`,
					s.viewGen, string(graph.KindContract), targetJSON)
				if err != nil {
					return plan, err
				}
				added, err := readNodes(rows)
				if err != nil {
					return plan, err
				}
				pending = append(pending, added...)
			}
		}
	}
	for _, id := range ids {
		if doomed[id] {
			continue
		}
		node := nodes[id]
		_, fileRemoved := fileSet[node.FilePath]
		removed, _ := node.Meta["contract_owner_removed"].(bool)
		ownerBacked, _ := node.Meta["contract_owner_record"].(bool)
		if fileRemoved && !removed && !ownerBacked {
			if node.Meta == nil {
				node.Meta = make(map[string]any, 1)
			}
			node.Meta["contract_owner_removed"] = true
			plan.scalarUpdates = append(plan.scalarUpdates, node)
		}
	}
	plan.affectedJSON, _ = projectionJSON(ids)
	// JSON projection binds a single parameter regardless of contract count.
	// Keep this frozen: deleting owner edges must not change orphan identity
	// between the outgoing/incoming edge deletes and the node delete.
	plan.orphanIDs = orphanIDs
	plan.orphanJSON, _ = projectionJSON(orphanIDs)
	if plan.orphanJSON == "" {
		plan.orphanJSON = "[]"
	}
	return plan, nil
}

// evictedOwnerEdgesDeleteSQL deletes the owner edges of a list of contracts that
// evicted files record.
const evictedOwnerEdgesDeleteSQL = `
DELETE FROM edges` + edgesByToHint + `
WHERE to_key IN (SELECT key FROM symbol_ids WHERE text IN (SELECT CAST(value AS TEXT) FROM json_each(?)))
  AND file_key IN (SELECT key FROM edge_paths WHERE text IN (SELECT CAST(value AS TEXT) FROM json_each(?)))
  AND view_gen = ? AND kind IN (?, ?, ?)`

func (s *Store) applyContractFileEvictionTx(tx *sql.Tx, plan contractFileEvictionPlan) (nodesChanged, edgesRemoved int, err error) {
	if plan.affectedJSON == "" {
		return 0, 0, nil
	}
	// Only frozen actually-doomed canonical IDs are removed from FTS. Ordinary
	// raw file-eviction FTS accounting remains the caller's responsibility.
	if err = s.deleteSymbolFTSTx(tx, plan.orphanIDs); err != nil {
		return 0, 0, err
	}
	nodesChanged, _, _, err = insertNodeChunksTx(tx, s.viewGen, plan.scalarUpdates, false)
	if err != nil {
		return 0, 0, err
	}
	// A retained canonical used to be deleted wholesale. Retire its removed
	// file's incident owner rows even when their symbolic source survives.
	// Do not discover unrelated FilePath-only edges outside affectedJSON.
	result, err := countEdgeWrite(readIndexed(evictedOwnerEdgesDeleteSQL, func(query string) (sql.Result, error) {
		return tx.Exec(query, plan.affectedJSON, plan.filesJSON, s.viewGen,
			string(graph.EdgeProvides), string(graph.EdgeConsumes), string(graph.EdgeHandlesRoute))
	}))
	if err != nil {
		return 0, 0, err
	}
	count, err := result.RowsAffected()
	return nodesChanged, int(count), err
}

// incidentEdgesDeleteSQL deletes the edges whose column is one of the keys a
// subquery selects. scope is the condition on the generation. Without one a whole
// repository goes, from every generation: the planner then chooses the index.
func incidentEdgesDeleteSQL(column, keys, scope string) string {
	hint := ""
	switch {
	case scope == "":
	case column == "from_key":
		hint = edgesByFromHint
	default:
		hint = edgesByToHint
	}
	return `DELETE FROM edges` + hint + ` WHERE ` + column + ` IN (` + keys + `)` + scope
}

// Keep the two indexed legs separate: a path frontier and a primary-key ID
// frontier. The outer node read/delete is itself driven by those exact IDs.
func fileIdentityEvictionScope(scoped string, args []any, extraIDsJSON string, generation int64) (string, []any) {
	if extraIDsJSON == "" {
		return scoped, args
	}
	query := `id IN (SELECT id FROM nodes WHERE ` + scoped + `
UNION ALL SELECT id FROM nodes WHERE id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND view_gen = ?`
	return query, append(append([]any(nil), args...), extraIDsJSON, generation, generation)
}

var _ graph.FileIdentityBatchEvicter = (*Store)(nil)

// SetEvictWriteHookForTest installs a hook every predicate eviction on this
// store calls inside its transaction, under the write gate and before any row
// (or folded TS alias fence) is written; fenced says whether the eviction
// carries the fence. A returned error fails the eviction exactly as a failed
// statement would: the transaction rolls back, so neither the fence nor any
// delete lands. The hook must not call the store's write methods. restore puts
// the previous hook back.
func (s *Store) SetEvictWriteHookForTest(hook func(fenced bool) error) (restore func()) {
	previous := s.evictWriteHook.Swap(&hook)
	return func() { s.evictWriteHook.Store(previous) }
}

func (s *Store) runEvictWriteHook(fenced bool) error {
	hook := s.evictWriteHook.Load()
	if hook == nil || *hook == nil {
		return nil
	}
	return (*hook)(fenced)
}
