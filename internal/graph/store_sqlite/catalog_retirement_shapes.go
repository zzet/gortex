package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// RetirementCandidateShape is what the deferred retirement sweep orders its
// candidates by: whether a generation is already fenced and part-swept, how
// large its payload was at publication, and whether any generation is still
// built on it (which refuses its retirement as "based" until that child's row
// is gone).
type RetirementCandidateShape struct {
	State        ViewGenerationState
	StorageBytes int64
	HasChildren  bool
	// FinishLastChild ranks a fenced leaf with no counted nodes or edges.
	// Sidecars may remain; this never authorizes skipping a sweep step.
	FinishLastChild bool
}

// retirementShapesBatch bounds one IN list.
const retirementShapesBatch = 500

const generationShapeColumns = `g.generation_id, g.state,
 EXISTS(SELECT 1 FROM view_generations child WHERE child.base_generation_id = g.generation_id)`

// RetirementCandidateShapes reads the shape of each listed generation. A
// generation the catalog no longer holds is absent from the result.
func (c *Catalog) RetirementCandidateShapes(ctx context.Context, ids []int64) (map[int64]RetirementCandidateShape, error) {
	// Counters are installed lazily. Only probe them for fenced children,
	// and check siblings against the whole catalog, not just this batch.
	// Both probes are indexed; the sibling probe passes at most self plus one.
	finish := "0"
	if c.store.RowCountersReady() {
		finish = `CASE WHEN g.state = 'retiring' AND g.base_generation_id IS NOT NULL
 THEN NOT EXISTS(SELECT 1 FROM ` + rowCountsTable + ` WHERE view_gen = g.generation_id AND (nodes > 0 OR edges > 0))
  AND NOT EXISTS(SELECT 1 FROM view_generations sibling
                 WHERE sibling.base_generation_id = g.base_generation_id AND sibling.generation_id <> g.generation_id)
 ELSE 0 END`
	}
	out := make(map[int64]RetirementCandidateShape, len(ids))
	for start := 0; start < len(ids); start += retirementShapesBatch {
		batch := ids[start:min(start+retirementShapesBatch, len(ids))]
		placeholders, args := generationIDArgs(batch)
		rows, err := c.store.db.QueryContext(ctx, `SELECT `+generationShapeColumns+`, g.storage_bytes, `+finish+`
 FROM view_generations g WHERE g.generation_id IN (`+placeholders+`)`, args...)
		if err != nil {
			return out, fmt.Errorf("retirement candidate shapes: %w", err)
		}
		var id int64
		var shape RetirementCandidateShape
		for rows.Next() {
			if err := rows.Scan(&id, &shape.State, &shape.HasChildren, &shape.StorageBytes, &shape.FinishLastChild); err != nil {
				_ = rows.Close()
				return out, fmt.Errorf("retirement candidate shapes: %w", err)
			}
			shape.FinishLastChild = shape.FinishLastChild && !shape.HasChildren
			out[id] = shape
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return out, fmt.Errorf("retirement candidate shapes: %w", err)
		}
	}
	return out, nil
}

// RetainedLayerShape is the eviction projection for a surviving generation.
// Only State and HasChildren are populated for unpriced lookups.
type RetainedLayerShape struct {
	State              ViewGenerationState
	HasChildren        bool
	OwnerKind          string
	GenerationKind     string
	CheckoutID         string
	LayerID            string
	BaseGenerationID   int64
	BaseGenerationKind string
	// HasCommitRoute includes durable pins with no live coordinator.
	HasCommitRoute bool
	Cost           GenerationPayloadCost
}

// RetainedLayerSnapshot binds slot hints and physical layer data to the same
// SQLite snapshot, including routes that moved since the coordinator snapshot.
type RetainedLayerSnapshot struct {
	Routes map[string]RetainedLayerRoute
	Layers map[int64]RetainedLayerShape
}

// RetainedLayerRoute contains only the two slots used by retention.
type RetainedLayerRoute struct {
	CommitGenerationID, DirtyGenerationID int64
}

// RetainedLayerSnapshot resolves both the requested generations and the
// current slots of every checkout. Only multi-statement reads need an
// explicit transaction. Don't hold it across eviction planning or writes.
func (c *Catalog) RetainedLayerSnapshot(ctx context.Context, checkouts []string, ids []int64, price bool) (RetainedLayerSnapshot, error) {
	var snapshot RetainedLayerSnapshot
	if c == nil || c.store.coreless() {
		return snapshot, errMaintenanceNoCore
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pool := c.store.readPool()
	var reader generationCostQueryer = pool
	var tx *sql.Tx
	// Each checkout can contribute two generation IDs not present in ids.
	if 2*len(checkouts)+len(ids) > retirementShapesBatch {
		var err error
		tx, err = pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return snapshot, err
		}
		defer func() { _ = tx.Rollback() }()
		reader = tx
	}
	snapshot.Routes = make(map[string]RetainedLayerRoute, len(checkouts))
	snapshot.Layers = make(map[int64]RetainedLayerShape, len(ids))
	for len(checkouts) > 0 || len(ids) > 0 {
		nc := min(len(checkouts), retirementShapesBatch/2)
		ng := min(len(ids), retirementShapesBatch-2*nc)
		if err := c.readRetainedLayerBatch(ctx, reader, checkouts[:nc], ids[:ng], price, snapshot); err != nil {
			return RetainedLayerSnapshot{}, fmt.Errorf("retained layer snapshot: %w", err)
		}
		checkouts, ids = checkouts[nc:], ids[ng:]
	}
	if tx != nil {
		if err := tx.Commit(); err != nil {
			return RetainedLayerSnapshot{}, fmt.Errorf("retained layer snapshot: %w", err)
		}
	}
	return snapshot, nil
}

