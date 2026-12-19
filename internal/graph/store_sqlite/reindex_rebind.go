package store_sqlite

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
)

// Test-only switches. Production never sets them. The stored-output tests run
// the same corpus with and without the new paths, and the refresh benchmark's
// generic arm uses reindexRefreshUpdateOff.
var (
	// reindexMixedChunkSplitOff restores the whole-chunk choice: a chunk that
	// is not one uniform conversion runs entirely through the simulator.
	reindexMixedChunkSplitOff atomic.Bool
	// reindexRefreshUpdateOff keeps the split for conversions but sends every
	// identity refresh through the simulator.
	reindexRefreshUpdateOff atomic.Bool
)

// A mixed chunk is split per mutation. A mutation whose old and new identities
// differ and occur nowhere else in the chunk (as anyone's old or new key) is
// isolated: free-first and first-mover-wins act only on shared identities, so
// the simulator's answer for the remaining mutations equals its answer for the
// whole chunk restricted to their keys, and an isolated row may be written on
// its own. Isolated namespace conversions reuse the conversion UPDATE, isolated
// identity refreshes take the rebind UPDATE below, and everything else (same-key
// payload refreshes, chains, swaps, converging rows, duplicates, plain To/Kind
// rebinds) stays in the simulator.
//
// Statement order inside the chunk's transaction: conversion UPDATEs, rebind
// UPDATEs by changed-column shape, the simulator's read, then every DELETE,
// then every INSERT. The isolated identities are disjoint from the simulator's,
// so this order cannot change an outcome.
type sqliteReindexSplitPlan struct {
	conversions []sqliteReindexMutation
	// rebinds groups isolated identity refreshes by the key columns they
	// change (the sqliteRebind* bits), in input order within a group.
	rebinds map[uint8][]sqliteReindexMutation
	generic []sqliteReindexMutation
	// structuralGeneric is set when a mutation stays in the simulator for any
	// reason other than receipt accounting.
	structuralGeneric bool
	// receiptFallback is set when an isolated row stays in the simulator only
	// because an active receipt needs exact insert accounting.
	receiptFallback bool
}

func (p sqliteReindexSplitPlan) updateRows() int {
	n := len(p.conversions)
	for _, rows := range p.rebinds {
		n += len(rows)
	}
	return n
}

// planSQLiteReindexSplit classifies a chunk's mutations. It reports false when
// no mutation can be written in place; the caller then runs the chunk through
// the simulator exactly as before.
//
// Receipts record only newly inserted unresolved edges, and UPDATE OR IGNORE
// reports an aggregate count, not which rows landed. While a receipt is active,
// an isolated row whose new target is unresolved therefore stays in the
// simulator (the existing rule for reverse conversions, applied per row), so
// every row written in place has a resolved target or runs with no receipt.
//
// A row the JSON transport cannot carry byte-exact (invalid UTF-8, an embedded
// NUL in a rebind, a non-finite confidence) also stays in the simulator, which
// binds raw values and keeps today's result, including its error on a
// confidence SQLite cannot store.
func planSQLiteReindexSplit(mutations []sqliteReindexMutation, receiptActive bool) (sqliteReindexSplitPlan, bool) {
	if len(mutations) == 0 || reindexMixedChunkSplitOff.Load() {
		return sqliteReindexSplitPlan{}, false
	}
	rebindOn := !reindexRefreshUpdateOff.Load()

	hashes := make([]uint64, 2*len(mutations))
	counts := make(map[uint64]int32, 2*len(mutations))
	for i, mutation := range mutations {
		oldHash, newHash := mutation.oldKey.identityHash(), mutation.newRow.key.identityHash()
		hashes[2*i], hashes[2*i+1] = oldHash, newHash
		counts[oldHash]++
		counts[newHash]++
	}

	var plan sqliteReindexSplitPlan
	toGeneric := func(mutation sqliteReindexMutation, forReceipt bool) {
		plan.generic = append(plan.generic, mutation)
		if forReceipt {
			plan.receiptFallback = true
		} else {
			plan.structuralGeneric = true
		}
	}
	for i, mutation := range mutations {
		// A same-key mutation counts its identity twice, so it is never
		// isolated; neither is a pair whose hashes collide.
		isolated := mutation.oldKey != mutation.newRow.key &&
			counts[hashes[2*i]] == 1 && counts[hashes[2*i+1]] == 1
		switch {
		case !isolated:
			toGeneric(mutation, false)
		case mutation.resolvedConversion:
			if !jsonSafeResolvedConversion(mutation) {
				toGeneric(mutation, false)
			} else if receiptActive && graph.IsUnresolvedTarget(mutation.newRow.key.toID) {
				toGeneric(mutation, true)
			} else {
				plan.conversions = append(plan.conversions, mutation)
			}
		case mutation.refreshIdentity && rebindOn:
			if !jsonSafeRefreshRebind(mutation) {
				toGeneric(mutation, false)
			} else if receiptActive && graph.IsUnresolvedTarget(mutation.newRow.key.toID) {
				toGeneric(mutation, true)
			} else {
				d := sqliteRebindChangedColumns(mutation.oldKey, mutation.newRow.key)
				if plan.rebinds == nil {
					plan.rebinds = make(map[uint8][]sqliteReindexMutation)
				}
				plan.rebinds[d] = append(plan.rebinds[d], mutation)
			}
		default:
			toGeneric(mutation, false)
		}
	}
	if plan.updateRows() == 0 {
		return sqliteReindexSplitPlan{}, false
	}
	return plan, true
}

