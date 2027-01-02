package store_sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"math"
	"time"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
)

const (
	// Reindex transactions are simulated as one ordered set so intermediate
	// writes that cancel do not invalidate analysis or inflate receipts. SQL is
	// issued in VALUES relations bounded by the probed connection variable
	// limit and the shared argument-byte budget.
	reindexKeyParamsPerRow = 5
	reindexRowParamsPerRow = edgeInsertParams
	reindexRowMaxChunkSize = edgeInsertMaxChunkSize
)

type sqliteReindexKey struct {
	fromID   string
	toID     string
	kind     string
	filePath string
	line     int
}

type sqliteReindexRow struct {
	key                   sqliteReindexKey
	confidence            float64
	confidenceLabel       string
	origin                string
	tier                  string
	crossRepo             int64
	meta                  []byte
	resolveTerminal       sql.NullBool
	resolveTerminalReason sql.NullString
	semanticSource        sql.NullString
	receiptEdge           *graph.Edge
}

type sqliteReindexMutation struct {
	oldKey             sqliteReindexKey
	newRow             sqliteReindexRow
	resolvedConversion bool
	restate            func(*graph.Edge)
}

type sqliteResolvedConversionPlan struct {
	oldUnresolved   bool
	oldCounts       map[sqliteReindexKey]int
	newCounts       map[sqliteReindexKey]int
	fallbackDeletes []sqliteReindexKey
	fallbackInserts []sqliteReindexRow
}

func (p sqliteResolvedConversionPlan) updateCandidate(mutation sqliteReindexMutation, updateKind bool) bool {
	if p.oldCounts[mutation.oldKey] != 1 || p.newCounts[mutation.newRow.key] != 1 {
		return false
	}
	return (mutation.oldKey.kind != mutation.newRow.key.kind) == updateKind
}

type sqliteReindexSetStats struct {
	selectStatements                           int
	updateStatements                           int
	deleteStatements                           int
	insertStatements                           int
	updatedRows                                int
	deletedRows                                int
	insertedRows                               int
	fastPath, genericFallback, receiptFallback int
}

func (s sqliteReindexSetStats) writeStatements() int {
	return s.updateStatements + s.deleteStatements + s.insertStatements
}

func (s *sqliteReindexSetStats) add(other sqliteReindexSetStats) {
	s.selectStatements += other.selectStatements
	s.updateStatements += other.updateStatements
	s.deleteStatements += other.deleteStatements
	s.insertStatements += other.insertStatements
	s.updatedRows += other.updatedRows
	s.deletedRows += other.deletedRows
	s.insertedRows += other.insertedRows
	s.fastPath += other.fastPath
	s.genericFallback += other.genericFallback
	s.receiptFallback += other.receiptFallback
}

func (s *Store) reindexEdgesSetOriented(batch []graph.EdgeReindex) (sqliteReindexSetStats, error) {
	return s.reindexEdgesSetOrientedWithWindow(batch, 0)
}

func (s *Store) reindexEdgesSetOrientedWithWindow(batch []graph.EdgeReindex, maxWait time.Duration) (sqliteReindexSetStats, error) {
	var stats sqliteReindexSetStats
	txStart := 0
	for _, txEnd := range reindexChunkEnds(batch, reindexChunkSize, reindexChunkMaxSize) {
		txStats, err := s.reindexEdgesSetChunkWithWindow(batch[txStart:txEnd], maxWait)
		stats.add(txStats)
		if err != nil {
			if txStart > 0 && (errors.Is(err, errReindexWriterGateContended) || (maxWait > 0 && errors.Is(err, errSQLiteBusyRetryExhausted))) {
				// Earlier chunks committed on their own; say how far the batch got
				// so the dropped remainder is not mistaken for the whole batch.
				return stats, fmt.Errorf("%w (applied %d of %d rebinds)", err, txStart, len(batch))
			}
			return stats, err
		}
		txStart = txEnd
	}
	return stats, nil
}

// reindexChunkMaxSize bounds how far a reindex transaction may grow past
// reindexChunkSize to reach a safe cut, and with it one writer-gate hold.
const reindexChunkMaxSize = 2 * reindexChunkSize

// reindexChunkEnds splits batch into contiguous transactions, in input order,
// and returns each one's exclusive end index.
//
// Moving identities are freed only inside one transaction, so a chain or swap
// split across two can lose an edge: the first transaction sees the second's
// source as a stationary destination. A chunk therefore ends at the first index
// at least chunkSize entries in where no earlier entry shares an identity (old
// or new key) with a later one, or at maxSize entries when there is none.
//
// Identities are compared by hash: a collision can only lengthen a chunk.
func reindexChunkEnds(batch []graph.EdgeReindex, chunkSize, maxSize int) []int {
	if len(batch) == 0 {
		return nil // takes no writer gate
	}
	if len(batch) <= chunkSize {
		return []int{len(batch)}
	}
	seed := maphash.MakeSeed()
	hashes := func(reindex graph.EdgeReindex) [2]uint64 {
		return [2]uint64{
			maphash.Comparable(seed, sqliteReindexOldKey(reindex)),
			maphash.Comparable(seed, sqliteReindexNewKey(reindex.Edge)),
		}
	}
	last := make(map[uint64]int, 2*len(batch)) // the last index using an identity
	for i, reindex := range batch {
		if reindex.Edge == nil {
			continue
		}
		for _, h := range hashes(reindex) {
			last[h] = i
		}
	}
	var ends []int
	start, reach := 0, 0 // reach: the last index sharing an identity with the open chunk
	for i, reindex := range batch {
		if size := i - start; size >= maxSize || (size >= chunkSize && reach < i) {
			ends = append(ends, i)
			start, reach = i, 0
		}
		if reindex.Edge == nil {
			continue
		}
		for _, h := range hashes(reindex) {
			reach = max(reach, last[h])
		}
	}
	return append(ends, len(batch))
}