func (c *Catalog) readRetainedLayerBatch(ctx context.Context, reader generationCostQueryer, checkouts []string, ids []int64, price bool, out RetainedLayerSnapshot) error {
	// Pack the two key lists side by side, padding the shorter one with
	// NULL. A row is a union of keys, not a claim that the checkout owns id.
	var keys strings.Builder
	args := make([]any, 0, len(checkouts)+len(ids))
	for i := range max(len(checkouts), len(ids)) {
		if i != 0 {
			keys.WriteByte(',')
		}
		switch {
		case i >= len(checkouts):
			keys.WriteString("(NULL,?)")
			args = append(args, ids[i])
		case i >= len(ids):
			keys.WriteString("(?,NULL)")
			args = append(args, checkouts[i])
		default:
			keys.WriteString("(?,?)")
			args = append(args, checkouts[i], ids[i])
		}
	}
	// Drive indexed route and generation lookups from the bounded keyset.
	// A missing hint cannot hide a valid slot, or vice versa.
	const columns = `IFNULL(r.checkout_id,''), IFNULL(r.commit_generation_id,0), IFNULL(r.dirty_generation_id,0), ` + generationShapeColumns
	from := `(VALUES ` + keys.String() + `) k
 LEFT JOIN checkout_routes r ON r.checkout_id=k.column1
 CROSS JOIN view_generations g`
	const where = ` WHERE g.generation_id IN (k.column2,r.commit_generation_id,r.dirty_generation_id)`
	const pricedColumns = columns + `, g.owner_kind, g.generation_kind,
 IFNULL(g.checkout_id, ''), IFNULL(g.layer_id, ''), IFNULL(g.base_generation_id, 0), IFNULL(base.generation_kind, ''),
 EXISTS(SELECT 1 FROM checkout_routes pin WHERE pin.commit_generation_id = g.generation_id)`
	const parentJoin = ` LEFT JOIN view_generations base ON base.generation_id = g.base_generation_id`
	var rows *sql.Rows
	var err error
	var checkoutID string
	var route RetainedLayerRoute
	var id, sourceBytes int64
	var shape RetainedLayerShape
	var nodes, edges sql.NullInt64
	var counted bool
	dest := []any{&checkoutID, &route.CommitGenerationID, &route.DirtyGenerationID, &id, &shape.State, &shape.HasChildren,
		&shape.OwnerKind, &shape.GenerationKind, &shape.CheckoutID, &shape.LayerID, &shape.BaseGenerationID, &shape.BaseGenerationKind, &shape.HasCommitRoute, &sourceBytes, &nodes, &edges}
	if price {
		rows, counted, err = c.queryGenerationCosts(ctx, reader, pricedColumns, from+parentJoin, where, args)
		if !counted {
			dest = dest[:len(dest)-2]
		}
	} else {
		rows, err = reader.QueryContext(ctx, "SELECT "+columns+" FROM "+from+where, args...)
		dest = dest[:6]
	}
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		if checkoutID != "" {
			out.Routes[checkoutID] = route
		}
		if price {
			shape.Cost = generationPayloadCost(id, shape.State, sourceBytes, counted, nodes, edges)
		}
		out.Layers[id] = shape
	}
	return rows.Err()
}

// FamilyCommitRoutes returns only durable commit pins. The family prefix of
// the checkout identity index bounds the scan; each route is a primary-key
// lookup, including parked and dormant checkouts with no live coordinator.
func (c *Catalog) FamilyCommitRoutes(ctx context.Context, familyID string) (map[string]int64, error) {
	rows, err := c.store.readPool().QueryContext(ctx, `SELECT r.checkout_id, r.commit_generation_id
 FROM checkouts AS c JOIN checkout_routes AS r ON r.checkout_id=c.checkout_id
 WHERE c.family_id=? AND r.commit_generation_id > 0`, familyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result map[string]int64
	var checkoutID string
	var commit int64
	for rows.Next() {
		if err := rows.Scan(&checkoutID, &commit); err != nil {
			return nil, err
		}
		if result == nil {
			result = make(map[string]int64)
		}
		result[checkoutID] = commit
	}
	return result, rows.Err()
}
