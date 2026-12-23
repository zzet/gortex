package store_sqlite

import (
	"context"
	"database/sql"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// sqliteMutationReceiptState is guarded exclusively by Store.writeMu. Sharing
// that lock with every graph mutation makes receipt boundaries atomic without a
// second gate or lock-ordering edge.
type sqliteMutationReceiptState struct {
	next   graph.MutationReceiptToken
	active map[graph.MutationReceiptToken]*sqliteMutationReceiptAccumulator
}

type sqliteMutationReceiptAccumulator struct {
	// viewGen is the generation of the handle that opened the window: it
	// observes writes through handles of that generation only.
	viewGen            int64
	complete           bool
	incompleteReason   string
	resolutionRelevant bool
	changedFiles       map[string]struct{}
	unresolvedFiles    map[string]struct{}
	definitionFiles    map[string]struct{}
	targetNames        map[string]struct{}
	evictedNames       map[string]struct{}
	targetIDs          map[string]struct{}
	importCandidates   map[string]struct{}
	// fanoutTruncations is the per-pass completeness fact set for the bounded
	// DERIVED passes that ran inside this window. It never feeds complete /
	// incompleteReason — see graph.MutationReceipt.FanoutTruncations: voiding
	// Complete here would turn a bounded fan-out into the whole-graph fallback
	// the bound exists to avoid.
	fanoutTruncations []graph.ReceiptFanoutTruncation
	// fanoutOwned marks a window that takes fan-out facts ONLY from the
	// mutation that opened it, addressed by this window's own token
	// (RecordMutationFanoutTruncationIn). Every other channel — the store-wide
	// broadcast and a merged write delta — is refused.
	//
	// The store is shared by every repository the daemon indexes, so a
	// broadcast fact carries no attribution at all: under MultiWatcher,
	// repository B's bounded pass would land on repository A's open window and
	// A's receipt would name files that are not A's to re-resolve. Ownership is
	// the attribution: the caller that opened the window is the one that knows
	// which passes ran inside its own batch.
	fanoutOwned bool
}

// noteIncomplete voids the receipt, keeping the FIRST cause.
func (a *sqliteMutationReceiptAccumulator) noteIncomplete(reason string) {
	a.complete = false
	if a.incompleteReason == "" {
		a.incompleteReason = reason
	}
}

type sqliteMutationNodeIdentity struct {
	kind       string
	name       string
	qualName   string
	filePath   string
	repoPrefix string
}

func newSQLiteMutationReceiptAccumulator() *sqliteMutationReceiptAccumulator {
	return &sqliteMutationReceiptAccumulator{
		complete:         true,
		changedFiles:     make(map[string]struct{}),
		unresolvedFiles:  make(map[string]struct{}),
		definitionFiles:  make(map[string]struct{}),
		targetNames:      make(map[string]struct{}),
		evictedNames:     make(map[string]struct{}),
		targetIDs:        make(map[string]struct{}),
		importCandidates: make(map[string]struct{}),
	}
}

func (a *sqliteMutationReceiptAccumulator) receipt() graph.MutationReceipt {
	return graph.MutationReceipt{
		Complete:           a.complete,
		IncompleteReason:   a.incompleteReason,
		ResolutionRelevant: a.resolutionRelevant,
		ChangedFiles:       sortedSQLiteReceiptKeys(a.changedFiles),
		UnresolvedFiles:    sortedSQLiteReceiptKeys(a.unresolvedFiles),
		DefinitionFiles:    sortedSQLiteReceiptKeys(a.definitionFiles),
		TargetNames:        sortedSQLiteReceiptKeys(a.targetNames),
		EvictedNames:       sortedSQLiteReceiptKeys(a.evictedNames),
		TargetIDs:          sortedSQLiteReceiptKeys(a.targetIDs),
		ImportCandidates:   sortedSQLiteReceiptKeys(a.importCandidates),
		FanoutTruncations:  cloneSQLiteReceiptFanoutTruncations(a.fanoutTruncations),
	}
}

// cloneSQLiteReceiptFanoutTruncations detaches the facts from the accumulator
// so a consumer cannot reach back into a store that is still serving other
// windows through the returned receipt.
func cloneSQLiteReceiptFanoutTruncations(
	facts []graph.ReceiptFanoutTruncation,
) []graph.ReceiptFanoutTruncation {
	if len(facts) == 0 {
		return nil
	}
	out := make([]graph.ReceiptFanoutTruncation, len(facts))
	for i, fact := range facts {
		out[i] = fact
		out[i].DroppedFiles = append([]string(nil), fact.DroppedFiles...)
	}
	return out
}

func sortedSQLiteReceiptKeys(values map[string]struct{}) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for value := range values {
		if value != "" {
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

// BeginMutationReceipt starts an independent observation window. writeMu is
// the receipt boundary: a concurrent writer is wholly before or wholly inside
// the window, never split across it.
func (s *Store) BeginMutationReceipt() graph.MutationReceiptToken {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.beginMutationReceiptLocked(false)
}

// BeginMutationReceiptOwningFanout starts a window that OWNS its bounded-
// derived-pass axis: it observes the same mutation delta as an ordinary
// receipt, but its FanoutTruncations set is filled only by
// RecordMutationFanoutTruncationIn addressed to this token.
//
// It exists because a receipt window is per-mutation while this store is
// per-DAEMON: every repository the daemon indexes mutates the same *Store, so
// several windows are open at once and the store-wide
// RecordMutationFanoutTruncation broadcast cannot tell which of them ran the
// pass. A caller that can attribute its own bounded passes — the incremental
// pipeline, which opens the window around exactly the batch those passes run
// in — opens the window here and hands its own facts back by token, so a
// sibling repository's cut can never land on this mutation's receipt.
func (s *Store) BeginMutationReceiptOwningFanout() graph.MutationReceiptToken {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.beginMutationReceiptLocked(true)
}

func (s *Store) beginMutationReceiptLocked(ownsFanout bool) graph.MutationReceiptToken {
	s.mutationReceipts.next++
	if s.mutationReceipts.next == 0 {
		s.mutationReceipts.next++
	}
	if s.mutationReceipts.active == nil {
		s.mutationReceipts.active = make(map[graph.MutationReceiptToken]*sqliteMutationReceiptAccumulator)
	}
	token := s.mutationReceipts.next
	acc := newSQLiteMutationReceiptAccumulator()
	acc.fanoutOwned = ownsFanout
	acc.viewGen = s.viewGen
	s.mutationReceipts.active[token] = acc
	return token
}

// EndMutationReceipt closes one observation window. Unknown or already-ended
// tokens fail closed.
func (s *Store) EndMutationReceipt(token graph.MutationReceiptToken) graph.MutationReceipt {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	acc := s.mutationReceipts.active[token]
	if acc == nil {
		return graph.MutationReceipt{Complete: false, IncompleteReason: "unknown_receipt_token"}
	}
	delete(s.mutationReceipts.active, token)
	return acc.receipt()
}

// RecordMutationFanoutTruncation attaches one bounded derived pass's
// completeness fact to every receipt currently open on this store EXCEPT the
// windows that own their fan-out axis (BeginMutationReceiptOwningFanout).
//
// The broadcast carries no attribution — it names a pass and the files it
// dropped, never the repository or the mutation that ran it — so a window that
// can attribute its own passes must not take it: on the daemon's single shared
// store the next fact to arrive may be a sibling repository's.
//
// This is the production half of the axis: *Store is the graph.Store the
// daemon actually holds (serverstack openSqliteBackend -> store_sqlite.Open),
// so a fact that only the in-memory *graph.Graph could carry reached no
// shipped consumer at all — a truncated affected-by pass read as a complete
// one on every real save.
//
// It takes writeMu, the same boundary Begin/End take, so a fact is wholly
// inside or wholly outside a window. It records no row: a fan-out cut is an
// annotation about work a pass did NOT do, so it is safe to take the write
// lock without a transaction, and the indexer calls it from the affected-by
// reporter — outside any store write call — never re-entrantly.
func (s *Store) RecordMutationFanoutTruncation(fact graph.ReceiptFanoutTruncation) {
	if s.coreless() {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	for _, acc := range s.mutationReceipts.active {
		if acc.fanoutOwned {
			continue
		}
		acc.fanoutTruncations = graph.MergeReceiptFanoutTruncation(acc.fanoutTruncations, fact)
	}
}

// RecordMutationFanoutTruncationIn attaches one bounded derived pass's
// completeness fact to EXACTLY ONE window: the receipt named by token.
//
// This is the attributed half of the axis. The token is the mutation's own
// identity, so a fact recorded here is a claim about the passes THAT mutation
// ran, inside the batch its window brackets — never about a concurrent
// repository's, and never about work done after the window closed (an unknown
// or already-ended token is a silent no-op, exactly as a late broadcast is).
//
// It takes writeMu for the same reason the broadcast does, records no row, and
// merges through graph.MergeReceiptFanoutTruncation so a chunked batch that
// re-applies its bound reports the UNION of dropped files, never a sum.
func (s *Store) RecordMutationFanoutTruncationIn(
	token graph.MutationReceiptToken,
	fact graph.ReceiptFanoutTruncation,
) {
	if s.coreless() {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	acc := s.mutationReceipts.active[token]
	if acc == nil {
		return
	}
	acc.fanoutTruncations = graph.MergeReceiptFanoutTruncation(acc.fanoutTruncations, fact)
}

// A mutation receipt observes the generation of the handle that opened it.
// Every handle of an open database shares the store core and so the open
// windows, but a write through a handle of another generation is not that
// window's mutation: a working-tree edit delta writing its generation while a
// watcher's window on the base is open must neither void the base window's
// receipt (which would send the watcher to a whole-repository resolve) nor
// widen its frontier. A window opened on a generation handle still observes
// that generation's own writes.
func (s *Store) observesMutationReceiptsLocked() bool {
	for _, acc := range s.mutationReceipts.active {
		if acc.viewGen == s.viewGen {
			return true
		}
	}
	return false
}

func (s *Store) hasActiveMutationReceiptsLocked() bool {
	return s.observesMutationReceiptsLocked()
}

func (s *Store) markMutationReceiptsIncompleteLocked() {
	if !s.observesMutationReceiptsLocked() {
		return
	}
	reason := graph.ReceiptIncompleteCallerReason()
	for _, acc := range s.mutationReceipts.active {
		if acc.viewGen == s.viewGen {
			acc.noteIncomplete(reason)
		}
	}
}

func (s *Store) mergeMutationReceiptLocked(delta *sqliteMutationReceiptAccumulator) {
	if delta == nil || !s.observesMutationReceiptsLocked() {
		return
	}
	for _, acc := range s.mutationReceipts.active {
		if acc.viewGen != s.viewGen {
			continue
		}
		if !delta.complete {
			reason := delta.incompleteReason
			if reason == "" {
				reason = "merged_incomplete_delta"
			}
			acc.noteIncomplete(reason)
		}
		acc.resolutionRelevant = acc.resolutionRelevant || delta.resolutionRelevant
		mergeSQLiteReceiptSet(acc.changedFiles, delta.changedFiles)
		mergeSQLiteReceiptSet(acc.unresolvedFiles, delta.unresolvedFiles)
		mergeSQLiteReceiptSet(acc.definitionFiles, delta.definitionFiles)
		mergeSQLiteReceiptSet(acc.targetNames, delta.targetNames)
		mergeSQLiteReceiptSet(acc.evictedNames, delta.evictedNames)
		mergeSQLiteReceiptSet(acc.targetIDs, delta.targetIDs)
		mergeSQLiteReceiptSet(acc.importCandidates, delta.importCandidates)
		// Per-pass fan-out facts merge on the union of dropped names, never
		// by appending, for the same reason they do inside one pass: a
		// chunked batch re-applies the bound and can reject one file twice.
		//
		// A window that owns its fan-out axis is excluded here for the same
		// reason it is excluded from the broadcast: a merged delta is another
		// writer's traffic on the shared store, and this window takes facts
		// only from the mutation that opened it.
		if !acc.fanoutOwned {
			for _, fact := range delta.fanoutTruncations {
				acc.fanoutTruncations = graph.MergeReceiptFanoutTruncation(acc.fanoutTruncations, fact)
			}
		}
	}
}

func mergeSQLiteReceiptSet(dst, src map[string]struct{}) {
	for value := range src {
		if value != "" {
			dst[value] = struct{}{}
		}
	}
}

func recordSQLiteAddedNode(acc *sqliteMutationReceiptAccumulator, n *graph.Node) {
	if acc == nil || n == nil || !graph.IsReferenceableSymbol(n.Kind) {
		return
	}
	if n.ID != "" {
		acc.targetIDs[n.ID] = struct{}{}
	}
	if n.Name != "" {
		acc.targetNames[n.Name] = struct{}{}
	}
	if n.QualName != "" {
		acc.targetNames[n.QualName] = struct{}{}
	}
	acc.resolutionRelevant = true
	if n.FilePath != "" {
		acc.definitionFiles[n.FilePath] = struct{}{}
	} else {
		acc.noteIncomplete("node_write_without_exact_file")
	}
}

// recordSQLiteChangedNodeIdentity records both sides of a single-ID node
// upsert. The old and final rows are known exactly, so their file frontier is
// sufficient for ResolveFilesAndIncoming to rebuild the current definition's
// incoming unresolved buckets without a whole-graph fallback. Missing files
// remain fail-closed only for referenceable sides; changes confined to
// non-referenceable nodes cannot affect name resolution.
func recordSQLiteChangedNodeIdentity(
	acc *sqliteMutationReceiptAccumulator,
	old sqliteMutationNodeIdentity,
	final *graph.Node,
) {
	if acc == nil || final == nil {
		return
	}
	oldReferenceable := graph.IsReferenceableSymbol(graph.NodeKind(old.kind))
	finalReferenceable := graph.IsReferenceableSymbol(final.Kind)
	if !oldReferenceable && !finalReferenceable {
		return
	}

	acc.resolutionRelevant = true
	if final.ID != "" {
		acc.targetIDs[final.ID] = struct{}{}
	}
	for _, name := range []string{old.name, old.qualName, final.Name, final.QualName} {
		if name != "" {
			acc.targetNames[name] = struct{}{}
		}
	}
	// The old identity's names vanished with it: the file still enters the
	// definition frontier, but it no longer declares those names, so nothing
	// in the file pass enumerates their stubs. They belong to the name
	// frontier for the same reason an evicted definition's names do.
	//
	// The one name that does NOT need the name pass is a name the final
	// identity still declares in the form the file frontier enumerates, and
	// that form is narrow: UnresolvedNameCandidateIDs reads Name only, and
	// collectIncrementalFileFrontierMode visits referenceable kinds only. So
	// matching final.QualName is not grounds to skip (that form is never
	// enumerated), and neither is matching final.Name when the final kind is
	// no longer referenceable (that node is never visited).
	for _, name := range []string{old.name, old.qualName} {
		if name == "" {
			continue
		}
		if finalReferenceable && name == final.Name {
			continue
		}
		acc.evictedNames[name] = struct{}{}
	}
	for _, filePath := range []string{old.filePath, final.FilePath} {
		if filePath != "" {
			acc.definitionFiles[filePath] = struct{}{}
		}
	}
	if oldReferenceable && old.filePath == "" || finalReferenceable && final.FilePath == "" {
		acc.noteIncomplete("node_identity_change_without_exact_file")
	}
}

// describeSQLiteEdge records what an edge names and the file it is in, without
// calling it new work for the resolver.
func describeSQLiteEdge(acc *sqliteMutationReceiptAccumulator, e *graph.Edge, exactFile string) {
	if acc == nil || e == nil {
		return
	}
	if e.To != "" {
		acc.targetIDs[e.To] = struct{}{}
	}
	if name := graph.UnresolvedName(e.To); name != "" {
		acc.targetNames[name] = struct{}{}
	}
	if e.Kind == graph.EdgeImports {
		if name := graph.UnresolvedName(e.To); name != "" {
			acc.importCandidates[name] = struct{}{}
		} else if e.To != "" {
			acc.importCandidates[e.To] = struct{}{}
		}
		if e.Alias != "" {
			acc.importCandidates[e.Alias] = struct{}{}
		}
	}
	if exactFile != "" {
		acc.changedFiles[exactFile] = struct{}{}
	}
}

func recordSQLiteAddedEdge(acc *sqliteMutationReceiptAccumulator, e *graph.Edge, exactFile string) {
	if acc == nil || e == nil {
		return
	}
	describeSQLiteEdge(acc, e, exactFile)
	if !graph.IsUnresolvedTarget(e.To) {
		return
	}
	acc.resolutionRelevant = true
	if graph.HasRestubProvenance(e) {
		// A restubbed surviving edge is rebound by the incoming/name
		// frontier, which restores its stashed provenance; its source file
		// must not join UnresolvedFiles, or the forward file pass
		// re-resolves it first and the restored tier is lost.
		return
	}
	if exactFile != "" {
		acc.unresolvedFiles[exactFile] = struct{}{}
	} else {
		acc.noteIncomplete("edge_write_without_exact_file")
	}
}

func sqliteIdentityForNode(n *graph.Node) sqliteMutationNodeIdentity {
	return sqliteMutationNodeIdentity{
		kind:       string(n.Kind),
		name:       n.Name,
		qualName:   n.QualName,
		filePath:   n.FilePath,
		repoPrefix: n.RepoPrefix,
	}
}

func (i sqliteMutationNodeIdentity) equalsNode(n *graph.Node) bool {
	return i.kind == string(n.Kind) && i.name == n.Name && i.qualName == n.QualName &&
		i.filePath == n.FilePath && i.repoPrefix == n.RepoPrefix
}

// mutationNodeIdentitiesTx preloads node identities in bounded batches. It is
// called only while receipts are active, so the steady indexing path pays no
// extra reads.
func mutationNodeIdentitiesTx(tx *sql.Tx, viewGen int64, ids []string) (map[string]sqliteMutationNodeIdentity, error) {
	return mutationNodeIdentitiesTxContext(context.Background(), tx, viewGen, ids)
}

func mutationNodeIdentitiesTxContext(ctx context.Context, tx *sql.Tx, viewGen int64, ids []string) (map[string]sqliteMutationNodeIdentity, error) {
	const chunkSize = 900
	unique := make(map[string]struct{}, len(ids))
	ordered := make([]string, 0, len(ids))
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if id == "" {
			continue
		}
		if _, exists := unique[id]; exists {
			continue
		}
		unique[id] = struct{}{}
		ordered = append(ordered, id)
	}
	identities := make(map[string]sqliteMutationNodeIdentity, len(ordered))
	for start := 0; start < len(ordered); start += chunkSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := start + chunkSize
		if end > len(ordered) {
			end = len(ordered)
		}
		chunk := ordered[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, len(chunk)+1)
		for _, id := range chunk {
			args = append(args, id)
		}
		// An id names one row per generation; the receipt describes the
		// mutation the writing handle made, so it reads that handle's row.
		args = append(args, viewGen)
		rows, err := tx.QueryContext(ctx,
			`SELECT id, kind, name, qual_name, file_path, repo_prefix FROM `+nodesByIDSource+` WHERE id IN (`+placeholders+`) AND view_gen = ?`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var identity sqliteMutationNodeIdentity
			if err := rows.Scan(&id, &identity.kind, &identity.name, &identity.qualName, &identity.filePath, &identity.repoPrefix); err != nil {
				_ = rows.Close()
				return nil, err
			}
			identities[id] = identity
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return identities, nil
}

var (
	_ graph.MutationReceiptStore = (*Store)(nil)
	// The bounded-fan-out completeness sink. Asserted here because the
	// indexer reaches it by optional-interface type assertion
	// (graph.NoteMutationFanoutTruncation): if this store stopped satisfying
	// it, a truncated affected-by pass would go back to reading as a complete
	// one on the production backend instead of failing to compile.
	_ graph.MutationFanoutRecorder = (*Store)(nil)
)
