package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strings"
)

// Relative per-row indexed payload cost weights for generation cost accounting.
//
// Each weight approximates the SQLite B-tree table and secondary-index payload
// weight carried by one row in `nodes` (WITHOUT ROWID table plus secondary
// indexes and symbol FTS entries) or `edges` (table plus secondary indexes).
//
// Important boundaries:
//   - Generations share B-tree pages across generations.
//   - Auxiliary tables (`files`, `generation_file_masks`, symbol FTS, contract
//     state, `ref_facts`, `vectors`) add separate overhead not tracked by
//     `generation_row_counts`.
//   - Internal page slack and fragmentation vary with write and sweep churn.
//
// Therefore these weights produce a comparable relative indexed-payload
// estimate, NOT exact per-generation SQLite allocation and NOT disk space
// immediately reclaimable today.
const (
	// IndexedNodeCostBytes is the approximate relative SQLite indexed payload
	// weight of one row in `nodes` (table plus secondary indexes).
	// On the representative 3-generation calibration fixture (1,800 nodes,
	// 3,600 edges; TestGenerationPayloadCostWeightCalibration), live SQLite
	// page allocation measured ~2,549 B/node (constant ratio ~0.80x).
	IndexedNodeCostBytes int64 = 2048
	// IndexedEdgeCostBytes is the approximate relative SQLite indexed payload
	// weight of one row in `edges` (table plus secondary indexes).
	// On the representative 3-generation calibration fixture (1,800 nodes,
	// 3,600 edges; TestGenerationPayloadCostWeightCalibration), live SQLite
	// page allocation measured ~515 B/edge (constant ratio ~1.99x). Together
	// with IndexedNodeCostBytes, 1.29M nodes + 3.81M edges yields ~6.5 GB,
	// matching the ~6.9 GB order of magnitude observed on production stores.
	IndexedEdgeCostBytes int64 = 1024
)

// generationCostBatchSize bounds one SQL IN list for GenerationPayloadCosts.
const generationCostBatchSize = 500

// PayloadCostState describes whether maintained node/edge row-counter
// accounting was available for a generation or batch.
type PayloadCostState string

const (
	// PayloadCostKnown means maintained row counts were available for every
	// surviving generation in scope.
	PayloadCostKnown PayloadCostState = "known"
	// PayloadCostPartial means a batch mixed generations with known and
	// unknown row-counter accounting.
	PayloadCostPartial PayloadCostState = "partial"
	// PayloadCostUnknown means maintained row-counter accounting was
	// unavailable (for example, counters not yet seeded or a negative drifted
	// counter row); zero is never fabricated for unknown accounting.
	PayloadCostUnknown PayloadCostState = "unknown"
)

// GenerationPayloadCost is one catalog generation's source size alongside its
// maintained graph row counts and relative indexed-payload estimate.
type GenerationPayloadCost struct {
	GenerationID int64
	State        ViewGenerationState
	// SourceBytes is `view_generations.storage_bytes` recorded at publication
	// from `files.size`, distinct from IndexedBytesEstimate (0 for builds that
	// never published).
	SourceBytes int64
	// Nodes is the maintained row count in `generation_row_counts` (0 when
	// Accounting == PayloadCostUnknown).
	Nodes int64
	// Edges is the maintained row count in `generation_row_counts` (0 when
	// Accounting == PayloadCostUnknown).
	Edges int64
	// IndexedBytesEstimate is the relative SQLite indexed-payload estimate
	// derived from Nodes and Edges (0 when Accounting == PayloadCostUnknown).
	// It is not exact per-generation disk allocation or bytes reclaimable today.
	IndexedBytesEstimate int64
	// Accounting is PayloadCostKnown or PayloadCostUnknown for this row.
	Accounting PayloadCostState
}

// GenerationPayloadCostBatch is the result of Catalog.GenerationPayloadCosts.
type GenerationPayloadCostBatch struct {
	// Costs holds surviving catalog rows keyed by physical generation ID.
	Costs map[int64]GenerationPayloadCost
	// Missing is the count of unique requested positive IDs absent from
	// `view_generations`.
	Missing int
	// Known is the count of surviving rows with PayloadCostKnown accounting.
	Known int
	// Unknown is the count of surviving rows with PayloadCostUnknown accounting.
	Unknown int
	// Accounting summarizes the batch: known when Unknown == 0, unknown when
	// Known == 0 && Unknown > 0, and partial when both are non-zero.
	Accounting PayloadCostState
}

// EstimateIndexedPayloadBytes estimates relative SQLite B-tree table and
// secondary-index payload weight from maintained node and edge counts.
//
// Negative inputs are clamped independently to 0 and arithmetic saturates at
// math.MaxInt64. Because generations share B-tree pages, auxiliary tables add
// separate overhead, and page fragmentation varies with churn, the result is a
// comparable relative indexed-payload estimate rather than exact per-generation
// disk allocation or bytes immediately reclaimable today.
func EstimateIndexedPayloadBytes(nodes, edges int64) int64 {
	if nodes < 0 {
		nodes = 0
	}
	if edges < 0 {
		edges = 0
	}
	return saturatingAddInt64(
		saturatingMulInt64(nodes, IndexedNodeCostBytes),
		saturatingMulInt64(edges, IndexedEdgeCostBytes),
	)
}