// applySQLiteReindexSplitTx writes one split chunk in the caller's transaction.
// A short UPDATE count replays its whole sub-chunk as DELETE old + INSERT OR
// IGNORE new, the conversion repair; for an isolated row that equals the
// simulator in all four stored/missing combinations of its two identities, and
// rows the UPDATE already moved are no-ops on replay.
func (s *Store) applySQLiteReindexSplitTx(tx *sql.Tx, plan sqliteReindexSplitPlan, variableLimit *int, receipt *sqliteReindexReceipt) (stats sqliteReindexSetStats, err error) {
	stats.fastPath = 1
	var (
		repairDeletes []sqliteReindexKey
		repairInserts []sqliteReindexRow
	)

	if len(plan.conversions) > 0 {
		// Isolated keys are unique in the chunk, so every conversion is a
		// one-to-one candidate for its kind arm.
		conversionPlan := sqliteResolvedConversionPlan{
			oldCounts: make(map[sqliteReindexKey]int, len(plan.conversions)),
			newCounts: make(map[sqliteReindexKey]int, len(plan.conversions)),
		}
		for _, mutation := range plan.conversions {
			conversionPlan.oldCounts[mutation.oldKey]++
			conversionPlan.newCounts[mutation.newRow.key]++
		}
		for _, updateKind := range []bool{false, true} {
			updated, statements, deletes, inserts, updateErr :=
				updateSQLiteResolvedConversionsTxLimited(tx, s.viewGen, plan.conversions, conversionPlan, updateKind)
			if updateErr != nil {
				return stats, updateErr
			}
			stats.updatedRows += updated
			stats.updateStatements += statements
			repairDeletes = append(repairDeletes, deletes...)
			repairInserts = append(repairInserts, inserts...)
		}
	}

	for d := uint8(1); d < sqliteRebindAllColumns+1; d++ {
		rows := plan.rebinds[d]
		if len(rows) == 0 {
			continue
		}
		updated, statements, deletes, inserts, updateErr := updateSQLiteRefreshRebindsTx(tx, s.viewGen, rows, d)
		if updateErr != nil {
			return stats, updateErr
		}
		stats.updatedRows += updated
		stats.refreshUpdatedRows += updated
		stats.updateStatements += statements
		repairDeletes = append(repairDeletes, deletes...)
		repairInserts = append(repairInserts, inserts...)
	}

	var (
		deletes []sqliteReindexKey
		inserts []sqliteReindexRow
	)
	if len(plan.generic) > 0 {
		if plan.structuralGeneric {
			stats.genericFallback = 1
		}
		keys := sqliteReindexKeys(plan.generic)
		initial, selectStatements, selectErr := sqliteReindexRowsTxLimited(tx, s.viewGen, keys, variableLimit)
		if selectErr != nil {
			return stats, selectErr
		}
		stats.selectStatements = selectStatements
		deletes, inserts = simulateSQLiteReindexSet(initial, keys, plan.generic)
	}
	if plan.receiptFallback {
		stats.receiptFallback = 1
	}

	deletes = append(deletes, repairDeletes...)
	stats.deletedRows, stats.deleteStatements, err = deleteSQLiteReindexRowsTxLimited(tx, s.viewGen, deletes, variableLimit)
	if err != nil {
		return stats, err
	}
	// The simulator's rows must all land; a repaired row may meet a
	// stationary destination and be ignored, so the two run separately.
	stats.insertedRows, stats.insertStatements, err = insertSQLiteReindexRowsTxLimited(tx, s.viewGen, inserts, variableLimit)
	if err != nil {
		return stats, err
	}
	if stats.insertedRows != len(inserts) {
		return stats, fmt.Errorf(
			"store_sqlite: set reindex inserted %d of %d simulated rows",
			stats.insertedRows, len(inserts),
		)
	}
	repaired, repairStatements, err := insertSQLiteReindexRowsTxLimited(tx, s.viewGen, repairInserts, variableLimit)
	stats.insertedRows += repaired
	stats.insertStatements += repairStatements
	if err != nil {
		return stats, err
	}
	// Only the simulator's inserts can create resolver work: every row on the
	// in-place path has a resolved target whenever a receipt is active.
	for _, row := range inserts {
		receipt.recordInserted(row.receiptEdge, true)
	}
	return stats, nil
}