// reindexEdgesSetChunkWithWindow applies one bounded transaction of a reindex
// batch under its own writer-gate hold. The gate is released between chunks so
// a large rebind (a sparse generation build hands over hundreds of thousands)
// never starves the edge drain, the reconcile janitor or any other writer for
// longer than one chunk: chunks were already committed independently, so no
// caller could observe the batch as atomic, and each chunk re-reads the rows
// it rewrites inside its own transaction.
//
// Without a caller's limit (maxWait <= 0) the chunk also waits out an index
// build of the store itself (sqliteWriteGate.lockWithin).
func (s *Store) reindexEdgesSetChunkWithWindow(chunk []graph.EdgeReindex, maxWait time.Duration) (sqliteReindexSetStats, error) {
	var stats sqliteReindexSetStats
	window := s.sqliteBusyRetryWindow()
	suppressLog := false
	if maxWait > 0 {
		suppressLog = true
		if maxWait < window {
			window = maxWait
		}
	}
	lock := s.lockForRebind
	if maxWait > 0 {
		lock = s.writeMu.lockWithin
	}
	if gateErr := lock(window, maxWait <= 0); gateErr != nil {
		// Wrap the recoverable sentinel so ReindexEdges can tell a contended
		// gate (drop the batch, rebind later) apart from a fatal store error
		// (panic). gateErr stays wrapped too, so callers still see the
		// underlying context.DeadlineExceeded / Canceled.
		return stats, fmt.Errorf("%w: %w", errReindexWriterGateContended, gateErr)
	}
	defer s.writeMu.Unlock()

	var (
		changed             bool
		invalidatedAnalysis bool
		receipt             *sqliteReindexReceipt
	)
	err := s.withSQLiteBusyRetryWithWindow(context.Background(), "reindex_edges", window, suppressLog, func(ctx context.Context) error {
		var txErr error
		stats, changed, invalidatedAnalysis, receipt, txErr = s.reindexEdgesSetTransactionLocked(ctx, chunk)
		return txErr
	})
	if err != nil {
		return sqliteReindexSetStats{}, err
	}
	for _, r := range chunk {
		if r.Edge != nil && graph.IsUnresolvedTarget(r.Edge.To) {
			s.unresolvedInserts.Add(1)
		}
	}
	if invalidatedAnalysis {
		s.analysisGenerationPresent = s.analysisLatchRemaining
	}
	noteReindexWrites(stats)
	s.finishAnalysisMutationLocked(changed)
	s.noteEdgeEndpointRewriteLocked(changed)
	if changed {
		s.publishSQLiteReindexReceiptLocked(receipt)
	}
	return stats, nil
}