func saturatingMulInt64(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

func saturatingAddInt64(a, b int64) int64 {
	if a <= 0 {
		if b <= 0 {
			return 0
		}
		return b
	}
	if b <= 0 {
		return a
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// GenerationPayloadCosts reads catalog source bytes and maintained
// `generation_row_counts` for the requested physical generation IDs in bounded
// indexed PK chunks on readPool(). It never scans `nodes`, `edges`, or
// `dbstat`, and never holds a cross-chunk read transaction.
func (c *Catalog) GenerationPayloadCosts(ctx context.Context, ids []int64) (GenerationPayloadCostBatch, error) {
	if c == nil || c.store.coreless() {
		return GenerationPayloadCostBatch{}, errMaintenanceNoCore
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, id := range ids {
		if id <= 0 {
			return GenerationPayloadCostBatch{}, fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, id)
		}
	}
	if len(ids) == 0 {
		return GenerationPayloadCostBatch{
			Costs:      map[int64]GenerationPayloadCost{},
			Accounting: PayloadCostKnown,
		}, nil
	}

	uniqueIDs := make([]int64, len(ids))
	copy(uniqueIDs, ids)
	slices.Sort(uniqueIDs)
	uniqueIDs = slices.Compact(uniqueIDs)

	out := GenerationPayloadCostBatch{
		Costs: make(map[int64]GenerationPayloadCost, len(uniqueIDs)),
	}
	pool := c.store.readPool()
	for start := 0; start < len(uniqueIDs); start += generationCostBatchSize {
		if err := ctx.Err(); err != nil {
			return GenerationPayloadCostBatch{}, err
		}
		chunk := uniqueIDs[start:min(start+generationCostBatchSize, len(uniqueIDs))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		if err := c.scanGenerationCostChunk(ctx, pool, placeholders, args, out.Costs); err != nil {
			return GenerationPayloadCostBatch{}, err
		}
	}

	out.Missing = len(uniqueIDs) - len(out.Costs)
	for _, cost := range out.Costs {
		if cost.Accounting == PayloadCostKnown {
			out.Known++
		} else {
			out.Unknown++
		}
	}
	switch {
	case out.Unknown == 0:
		out.Accounting = PayloadCostKnown
	case out.Known == 0:
		out.Accounting = PayloadCostUnknown
	default:
		out.Accounting = PayloadCostPartial
	}
	return out, nil
}

func (c *Catalog) scanGenerationCostChunk(
	ctx context.Context,
	pool *sql.DB,
	placeholders string,
	args []any,
	dest map[int64]GenerationPayloadCost,
) error {
	if c.store.RowCountersReady() {
		query := `SELECT g.generation_id, g.state, g.storage_bytes, c.nodes, c.edges
 FROM view_generations g
 LEFT JOIN ` + rowCountsTable + ` c ON c.view_gen = g.generation_id
 WHERE g.generation_id IN (` + placeholders + `)`
		rows, err := pool.QueryContext(ctx, query, args...)
		if err == nil {
			for rows.Next() {
				var (
					id           int64
					state        ViewGenerationState
					storageBytes int64
					nodes, edges sql.NullInt64
				)
				if err := rows.Scan(&id, &state, &storageBytes, &nodes, &edges); err != nil {
					_ = rows.Close()
					return fmt.Errorf("generation payload costs: %w", err)
				}
				cost := GenerationPayloadCost{
					GenerationID: id,
					State:        state,
					SourceBytes:  storageBytes,
				}
				switch {
				case !nodes.Valid && !edges.Valid:
					// Known zero maintained graph rows; sidecars may still exist.
					cost.Accounting = PayloadCostKnown
				case nodes.Valid && edges.Valid && nodes.Int64 >= 0 && edges.Int64 >= 0:
					cost.Accounting = PayloadCostKnown
					cost.Nodes = nodes.Int64
					cost.Edges = edges.Int64
					cost.IndexedBytesEstimate = EstimateIndexedPayloadBytes(nodes.Int64, edges.Int64)
				default:
					cost.Accounting = PayloadCostUnknown
				}
				dest[id] = cost
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return fmt.Errorf("generation payload costs: %w", err)
			}
			return nil
		}
		if !isNoSuchTableErr(err) {
			return fmt.Errorf("generation payload costs: %w", err)
		}
		c.store.rowCountersReady.Store(false)
	}

	query := `SELECT g.generation_id, g.state, g.storage_bytes
 FROM view_generations g
 WHERE g.generation_id IN (` + placeholders + `)`
	rows, err := pool.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("generation payload costs: %w", err)
	}
	for rows.Next() {
		var (
			id           int64
			state        ViewGenerationState
			storageBytes int64
		)
		if err := rows.Scan(&id, &state, &storageBytes); err != nil {
			_ = rows.Close()
			return fmt.Errorf("generation payload costs: %w", err)
		}
		dest[id] = GenerationPayloadCost{
			GenerationID: id,
			State:        state,
			SourceBytes:  storageBytes,
			Accounting:   PayloadCostUnknown,
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return fmt.Errorf("generation payload costs: %w", err)
	}
	return nil
}
