package store_sqlite

import (
	"context"
	"database/sql"
	"math"

	"github.com/zzet/gortex/internal/graph"
)

var edgeCollisionApplySQL = edgeUpdateMatchApplySQL("UPDATE",
	"confidence", "confidence_label", "origin", "tier", "cross_repo", "meta",
	"resolve_terminal", "resolve_terminal_reason", "semantic_source")

// replaceCollidingEdgesTx applies the last payload for each edge key. The
// ordinary insert has already run, so new batches pay nothing for this path
// and row counts and row IDs are unaffected by replacement.
func replaceCollidingEdgesTx(ctx context.Context, tx *sql.Tx, viewGen int64, edges []*graph.Edge, inserted insertedEdges, variableLimit *int, receipt *sqliteMutationReceiptAccumulator, buffers *jsonbIngestBuffers) (changed, origins int64, err error) {
	if _, err := tx.ExecContext(ctx, edgeUpdateMatchTableSQL); err != nil {
		return 0, 0, err
	}
	// Resolve duplicates across the whole batch before updating. Replaying a
	// batch whose final payloads are already stored must remain a no-op.
	winners := make([]*graph.Edge, 0, len(edges))
	seen := make(map[edgeIdentityKeys]*graph.Edge, len(edges))
	for i := len(edges) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		edge := edges[i]
		if edge == nil || graph.IsProxyID(edge.From) || graph.IsProxyID(edge.To) {
			continue
		}
		// SQLite binds NaN as NULL. INSERT OR IGNORE already rejects that
		// payload because confidence is NOT NULL.
		if math.IsNaN(edge.Confidence) {
			continue
		}
		key, err := inserted.keys.of(edge)
		if err != nil {
			return 0, 0, err
		}
		if winner := seen[key]; winner != nil {
			// Alias affects resolver receipts even though SQLite does not store
			// it. Conflicting aliases on a newly inserted key need a rescan.
			if _, added := inserted.rows[key]; added && winner.Alias != edge.Alias {
				receipt.noteIncomplete("edge_alias_collision")
			}
			continue
		}
		seen[key] = edge
		winners = append(winners, edge)
	}

	limit := batchRowsForVariableLimit(*variableLimit, edgeInsertParams, edgeAttributeUpdateChunkSize)
	for pos := 0; pos < len(winners); {
		start := pos
		var args []any
		var incoming string
		if buffers != nil {
			payload, blobs, next, _, err := nextJSONBEdgePayloadContext(ctx, buffers, viewGen, winners, inserted.keys, pos)
			if err != nil {
				return 0, 0, err
			}
			pos = next
			args = []any{payload, blobs}
			incoming = jsonbEdgeSelectSQL
		} else {
			args = make([]any, 0, limit*edgeInsertParams)
			argBytes := 0
			for pos < len(winners) && pos-start < limit {
				if err := ctx.Err(); err != nil {
					return 0, 0, err
				}
				candidate, err := appendEdgeInsertArgs(args, viewGen, winners[pos], inserted.keys)
				if err != nil {
					return 0, 0, err
				}
				rowBytes := sqliteBoundArgsBytes(candidate[len(args):])
				if pos > start && argBytes+rowBytes > sqliteBatchMaxBoundBytes {
					break
				}
				args = candidate
				argBytes += rowBytes
				pos++
			}
			incoming = "VALUES " + multiValues(pos-start, edgeInsertParams)
		}
		stage := `WITH incoming(` + edgeInsertColumns + `) AS (` + incoming + `)
INSERT INTO temp.edge_update_matches(edge_id, confidence, confidence_label, origin, tier,
	cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source)
SELECT e.id, i.confidence, i.confidence_label, i.origin, i.tier,
	i.cross_repo, i.meta, i.resolve_terminal, i.resolve_terminal_reason, i.semantic_source
FROM incoming AS i
CROSS JOIN edges AS e INDEXED BY edges_by_from_line_kind
ON e.view_gen = i.view_gen AND e.from_key = i.from_key AND e.line = i.line
	AND e.kind = i.kind AND e.to_key = i.to_key AND e.file_key = i.file_key
WHERE e.confidence IS NOT i.confidence OR e.confidence_label IS NOT i.confidence_label
	OR e.origin IS NOT i.origin OR e.tier IS NOT i.tier OR e.cross_repo IS NOT i.cross_repo
	OR e.meta IS NOT i.meta OR e.resolve_terminal IS NOT i.resolve_terminal
	OR e.resolve_terminal_reason IS NOT i.resolve_terminal_reason OR e.semantic_source IS NOT i.semantic_source`
		result, err := tx.ExecContext(ctx, stage, args...)
		if buffers == nil && tooManySQLVariables(err) && pos-start > 1 {
			limit = lowerBatchVariableLimit(variableLimit, edgeInsertParams, pos-start)
			pos = start
			continue
		}
		if err != nil {
			return 0, 0, err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return 0, 0, err
		}
		if rows == 0 {
			continue
		}
		var originChanges int64
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM temp.edge_update_matches AS m
CROSS JOIN edges AS e ON e.id = m.edge_id WHERE e.origin IS NOT m.origin`).Scan(&originChanges); err != nil {
			return 0, 0, err
		}
		if _, err := countEdgeWrite(tx.ExecContext(ctx, edgeCollisionApplySQL)); err != nil {
			return 0, 0, err
		}
		if err := clearTempScratch(tx, edgeUpdateMatchClearSQL); err != nil {
			return 0, 0, err
		}
		changed += rows
		origins += originChanges
	}
	return changed, origins, nil
}