// Key columns an identity refresh can change, as a bitmask.
const (
	sqliteRebindFromID uint8 = 1 << iota
	sqliteRebindToID
	sqliteRebindKind
	sqliteRebindFilePath
	sqliteRebindLine

	sqliteRebindAllColumns = sqliteRebindFromID | sqliteRebindToID | sqliteRebindKind | sqliteRebindFilePath | sqliteRebindLine
)

var sqliteRebindKeyColumns = [...]struct {
	bit  uint8
	name string
}{
	{sqliteRebindFromID, "from_id"},
	{sqliteRebindToID, "to_id"},
	{sqliteRebindKind, "kind"},
	{sqliteRebindFilePath, "file_path"},
	{sqliteRebindLine, "line"},
}

var sqliteRebindPayloadColumns = []string{
	"confidence", "confidence_label", "origin", "tier", "cross_repo",
	"meta", "resolve_terminal", "resolve_terminal_reason", "semantic_source",
}

func sqliteRebindChangedColumns(old, updated sqliteReindexKey) uint8 {
	var d uint8
	if old.fromID != updated.fromID {
		d |= sqliteRebindFromID
	}
	if old.toID != updated.toID {
		d |= sqliteRebindToID
	}
	if old.kind != updated.kind {
		d |= sqliteRebindKind
	}
	if old.filePath != updated.filePath {
		d |= sqliteRebindFilePath
	}
	if old.line != updated.line {
		d |= sqliteRebindLine
	}
	return d
}

// sqliteRebindChangedKeyColumns names the key columns in d, in table order.
func sqliteRebindChangedKeyColumns(d uint8) []string {
	columns := make([]string, 0, len(sqliteRebindKeyColumns))
	for _, column := range sqliteRebindKeyColumns {
		if d&column.bit != 0 {
			columns = append(columns, column.name)
		}
	}
	return columns
}

// sqliteRefreshRebindSetColumns is the SET list of a rebind UPDATE: only the
// key columns d changes, then the payload. SQLite maintains every index that
// contains a SET column, so naming an unchanged key column would rewrite index
// entries the move does not need; a line shift touches the identity index and
// the from/line indexes, not every edge index.
func sqliteRefreshRebindSetColumns(d uint8) []string {
	return append(sqliteRebindChangedKeyColumns(d), sqliteRebindPayloadColumns...)
}

// The rebind staging table follows edge_update_matches (edge_update_matches.go)
// with room for every key column a refresh can move. Rows never outlive their
// chunk: the apply is followed, in the same transaction, by a clear that also
// returns the table's pages.
const edgeRebindMatchTableSQL = `CREATE TEMP TABLE IF NOT EXISTS edge_rebind_matches (
	edge_id INTEGER PRIMARY KEY,
	from_id,
	to_id,
	kind,
	file_path,
	line,
	confidence,
	confidence_label,
	origin,
	tier,
	cross_repo,
	meta,
	resolve_terminal,
	resolve_terminal_reason,
	semantic_source
)`