func (s *Store) reindexEdgesSetTransactionLocked(ctx context.Context, batch []graph.EdgeReindex) (
	stats sqliteReindexSetStats,
	changed bool,
	invalidatedAnalysis bool,
	receipt *sqliteReindexReceipt,
	err error,
) {
	mutations, err := sqliteReindexMutations(batch)
	if err != nil || len(mutations) == 0 {
		return stats, false, false, nil, err
	}

	// Probe before beginWriteContext checks out the writer connection. A fresh
	// single-connection Store cannot discover its limit while its own
	// transaction is holding that connection.
	variableLimit := s.sqliteBatchVariableLimitLocked()
	defer func() {
		// Persist a connection-specific fallback discovered while preparing any
		// of the three bounded reindex statement shapes.
		s.batchVariableLimit = variableLimit
	}()

	tx, err := s.beginWriteContext(ctx)
	if err != nil {
		return stats, false, false, nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	receipt = s.prepareSQLiteReindexReceiptTx(tx, batch)

	stats, err = s.applySQLiteReindexSetTx(ctx, tx, mutations, &variableLimit, receipt, true)
	if err != nil {
		return stats, false, false, nil, err
	}
	// Every in-place candidate is unique across both its old and new logical
	// key. UPDATE OR IGNORE completes the common case in one write; a short
	// RowsAffected count repairs the whole bounded chunk through the existing
	// ordered delete/insert path. Converging and duplicate-old mutations always
	// take that fallback directly, preserving first-candidate-wins semantics.
	changed = stats.updatedRows > 0 || stats.deletedRows > 0 || stats.insertedRows > 0
	if changed && s.analysisGenerationPresent {
		if err := s.invalidateAnalysisViewTx(tx); err != nil {
			return stats, false, false, nil, err
		}
		invalidatedAnalysis = true
	}
	if err := tx.Commit(); err != nil {
		return stats, false, false, nil, err
	}
	committed = true
	return stats, changed, invalidatedAnalysis, receipt, nil
}

// applySQLiteReindexSetTx applies the existing reindex set semantics in a
// caller-owned transaction. Ordinary writes keep the conversion fast path.
// Repository removal uses the contextual simulator and commits with its purge.
func (s *Store) applySQLiteReindexSetTx(ctx context.Context, tx *sql.Tx, mutations []sqliteReindexMutation, variableLimit *int, receipt *sqliteReindexReceipt, allowFastPath bool) (stats sqliteReindexSetStats, err error) {
	var sqlTx sqliteReindexTx = tx
	if mutations, err = restateSQLiteReindexMutations(tx, s.viewGen, mutations, variableLimit); err != nil || len(mutations) == 0 {
		return stats, err
	}
	var conversionPlan sqliteResolvedConversionPlan
	var resolvedConversionFastPath bool
	if allowFastPath {
		conversionPlan, resolvedConversionFastPath = sqliteResolvedConversionUpdatePlan(mutations)
	} else {
		sqlTx = contextualSQLiteReindexTx{tx: tx, ctx: ctx}
	}
	// A reverse conversion creates a new unresolved edge. While a mutation
	// receipt is active, retain the generic simulator's exact insert accounting:
	// UPDATE OR IGNORE reports only an aggregate row count and cannot distinguish
	// successful updates from destination collisions. Cold guard passes run
	// outside the receipt window and keep the in-place fast path.
	if resolvedConversionFastPath && receipt != nil && !conversionPlan.oldUnresolved {
		resolvedConversionFastPath = false
		stats.receiptFallback = 1
	}

	var deletes []sqliteReindexKey
	var inserts []sqliteReindexRow
	if resolvedConversionFastPath {
		stats.fastPath = 1
		deletes = conversionPlan.fallbackDeletes
		inserts = conversionPlan.fallbackInserts

		updated, statements, repairDeletes, repairInserts, updateErr :=
			updateSQLiteResolvedConversionsTxLimited(tx, s.viewGen, mutations, conversionPlan, false)
		if updateErr != nil {
			return stats, updateErr
		}
		stats.updatedRows += updated
		stats.updateStatements += statements
		deletes = append(deletes, repairDeletes...)
		inserts = append(inserts, repairInserts...)

		updated, statements, repairDeletes, repairInserts, updateErr =
			updateSQLiteResolvedConversionsTxLimited(tx, s.viewGen, mutations, conversionPlan, true)
		if updateErr != nil {
			return stats, updateErr
		}
		stats.updatedRows += updated
		stats.updateStatements += statements
		deletes = append(deletes, repairDeletes...)
		inserts = append(inserts, repairInserts...)
	} else {
		if stats.receiptFallback == 0 {
			stats.genericFallback = 1
		}
		keys := sqliteReindexKeys(mutations)
		initial, selectStatements, selectErr := sqliteReindexRowsTxLimited(sqlTx, s.viewGen, keys, variableLimit)
		if selectErr != nil {
			return stats, selectErr
		}
		stats.selectStatements = selectStatements
		deletes, inserts = simulateSQLiteReindexSet(initial, keys, mutations)
	}

	stats.deletedRows, stats.deleteStatements, err = deleteSQLiteReindexRowsTxLimited(sqlTx, s.viewGen, deletes, variableLimit)
	if err != nil {
		return stats, err
	}
	stats.insertedRows, stats.insertStatements, err = insertSQLiteReindexRowsTxLimited(sqlTx, s.viewGen, inserts, variableLimit)
	if err != nil {
		return stats, err
	}
	if !resolvedConversionFastPath && stats.insertedRows != len(inserts) {
		return stats, fmt.Errorf(
			"store_sqlite: set reindex inserted %d of %d simulated rows",
			stats.insertedRows, len(inserts),
		)
	}
	for _, row := range inserts {
		receipt.recordInserted(row.receiptEdge, true)
	}
	return stats, nil
}

// The bounded statements accept both an ordinary SQL transaction and a
// request-bound view of a transaction with an independently owned lifetime.
type sqliteReindexTx interface {
	Query(string, ...any) (*sql.Rows, error)
	Exec(string, ...any) (sql.Result, error)
}

type contextualSQLiteReindexTx struct {
	tx  *sql.Tx
	ctx context.Context
}

func (t contextualSQLiteReindexTx) Query(query string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(t.ctx, query, args...)
}

func (t contextualSQLiteReindexTx) Exec(query string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(t.ctx, query, args...)
}

// reindexTextTx resolves edge texts under the context a sqliteReindexTx has.
type reindexTextTx struct{ sqliteReindexTx }

func (t reindexTextTx) QueryContext(_ context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.Query(query, args...)
}

func (t reindexTextTx) ExecContext(_ context.Context, query string, args ...any) (sql.Result, error) {
	return t.Exec(query, args...)
}

func sqliteReindexMutations(batch []graph.EdgeReindex) ([]sqliteReindexMutation, error) {
	mutations := make([]sqliteReindexMutation, 0, len(batch))
	for _, reindex := range batch {
		edge := reindex.Edge
		if edge == nil {
			continue
		}
		// An entry whose identity did not move is NOT skipped: it still
		// carries payload. The resolver's terminal-clearing pass hands edges
		// back with an unchanged target and a cleared terminal stamp, and
		// skipping those would leave the stale stamp on the row, keeping the
		// edge permanently excluded from later resolution.
		//
		// Such an entry becomes a mutation whose old and new keys are equal.
		// The simulator compares it against the stored row and emits writes
		// only on a real difference, so an idempotent replay still touches
		// nothing.
		newRow, err := sqliteReindexRowForEdge(edge)
		if err != nil {
			return nil, err
		}
		oldKey := sqliteReindexOldKey(reindex)
		mutations = append(mutations, sqliteReindexMutation{
			oldKey:  oldKey,
			newRow:  newRow,
			restate: reindex.Restate,
			resolvedConversion: !reindex.RefreshIdentity &&
				graph.IsUnresolvedTarget(oldKey.toID) != graph.IsUnresolvedTarget(newRow.key.toID),
		})
	}
	return mutations, nil
}

// sqliteReindexOldKey is the stored identity a non-nil entry moves away from.
// A resolver rebind changes only To (and Kind through OldKind); an identity
// refresh may also move From, FilePath and Line.
func sqliteReindexOldKey(reindex graph.EdgeReindex) sqliteReindexKey {
	edge := reindex.Edge
	oldFrom := edge.From
	oldKind := reindex.OldKind
	if oldKind == "" {
		oldKind = edge.Kind
	}
	oldFilePath, oldLine := edge.FilePath, edge.Line
	if reindex.RefreshIdentity {
		if reindex.OldFrom != "" {
			oldFrom = reindex.OldFrom
		}
		oldFilePath, oldLine = reindex.OldFilePath, reindex.OldLine
	}
	return sqliteReindexKey{
		fromID: oldFrom, toID: reindex.OldTo, kind: string(oldKind),
		filePath: oldFilePath, line: oldLine,
	}
}

// sqliteReindexNewKey is the identity an entry writes, the same key
// sqliteReindexRowForEdge builds, without encoding the payload.
func sqliteReindexNewKey(edge *graph.Edge) sqliteReindexKey {
	return sqliteReindexKey{
		fromID: edge.From, toID: edge.To, kind: string(edge.Kind),
		filePath: edge.FilePath, line: edge.Line,
	}
}

// restateSQLiteReindexMutations builds the mutations with an EdgeReindex.Restate
// again from the rows stored now, and leaves out the ones that have none.
func restateSQLiteReindexMutations(tx sqliteReindexTx, viewGen int64, mutations []sqliteReindexMutation, variableLimit *int) ([]sqliteReindexMutation, error) {
	var keys []sqliteReindexKey
	for _, mutation := range mutations {
		if mutation.restate != nil {
			keys = append(keys, mutation.oldKey)
		}
	}
	if len(keys) == 0 {
		return mutations, nil
	}
	stored, _, err := sqliteReindexRowsTxLimited(tx, viewGen, keys, variableLimit)
	if err != nil {
		return nil, err
	}
	kept := make([]sqliteReindexMutation, 0, len(mutations))
	for _, mutation := range mutations {
		if mutation.restate != nil {
			row, ok := stored[mutation.oldKey]
			if !ok {
				continue
			}
			edge := mutation.newRow.receiptEdge
			if err := row.restore(edge); err != nil {
				return nil, err
			}
			mutation.restate(edge)
			if mutation.newRow, err = sqliteReindexRowForEdge(edge); err != nil {
				return nil, err
			}
			mutation.resolvedConversion = edge.From == row.key.fromID && edge.FilePath == row.key.filePath && edge.Line == row.key.line &&
				graph.IsUnresolvedTarget(row.key.toID) != graph.IsUnresolvedTarget(edge.To)
		}
		kept = append(kept, mutation)
	}
	return kept, nil
}

// restore gives edge what the row stores.
func (row sqliteReindexRow) restore(edge *graph.Edge) error {
	meta, err := decodeMeta(row.meta)
	if err != nil {
		return err
	}
	*edge = graph.Edge{
		From: row.key.fromID, To: row.key.toID, Kind: graph.EdgeKind(row.key.kind),
		FilePath: row.key.filePath, Line: row.key.line,
		Confidence: row.confidence, ConfidenceLabel: row.confidenceLabel,
		Origin: row.origin, Tier: row.tier, CrossRepo: row.crossRepo != 0, Meta: meta,
	}
	restorePromotedEdgeMeta(edge, promotedEdgeMeta{
		resolveTerminal: row.resolveTerminal, resolveTerminalReason: row.resolveTerminalReason, semanticSource: row.semanticSource,
	})
	return nil
}

// sqliteReindexKeys materializes the generic simulator's affected identity set.
// Namespace conversions avoid this allocation entirely; it is built only after
// the conversion planner rejects (or receipt safety disables) the fast path.
func sqliteReindexKeys(mutations []sqliteReindexMutation) []sqliteReindexKey {
	keys := make([]sqliteReindexKey, 0, len(mutations)*2)
	seen := make(map[sqliteReindexKey]struct{}, len(mutations)*2)
	add := func(key sqliteReindexKey) {
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	for _, mutation := range mutations {
		add(mutation.oldKey)
		add(mutation.newRow.key)
	}
	return keys
}

// sqliteResolvedConversionUpdatePlan recognizes uniform transitions across the
// unresolved-target namespace boundary. It validates direction before building
// any count maps, then retains only the counts needed to identify one-to-one
// in-place updates. Duplicate old keys and converging destinations preserve the
// ordered delete/insert path; its map and slices stay nil on the common unique
// conversion path.
func sqliteResolvedConversionUpdatePlan(mutations []sqliteReindexMutation) (sqliteResolvedConversionPlan, bool) {
	if len(mutations) == 0 {
		return sqliteResolvedConversionPlan{}, false
	}
	oldUnresolved := graph.IsUnresolvedTarget(mutations[0].oldKey.toID)
	newUnresolved := graph.IsUnresolvedTarget(mutations[0].newRow.key.toID)
	if oldUnresolved == newUnresolved {
		return sqliteResolvedConversionPlan{}, false
	}
	for _, mutation := range mutations {
		if !mutation.resolvedConversion ||
			graph.IsUnresolvedTarget(mutation.oldKey.toID) != oldUnresolved ||
			graph.IsUnresolvedTarget(mutation.newRow.key.toID) != newUnresolved {
			return sqliteResolvedConversionPlan{}, false
		}
	}

	plan := sqliteResolvedConversionPlan{
		oldUnresolved: oldUnresolved,
		oldCounts:     make(map[sqliteReindexKey]int, len(mutations)),
		newCounts:     make(map[sqliteReindexKey]int, len(mutations)),
	}
	for _, mutation := range mutations {
		plan.oldCounts[mutation.oldKey]++
		plan.newCounts[mutation.newRow.key]++
	}

	var fallbackOld map[sqliteReindexKey]struct{}
	for _, mutation := range mutations {
		if plan.updateCandidate(mutation, mutation.oldKey.kind != mutation.newRow.key.kind) {
			continue
		}
		if fallbackOld == nil {
			fallbackOld = make(map[sqliteReindexKey]struct{})
		}
		if _, seen := fallbackOld[mutation.oldKey]; !seen {
			fallbackOld[mutation.oldKey] = struct{}{}
			plan.fallbackDeletes = append(plan.fallbackDeletes, mutation.oldKey)
		}
		// Do not deduplicate destinations: INSERT OR IGNORE preserves the
		// generic simulator's input-order, first-candidate-wins contract.
		plan.fallbackInserts = append(plan.fallbackInserts, mutation.newRow)
	}
	return plan, true
}

func sqliteReindexRowForEdge(edge *graph.Edge) (sqliteReindexRow, error) {
	promoted, blobMeta := extractPromotedEdgeMeta(edge.Meta)
	meta, err := encodeMeta(blobMeta)
	if err != nil {
		return sqliteReindexRow{}, err
	}
	var crossRepo int64
	if edge.CrossRepo {
		crossRepo = 1
	}
	return sqliteReindexRow{
		key: sqliteReindexKey{
			fromID: edge.From, toID: edge.To, kind: string(edge.Kind),
			filePath: edge.FilePath, line: edge.Line,
		},
		confidence:            edge.Confidence,
		confidenceLabel:       edge.ConfidenceLabel,
		origin:                edge.Origin,
		tier:                  edge.Tier,
		crossRepo:             crossRepo,
		meta:                  meta,
		resolveTerminal:       promoted.resolveTerminal,
		resolveTerminalReason: promoted.resolveTerminalReason,
		semanticSource:        promoted.semanticSource,
		receiptEdge:           edge,
	}, nil
}

func updateSQLiteResolvedConversionsTxLimited(
	tx *sql.Tx,
	viewGen int64,
	mutations []sqliteReindexMutation,
	plan sqliteResolvedConversionPlan,
	updateKind bool,
) (
	updatedRows int,
	statements int,
	repairDeletes []sqliteReindexKey,
	repairInserts []sqliteReindexRow,
	err error,
) {
	if len(mutations) == 0 {
		return 0, 0, nil, nil, nil
	}
	candidates := make([]sqliteReindexMutation, 0, len(mutations))
	for _, mutation := range mutations {
		if !plan.updateCandidate(mutation, updateKind) {
			continue
		}
		if !jsonSafeResolvedConversion(mutation) {
			// json.Marshal would corrupt this row (invalid UTF-8 rewrites to
			// U+FFFD — fatal on a SET column, where the mangled value would
			// commit — and a non-finite confidence fails the whole Marshal).
			// The repair path binds raw bytes and keeps it exact.
			repairDeletes = append(repairDeletes, mutation.oldKey)
			repairInserts = append(repairInserts, mutation.newRow)
			continue
		}
		candidates = append(candidates, mutation)
	}
	targets := newEdgeTextSet()
	for _, mutation := range candidates {
		targets.add(mutation.newRow.key.toID)
	}
	targetKeys, err := targets.intern(context.Background(), tx, "symbol_ids", false)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	stage := sqliteResolvedConversionMatchJSONStatement(updateKind)
	apply := sqliteResolvedConversionApplySQL(updateKind)
	for start := 0; start < len(candidates); {
		payload, rowCount, encodeErr := encodeResolvedConversionRows(candidates[start:], targetKeys, updateKind)
		if encodeErr != nil {
			return updatedRows, statements, repairDeletes, repairInserts, encodeErr
		}
		result, execErr := countEdgeWrite(applyEdgeUpdateMatches(tx, stage, []any{payload, viewGen}, apply))
		if execErr != nil {
			return updatedRows, statements, repairDeletes, repairInserts, execErr
		}
		statements++
		affected64, affectedErr := result.RowsAffected()
		if affectedErr != nil {
			return updatedRows, statements, repairDeletes, repairInserts, affectedErr
		}
		affected := int(affected64)
		if affected < 0 || affected > rowCount {
			return updatedRows, statements, repairDeletes, repairInserts, fmt.Errorf(
				"store_sqlite: resolved conversion update affected %d of %d rows",
				affected, rowCount,
			)
		}
		updatedRows += affected
		if affected != rowCount {
			// UPDATE OR IGNORE cannot identify which rows were skipped without
			// materializing RETURNING rows. Replaying the whole bounded chunk is
			// exact: successful rows already occupy their destination, while
			// missing sources and destination collisions are repaired below.
			for _, mutation := range candidates[start : start+rowCount] {
				repairDeletes = append(repairDeletes, mutation.oldKey)
				repairInserts = append(repairInserts, mutation.newRow)
			}
		}
		start += rowCount
	}
	return updatedRows, statements, repairDeletes, repairInserts, nil
}

// jsonSafeResolvedConversion reports whether every value the JSON transport
// would carry survives json.Marshal byte-exact: strings must be valid UTF-8
// (Marshal rewrites invalid bytes to U+FFFD — on a WHERE column that is a
// self-healing miss, but on a SET column the mangled value would commit) and
// confidence must be finite (Marshal rejects NaN/Inf outright). meta is
// exempt — it rides hex-armored.
func jsonSafeResolvedConversion(mutation sqliteReindexMutation) bool {
	row := mutation.newRow
	if math.IsNaN(row.confidence) || math.IsInf(row.confidence, 0) {
		return false
	}
	for _, s := range []string{
		mutation.oldKey.fromID, mutation.oldKey.toID, mutation.oldKey.kind,
		mutation.oldKey.filePath, row.key.kind,
		row.confidenceLabel, row.origin, row.tier,
		row.resolveTerminalReason.String, row.semanticSource.String,
	} {
		if !utf8.ValidString(s) {
			return false
		}
	}
	return true
}

// encodeResolvedConversionRows marshals a bounded prefix of the candidates as
// one json_each relation: positional arrays in patch-column order. meta rides
// hex-encoded — its compact binary encoding is not UTF-8-safe inside JSON,
// and unhex() restores the exact bytes — while NULL-able columns become JSON
// null. Bounded by reindexRowMaxChunkSize rows and sqliteBatchMaxBoundBytes
// of estimated payload; the first row is always taken, so every call makes
// progress. The estimate counts raw bytes and ignores JSON escaping
// inflation (~2x on backslash-heavy ids) — it is a soft memory bound, far
// below SQLite's bound-length limit, not an exact guard.
func encodeResolvedConversionRows(candidates []sqliteReindexMutation, targetKeys textKeys, updateKind bool) (string, int, error) {
	rows := make([]any, 0, minInt(len(candidates), reindexRowMaxChunkSize))
	estimated := 0
	for _, mutation := range candidates {
		if len(rows) >= reindexRowMaxChunkSize {
			break
		}
		size := resolvedConversionRowEstimate(mutation)
		if len(rows) > 0 && estimated+size > sqliteBatchMaxBoundBytes {
			break
		}
		target, err := targetKeys.of(mutation.newRow.key.toID)
		if err != nil {
			return "", 0, err
		}
		rows = append(rows, resolvedConversionJSONRow(mutation, target, updateKind))
		estimated += size
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		return "", 0, err
	}
	return string(encoded), len(rows), nil
}

func resolvedConversionRowEstimate(mutation sqliteReindexMutation) int {
	row := mutation.newRow
	return len(mutation.oldKey.fromID) + len(mutation.oldKey.toID) +
		len(mutation.oldKey.kind) + len(mutation.oldKey.filePath) +
		len(row.key.kind) + len(row.confidenceLabel) +
		len(row.origin) + len(row.tier) + 2*len(row.meta) +
		len(row.resolveTerminalReason.String) + len(row.semanticSource.String) + 64
}

func resolvedConversionJSONRow(mutation sqliteReindexMutation, target int64, updateKind bool) []any {
	row := mutation.newRow
	out := make([]any, 0, 17)
	out = append(out,
		mutation.oldKey.fromID, mutation.oldKey.toID, mutation.oldKey.kind,
		mutation.oldKey.filePath, mutation.oldKey.line,
		target, unresolvedFlag(row.key.toID),
	)
	if updateKind {
		out = append(out, row.key.kind)
	}
	var meta any
	if row.meta != nil {
		meta = hex.EncodeToString(row.meta)
	}
	var terminal any
	if row.resolveTerminal.Valid {
		if row.resolveTerminal.Bool {
			terminal = 1
		} else {
			terminal = 0
		}
	}
	var reason any
	if row.resolveTerminalReason.Valid {
		reason = row.resolveTerminalReason.String
	}
	var semantic any
	if row.semanticSource.Valid {
		semantic = row.semanticSource.String
	}
	out = append(out,
		row.confidence, row.confidenceLabel, row.origin, row.tier,
		row.crossRepo, meta, terminal, reason, semantic,
	)
	return out
}

// sqliteResolvedConversionMatchJSONStatement stages the resolved-conversion
// update arm over a json_each relation (edge_update_matches.go): the whole
// chunk rides ONE bound variable, where the per-row VALUES form paid the
// driver's bind cost for 15-16 parameters per row. meta travels hex-encoded
// (binary; see encodeResolvedConversionRows) and unhex() restores the exact
// bytes; JSON numbers and nulls land as INTEGER/REAL/NULL, with the edges
// column affinity settling confidence to REAL when the apply step writes it.
// It binds (payload, generation).
//
// The join order is pinned, not left to the planner. json_each reports a
// constant cost of 1 per scan, so an UPDATE ... FROM json_each(?) joined on
// the edge identity was planned as "SEARCH edges USING INDEX (view_gen=?)"
// outer and json_each inner: every stored edge of the generation re-parsed the
// entire chunk payload. A chunk of c rows over a generation of G edges cost
// O(G * c * row bytes), and the whole reindex O(G * N) — a 10k-edge
// generation took minutes and a 200k-edge sparse build held the writer gate
// for an hour. A later UPDATE ... FROM over a MATERIALIZED target CTE still
// let the planner reorder the outer join, and under tiny stale sqlite_stat1 it
// scanned every edge of every generation (edges_by_generation). Here the patch
// drives with CROSS JOIN, every patch row is one probe of the identity index,
// and the apply step reaches each matched edge through its rowid. The JSON
// payload is parsed exactly once per chunk. The plan dedupes old identities,
// so each edge is staged at most once.
func sqliteResolvedConversionMatchJSONStatement(updateKind bool) string {
	newKindColumn, kindTargetCol, kindSourceCol, shift := "", "", "", 0
	if updateKind {
		newKindColumn = `
			value ->> 7 AS new_kind,`
		kindTargetCol = `kind, `
		kindSourceCol = `p.new_kind, `
		shift = 1
	}
	col := func(i int) string { return fmt.Sprintf("value ->> %d", i+shift) }
	return `WITH patch AS (SELECT
			value ->> 0 AS old_from_id,
			value ->> 1 AS old_to_id,
			value ->> 2 AS old_kind,
			value ->> 3 AS file_path,
			value ->> 4 AS line,
			value ->> 5 AS new_to_key,
			value ->> 6 AS new_is_unresolved,` + newKindColumn + `
			CAST(` + col(7) + ` AS REAL) AS confidence,
			` + col(8) + ` AS confidence_label,
			` + col(9) + ` AS origin,
			` + col(10) + ` AS tier,
			` + col(11) + ` AS cross_repo,
			unhex(` + col(12) + `) AS meta,
			` + col(13) + ` AS resolve_terminal,
			` + col(14) + ` AS resolve_terminal_reason,
			` + col(15) + ` AS semantic_source
		FROM json_each(?))
	INSERT INTO temp.edge_update_matches(edge_id, to_key, is_unresolved, ` + kindTargetCol + `confidence, confidence_label, origin, tier,
		cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source)
	SELECT e.id, p.new_to_key, p.new_is_unresolved, ` + kindSourceCol + `p.confidence, p.confidence_label, p.origin, p.tier,
		p.cross_repo, p.meta, p.resolve_terminal, p.resolve_terminal_reason, p.semantic_source
	FROM patch AS p
	CROSS JOIN edges AS e INDEXED BY edges_by_from_line_kind
	  ON e.from_key = (SELECT key FROM symbol_ids WHERE text = p.old_from_id)
	 AND e.to_key = (SELECT key FROM symbol_ids WHERE text = p.old_to_id)
	 AND e.kind = p.old_kind
	 AND e.file_key = (SELECT key FROM edge_paths WHERE text = p.file_path)
	 AND e.line = p.line
	 AND e.view_gen = ?`
}

// sqliteResolvedConversionApplySQL writes the staged conversions; a rebind
// onto an identity that already exists is ignored and repaired by the caller.
func sqliteResolvedConversionApplySQL(updateKind bool) string {
	if updateKind {
		return resolvedConversionApplyWithKindSQL
	}
	return resolvedConversionApplySQL
}

var (
	resolvedConversionApplySQL = edgeUpdateMatchApplySQL("UPDATE OR IGNORE",
		"to_key", "is_unresolved", "confidence", "confidence_label", "origin", "tier", "cross_repo",
		"meta", "resolve_terminal", "resolve_terminal_reason", "semantic_source")
	resolvedConversionApplyWithKindSQL = edgeUpdateMatchApplySQL("UPDATE OR IGNORE",
		"to_key", "is_unresolved", "kind", "confidence", "confidence_label", "origin", "tier", "cross_repo",
		"meta", "resolve_terminal", "resolve_terminal_reason", "semantic_source")
)

// sqliteReindexRowsTxLimited reads the stored rows the simulator compares
// against. It binds the generation the deletes and inserts below use, so the
// simulated before-state and the writes that act on it describe one corpus.
func sqliteReindexRowsTxLimited(tx sqliteReindexTx, viewGen int64, keys []sqliteReindexKey, variableLimit *int) (map[sqliteReindexKey]sqliteReindexRow, int, error) {
	out := make(map[sqliteReindexKey]sqliteReindexRow, len(keys))
	if len(keys) == 0 {
		return out, 0, nil
	}
	if variableLimit == nil || *variableLimit <= 0 {
		fallback := sqliteFallbackVariableLimit
		variableLimit = &fallback
	}

	rowLimit := batchRowsForVariableLimit(*variableLimit, reindexKeyParamsPerRow, len(keys))
	statements := 0
	for pos := 0; pos < len(keys); {
		chunkStart := pos
		args := make([]any, 0, rowLimit*reindexKeyParamsPerRow+1)
		argBytes := 0
		rowCount := 0
		for pos < len(keys) && rowCount < rowLimit {
			key := keys[pos]
			argStart := len(args)
			args = append(args, key.fromID, key.toID, key.kind, key.filePath, key.line)
			rowBytes := sqliteBoundArgsBytes(args[argStart:])
			if rowCount > 0 && argBytes+rowBytes > sqliteBatchMaxBoundBytes {
				args = args[:argStart]
				break
			}
			pos++
			rowCount++
			argBytes += rowBytes
		}
		args = append(args, viewGen)

		query := sqliteReindexRowsSQL(rowCount)
		rows, err := tx.Query(query, args...)
		if tooManySQLVariables(err) && rowCount > 1 {
			rowLimit = lowerBatchVariableLimit(variableLimit, reindexKeyParamsPerRow, rowCount)
			pos = chunkStart
			continue
		}
		if err != nil {
			return nil, statements, err
		}
		statements++
		for rows.Next() {
			var row sqliteReindexRow
			if err := rows.Scan(
				&row.key.fromID, &row.key.toID, &row.key.kind, &row.key.filePath, &row.key.line,
				&row.confidence, &row.confidenceLabel, &row.origin, &row.tier, &row.crossRepo,
				&row.meta, &row.resolveTerminal, &row.resolveTerminalReason, &row.semanticSource,
			); err != nil {
				_ = rows.Close()
				return nil, statements, err
			}
			out[row.key] = row
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, statements, err
		}
		if err := rows.Close(); err != nil {
			return nil, statements, err
		}
	}
	return out, statements, nil
}

func simulateSQLiteReindexSet(
	initial map[sqliteReindexKey]sqliteReindexRow,
	keys []sqliteReindexKey,
	mutations []sqliteReindexMutation,
) (deletes []sqliteReindexKey, inserts []sqliteReindexRow) {
	state := make(map[sqliteReindexKey]sqliteReindexRow, len(initial)+len(mutations))
	for key, row := range initial {
		state[key] = row
	}
	// Free every moving stored identity before choosing destination payloads.
	// A chain or swap must not mistake a moving sibling for a stationary row.
	moving := make(map[sqliteReindexKey]bool, len(mutations))
	for _, mutation := range mutations {
		if mutation.oldKey != mutation.newRow.key {
			moving[mutation.oldKey] = true
			delete(state, mutation.oldKey)
		}
	}
	for _, mutation := range mutations {
		if mutation.oldKey == mutation.newRow.key {
			if !moving[mutation.oldKey] {
				// Do not resurrect an identity that this batch moves away.
				state[mutation.newRow.key] = mutation.newRow
			}
			continue
		}
		if _, stored := initial[mutation.oldKey]; !stored {
			// An intermediate identity created by an earlier entry still
			// applies in order, preserving net cancellation within a batch.
			delete(state, mutation.oldKey)
		}
		if _, exists := state[mutation.newRow.key]; !exists {
			state[mutation.newRow.key] = mutation.newRow
		}
	}

	for _, key := range keys {
		before, existed := initial[key]
		after, remains := state[key]
		switch {
		case existed && !remains:
			deletes = append(deletes, key)
		case !existed && remains:
			inserts = append(inserts, after)
		case existed && remains && !equalSQLiteReindexRows(before, after):
			deletes = append(deletes, key)
			inserts = append(inserts, after)
		}
	}
	return deletes, inserts
}

func equalSQLiteReindexRows(left, right sqliteReindexRow) bool {
	return left.key == right.key &&
		left.confidence == right.confidence &&
		left.confidenceLabel == right.confidenceLabel &&
		left.origin == right.origin &&
		left.tier == right.tier &&
		left.crossRepo == right.crossRepo &&
		(left.meta == nil) == (right.meta == nil) && bytes.Equal(left.meta, right.meta) &&
		left.resolveTerminal == right.resolveTerminal &&
		left.resolveTerminalReason == right.resolveTerminalReason &&
		left.semanticSource == right.semanticSource
}

func deleteSQLiteReindexRowsTxLimited(tx sqliteReindexTx, viewGen int64, keys []sqliteReindexKey, variableLimit *int) (int, int, error) {
	if len(keys) == 0 {
		return 0, 0, nil
	}
	if variableLimit == nil || *variableLimit <= 0 {
		fallback := sqliteFallbackVariableLimit
		variableLimit = &fallback
	}

	rowLimit := batchRowsForVariableLimit(*variableLimit, reindexKeyParamsPerRow, len(keys))
	changed := 0
	statements := 0
	for pos := 0; pos < len(keys); {
		chunkStart := pos
		args := make([]any, 0, rowLimit*reindexKeyParamsPerRow+1)
		argBytes := 0
		rowCount := 0
		for pos < len(keys) && rowCount < rowLimit {
			key := keys[pos]
			argStart := len(args)
			args = append(args, key.fromID, key.toID, key.kind, key.filePath, key.line)
			rowBytes := sqliteBoundArgsBytes(args[argStart:])
			if rowCount > 0 && argBytes+rowBytes > sqliteBatchMaxBoundBytes {
				args = args[:argStart]
				break
			}
			pos++
			rowCount++
			argBytes += rowBytes
		}
		args = append(args, viewGen)

		query := edgeExactDeleteByIdentitySQL(multiValues(rowCount, reindexKeyParamsPerRow))
		result, err := countEdgeWrite(tx.Exec(query, args...))
		if tooManySQLVariables(err) && rowCount > 1 {
			rowLimit = lowerBatchVariableLimit(variableLimit, reindexKeyParamsPerRow, rowCount)
			pos = chunkStart
			continue
		}
		if err != nil {
			return changed, statements, err
		}
		statements++
		rows, err := result.RowsAffected()
		if err != nil {
			return changed, statements, err
		}
		changed += int(rows)
	}
	return changed, statements, nil
}

func insertSQLiteReindexRowsTxLimited(tx sqliteReindexTx, viewGen int64, rows []sqliteReindexRow, variableLimit *int) (int, int, error) {
	if len(rows) == 0 {
		return 0, 0, nil
	}
	if variableLimit == nil || *variableLimit <= 0 {
		fallback := sqliteFallbackVariableLimit
		variableLimit = &fallback
	}

	texts := newEdgeTexts()
	for _, row := range rows {
		texts.add(row.key.fromID, row.key.toID, row.key.filePath)
	}
	keys, err := texts.intern(context.Background(), reindexTextTx{tx}, false)
	if err != nil {
		return 0, 0, err
	}
	rowLimit := batchRowsForVariableLimit(*variableLimit, reindexRowParamsPerRow, reindexRowMaxChunkSize)
	changed := 0
	statements := 0
	for pos := 0; pos < len(rows); {
		chunkStart := pos
		args := make([]any, 0, rowLimit*reindexRowParamsPerRow)
		argBytes := 0
		rowCount := 0
		for pos < len(rows) && rowCount < rowLimit {
			row := rows[pos]
			argStart := len(args)
			from, to, file, err := keys.ofTexts(row.key.fromID, row.key.toID, row.key.filePath)
			if err != nil {
				return changed, statements, err
			}
			args = append(args,
				viewGen,
				from, to, row.key.kind, file, row.key.line,
				row.confidence, row.confidenceLabel, row.origin, row.tier,
				row.crossRepo, row.meta, row.resolveTerminal, row.resolveTerminalReason, row.semanticSource,
				unresolvedFlag(row.key.toID),
			)
			rowBytes := sqliteBoundArgsBytes(args[argStart:])
			if rowCount > 0 && argBytes+rowBytes > sqliteBatchMaxBoundBytes {
				args = args[:argStart]
				break
			}
			pos++
			rowCount++
			argBytes += rowBytes
		}

		query := `INSERT OR IGNORE INTO edges (` + edgeInsertColumns + `) VALUES ` + multiValues(rowCount, reindexRowParamsPerRow)
		result, err := countEdgeWrite(tx.Exec(query, args...))
		if tooManySQLVariables(err) && rowCount > 1 {
			rowLimit = lowerBatchVariableLimit(variableLimit, reindexRowParamsPerRow, rowCount)
			pos = chunkStart
			continue
		}
		if err != nil {
			return changed, statements, err
		}
		statements++
		inserted, err := result.RowsAffected()
		if err != nil {
			return changed, statements, err
		}
		changed += int(inserted)
	}
	return changed, statements, nil
}

// Drive from the bounded identities even when stale statistics describe a tiny
// generation. Reversing this join scans every generation edge per identity.
func sqliteReindexRowsSQL(rowCount int) string {
	return `WITH wanted(from_id, to_id, kind, file_path, line) AS (VALUES ` + multiValues(rowCount, reindexKeyParamsPerRow) + `)
		SELECT w.from_id, w.to_id, w.kind, w.file_path, w.line,
			e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo,
			e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source
		FROM wanted AS w
		CROSS JOIN edges AS e
		  ON e.from_key = (SELECT key FROM symbol_ids WHERE text = w.from_id)
		 AND e.to_key = (SELECT key FROM symbol_ids WHERE text = w.to_id)
		 AND e.kind = w.kind
		 AND e.file_key = (SELECT key FROM edge_paths WHERE text = w.file_path)
		 AND e.line = w.line
		 AND e.view_gen = ?`
}
