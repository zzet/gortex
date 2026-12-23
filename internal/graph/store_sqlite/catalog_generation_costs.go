package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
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
		placeholders, args := generationIDArgs(chunk)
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
	rows, counted, err := c.queryGenerationCosts(ctx, pool, "g.generation_id, g.state", "view_generations g", " WHERE g.generation_id IN ("+placeholders+")", args)
	if err != nil {
		return fmt.Errorf("generation payload costs: %w", err)
	}
	defer rows.Close()
	var id, sourceBytes int64
	var state ViewGenerationState
	var nodes, edges sql.NullInt64
	destinations := []any{&id, &state, &sourceBytes, &nodes, &edges}
	if !counted {
		destinations = destinations[:3]
	}
	for rows.Next() {
		if err := rows.Scan(destinations...); err != nil {
			return fmt.Errorf("generation payload costs: %w", err)
		}
		dest[id] = generationPayloadCost(id, state, sourceBytes, counted, nodes, edges)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("generation payload costs: %w", err)
	}
	return nil
}

func generationIDArgs(ids []int64) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(ids)), ","), args
}

// Both the normal reader pool and a bounded multi-page read transaction.
type generationCostQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// queryGenerationCosts appends source bytes and, only when seeded, maintained
// counters to a generation projection. A lost counter table invalidates the
// readiness hint, not the catalog data in the rest of the projection.
func (c *Catalog) queryGenerationCosts(ctx context.Context, pool generationCostQueryer, columns, from, where string, args []any) (*sql.Rows, bool, error) {
	if c.store.RowCountersReady() {
		rows, err := pool.QueryContext(ctx, `SELECT `+columns+`, g.storage_bytes, c.nodes, c.edges
 FROM `+from+`
 LEFT JOIN `+rowCountsTable+` c ON c.view_gen = g.generation_id`+where, args...)
		if !isNoSuchTableErr(err) {
			return rows, true, err
		}
		c.store.rowCountersReady.Store(false)
	}
	rows, err := pool.QueryContext(ctx, `SELECT `+columns+`, g.storage_bytes
 FROM `+from+where, args...)
	return rows, false, err
}

func generationPayloadCost(id int64, state ViewGenerationState, sourceBytes int64, counted bool, nodes, edges sql.NullInt64) GenerationPayloadCost {
	cost := GenerationPayloadCost{
		GenerationID: id,
		State:        state,
		SourceBytes:  sourceBytes,
		Accounting:   PayloadCostUnknown,
	}
	if !counted {
		return cost
	}
	switch {
	case !nodes.Valid && !edges.Valid:
		// No counter row means known zero graph rows; sidecars may remain.
		cost.Accounting = PayloadCostKnown
	case nodes.Valid && edges.Valid && nodes.Int64 >= 0 && edges.Int64 >= 0:
		cost.Accounting = PayloadCostKnown
		cost.Nodes = nodes.Int64
		cost.Edges = edges.Int64
		cost.IndexedBytesEstimate = EstimateIndexedPayloadBytes(nodes.Int64, edges.Int64)
	}
	return cost
}

// BaseCorpusCost is what generation zero holds for one repository, by the
// counts the indexer recorded when it last indexed it. Rows other passes add
// later (resolution, enrichment) are missing from them.
type BaseCorpusCost struct {
	Nodes, Edges         int64
	IndexedBytesEstimate int64
}

// BaseCorpusCosts reads generation zero's per-repository counters: one row per
// indexed repository, never the corpus.
func (c *Catalog) BaseCorpusCosts(ctx context.Context) (map[string]BaseCorpusCost, error) {
	if c == nil || c.store.coreless() {
		return nil, errMaintenanceNoCore
	}
	rows, err := c.store.readPool().QueryContext(ctx,
		`SELECT repo_prefix, node_count, edge_count FROM repo_index_state WHERE view_gen = ?`, baseViewGeneration)
	if err != nil {
		return nil, fmt.Errorf("base corpus costs: %w", err)
	}
	defer rows.Close()
	out := map[string]BaseCorpusCost{}
	for rows.Next() {
		var prefix string
		var cost BaseCorpusCost
		if err := rows.Scan(&prefix, &cost.Nodes, &cost.Edges); err != nil {
			return nil, fmt.Errorf("base corpus costs: %w", err)
		}
		cost.IndexedBytesEstimate = EstimateIndexedPayloadBytes(cost.Nodes, cost.Edges)
		out[prefix] = cost
	}
	return out, rows.Err()
}

// BaseCorpusTotal reads the maintained count of everything in generation zero,
// which has no per-repository split. False means the counters are not seeded.
func (c *Catalog) BaseCorpusTotal(ctx context.Context) (BaseCorpusCost, bool, error) {
	if c == nil || c.store.coreless() {
		return BaseCorpusCost{}, false, errMaintenanceNoCore
	}
	if !c.store.RowCountersReady() {
		return BaseCorpusCost{}, false, nil
	}
	var cost BaseCorpusCost
	err := c.store.readPool().QueryRowContext(ctx,
		`SELECT nodes, edges FROM `+rowCountsTable+` WHERE view_gen = ?`, baseViewGeneration).Scan(&cost.Nodes, &cost.Edges)
	if errors.Is(err, sql.ErrNoRows) {
		return BaseCorpusCost{}, true, nil
	}
	if err != nil {
		return BaseCorpusCost{}, false, fmt.Errorf("base corpus total: %w", err)
	}
	cost.IndexedBytesEstimate = EstimateIndexedPayloadBytes(cost.Nodes, cost.Edges)
	return cost, true, nil
}