const edgeRebindMatchClearSQL = `DELETE FROM temp.edge_rebind_matches`

// refreshRebindPatchCTE decodes one json_each payload (refreshRebindJSONRow):
// the old identity, the new identity, then the payload. meta rides hex-encoded
// and unhex() restores the exact bytes.
const refreshRebindPatchCTE = `WITH patch AS (SELECT
		value ->> 0 AS old_from_id,
		value ->> 1 AS old_to_id,
		value ->> 2 AS old_kind,
		value ->> 3 AS old_file_path,
		value ->> 4 AS old_line,
		value ->> 5 AS from_id,
		value ->> 6 AS to_id,
		value ->> 7 AS kind,
		value ->> 8 AS file_path,
		value ->> 9 AS line,
		CAST(value ->> 10 AS REAL) AS confidence,
		value ->> 11 AS confidence_label,
		value ->> 12 AS origin,
		value ->> 13 AS tier,
		value ->> 14 AS cross_repo,
		unhex(value ->> 15) AS meta,
		value ->> 16 AS resolve_terminal,
		value ->> 17 AS resolve_terminal_reason,
		value ->> 18 AS semantic_source
	FROM json_each(?))`

// sqliteRefreshRebindStageSQL stages one rebind shape. As in the conversion
// staging statement, the patch drives with CROSS JOIN and each row probes the
// full identity index once, so stale planner statistics cannot turn the join
// into a scan of the generation. It binds (payload, generation).
func sqliteRefreshRebindStageSQL(d uint8) string {
	columns := sqliteRefreshRebindSetColumns(d)
	return refreshRebindPatchCTE + `
	INSERT INTO temp.edge_rebind_matches(edge_id, ` + strings.Join(columns, ", ") + `)
	SELECT e.id, p.` + strings.Join(columns, ", p.") + `
	FROM patch AS p
	CROSS JOIN edges AS e INDEXED BY sqlite_autoindex_edges_1
	  ON e.from_id = p.old_from_id
	 AND e.to_id = p.old_to_id
	 AND e.kind = p.old_kind
	 AND e.file_path = p.old_file_path
	 AND e.line = p.old_line
	 AND e.view_gen = ?`
}

// sqliteRefreshRebindApplySQL moves the staged edges in place, keeping their
// rowids. A move onto an identity that already exists is ignored and repaired
// by the caller.
func sqliteRefreshRebindApplySQL(d uint8) string {
	columns := sqliteRefreshRebindSetColumns(d)
	return `UPDATE OR IGNORE edges
SET (` + strings.Join(columns, ", ") + `) = (
	SELECT m.` + strings.Join(columns, ", m.") + `
	FROM temp.edge_rebind_matches AS m
	WHERE m.edge_id = edges.id
)
WHERE id IN (SELECT edge_id FROM temp.edge_rebind_matches)`
}

// applyEdgeRebindMatches stages one chunk, runs the apply, then clears the
// staging table. The result is the apply's.
func applyEdgeRebindMatches(tx *sql.Tx, stage string, stageArgs []any, apply string) (sql.Result, error) {
	if _, err := tx.Exec(edgeRebindMatchTableSQL); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(stage, stageArgs...); err != nil {
		return nil, err
	}
	result, err := tx.Exec(apply)
	if err != nil {
		return nil, err
	}
	if err := clearTempScratch(tx, edgeRebindMatchClearSQL); err != nil {
		return nil, err
	}
	return result, nil
}

// updateSQLiteRefreshRebindsTx moves isolated identity refreshes that share one
// changed-column shape d. Every row is JSON-safe and unique in its chunk.
func updateSQLiteRefreshRebindsTx(
	tx *sql.Tx,
	viewGen int64,
	rows []sqliteReindexMutation,
	d uint8,
) (
	updatedRows int,
	statements int,
	repairDeletes []sqliteReindexKey,
	repairInserts []sqliteReindexRow,
	err error,
) {
	if len(rows) == 0 {
		return 0, 0, nil, nil, nil
	}
	stage := sqliteRefreshRebindStageSQL(d)
	apply := sqliteRefreshRebindApplySQL(d)
	for start := 0; start < len(rows); {
		payload, rowCount, encodeErr := encodeRefreshRebindRows(rows[start:])
		if encodeErr != nil {
			return updatedRows, statements, repairDeletes, repairInserts, encodeErr
		}
		result, execErr := countEdgeWrite(applyEdgeRebindMatches(tx, stage, []any{payload, viewGen}, apply))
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
				"store_sqlite: refresh rebind update affected %d of %d rows",
				affected, rowCount,
			)
		}
		updatedRows += affected
		if affected != rowCount {
			// A missing source or a stationary destination: replay the whole
			// bounded sub-chunk, as the conversion path does.
			for _, mutation := range rows[start : start+rowCount] {
				repairDeletes = append(repairDeletes, mutation.oldKey)
				repairInserts = append(repairInserts, mutation.newRow)
			}
		}
		start += rowCount
	}
	return updatedRows, statements, repairDeletes, repairInserts, nil
}

// jsonSafeRefreshRebind reports whether json.Marshal carries every value of a
// rebind byte-exact: strings must be valid UTF-8 without NUL bytes (the old
// identity is matched and the new one is written from JSON text) and the
// confidence must be finite. meta is exempt; it rides hex-encoded.
func jsonSafeRefreshRebind(mutation sqliteReindexMutation) bool {
	row := mutation.newRow
	if math.IsNaN(row.confidence) || math.IsInf(row.confidence, 0) {
		return false
	}
	for _, s := range []string{
		mutation.oldKey.fromID, mutation.oldKey.toID, mutation.oldKey.kind, mutation.oldKey.filePath,
		row.key.fromID, row.key.toID, row.key.kind, row.key.filePath,
		row.confidenceLabel, row.origin, row.tier,
		row.resolveTerminalReason.String, row.semanticSource.String,
	} {
		if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
			return false
		}
	}
	return true
}

// encodeRefreshRebindRows marshals a bounded prefix of rows as one json_each
// relation, with the same row cap and soft byte budget as the conversion
// transport; the first row is always taken, so every call makes progress.
func encodeRefreshRebindRows(rows []sqliteReindexMutation) (string, int, error) {
	out := make([]any, 0, minInt(len(rows), reindexRowMaxChunkSize))
	estimated := 0
	for _, mutation := range rows {
		if len(out) >= reindexRowMaxChunkSize {
			break
		}
		size := refreshRebindRowEstimate(mutation)
		if len(out) > 0 && estimated+size > sqliteBatchMaxBoundBytes {
			break
		}
		out = append(out, refreshRebindJSONRow(mutation))
		estimated += size
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", 0, err
	}
	return string(encoded), len(out), nil
}

func refreshRebindRowEstimate(mutation sqliteReindexMutation) int {
	row := mutation.newRow
	return len(mutation.oldKey.fromID) + len(mutation.oldKey.toID) +
		len(mutation.oldKey.kind) + len(mutation.oldKey.filePath) +
		len(row.key.fromID) + len(row.key.toID) + len(row.key.kind) + len(row.key.filePath) +
		len(row.confidenceLabel) + len(row.origin) + len(row.tier) + 2*len(row.meta) +
		len(row.resolveTerminalReason.String) + len(row.semanticSource.String) + 96
}

// refreshRebindJSONRow lays one rebind out in refreshRebindPatchCTE order.
func refreshRebindJSONRow(mutation sqliteReindexMutation) []any {
	row := mutation.newRow
	out := make([]any, 0, 19)
	out = append(out,
		mutation.oldKey.fromID, mutation.oldKey.toID, mutation.oldKey.kind,
		mutation.oldKey.filePath, mutation.oldKey.line,
		row.key.fromID, row.key.toID, row.key.kind, row.key.filePath, row.key.line,
	)
	// The payload tail is the conversion row's tail, in the same order.
	conversion := resolvedConversionJSONRow(mutation, false)
	return append(out, conversion[6:]...)
}
