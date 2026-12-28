package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
)

// checkoutUseSchemaSQL is the durable record of when a checkout was last used.
//
// It is a side table rather than columns on checkouts: the lifecycle writes it
// on its own cadence (at most one row per checkout per minute, batched), and a
// checkout's identity row is written by the reconciler under different rules.
// The incarnation fences a recreated checkout: a row written for an earlier
// incarnation is never read as the new one's use.
//
//   - last_used_at: the newest selection or activation the lifecycle has
//     persisted, unix seconds.
//   - last_dirty_seen_at, dirty_fingerprint: the first idle-scan sample that saw
//     the checkout's current uncommitted state, so a deletion found again by a
//     later scan keeps the time it was first seen rather than counting as new.
const checkoutUseSchemaSQL = `
CREATE TABLE IF NOT EXISTS checkout_use (
	checkout_id        TEXT PRIMARY KEY REFERENCES checkouts(checkout_id) ON DELETE CASCADE,
	incarnation        TEXT NOT NULL,
	last_used_at       INTEGER NOT NULL DEFAULT 0,
	last_dirty_seen_at INTEGER NOT NULL DEFAULT 0,
	dirty_fingerprint  TEXT NOT NULL DEFAULT ''
) WITHOUT ROWID`

// createCheckoutUse is the schema step that adds checkout_use. Every checkout
// already registered counts as used at the upgrade: before this table, use was
// kept in memory only, so the store holds no older evidence, and treating the
// upgrade as a use keeps the guarantee the old in-memory floor gave (nothing is
// released within one idle interval of a start). INSERT OR IGNORE keeps the step
// idempotent when a killed upgrade runs it again.
func createCheckoutUse(tx *sql.Tx) error {
	if _, err := tx.Exec(checkoutUseSchemaSQL); err != nil {
		return err
	}
	_, err := tx.Exec(`
INSERT OR IGNORE INTO checkout_use (checkout_id, incarnation, last_used_at)
SELECT checkout_id, incarnation, CAST(strftime('%s', 'now') AS INTEGER) FROM checkouts`)
	return err
}

// CheckoutUse is one checkout's persisted use record.
type CheckoutUse struct {
	CheckoutID       string
	Incarnation      string
	LastUsedAt       int64 // unix seconds
	LastDirtySeenAt  int64 // unix seconds
	DirtyFingerprint string
}

// ListCheckoutUse returns every use record whose incarnation matches its
// checkout's current incarnation, keyed by checkout id. A record left by an
// earlier incarnation is not returned.
func (c *Catalog) ListCheckoutUse(ctx context.Context) (map[string]CheckoutUse, error) {
	rows, err := c.store.db.QueryContext(ctx, `
SELECT u.checkout_id, u.incarnation, u.last_used_at, u.last_dirty_seen_at, u.dirty_fingerprint
  FROM checkout_use u JOIN checkouts c
    ON c.checkout_id = u.checkout_id AND c.incarnation = u.incarnation`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]CheckoutUse{}
	for rows.Next() {
		var use CheckoutUse
		if err := rows.Scan(&use.CheckoutID, &use.Incarnation, &use.LastUsedAt, &use.LastDirtySeenAt, &use.DirtyFingerprint); err != nil {
			return nil, err
		}
		out[use.CheckoutID] = use
	}
	return out, rows.Err()
}

// RecordCheckoutUse persists last-use times, one row per checkout, in one
// write transaction. Times only move forward for the same incarnation, so a
// late or repeated write cannot make a checkout look idler than it is; a row
// left by an earlier incarnation is replaced. A checkout that is no longer
// registered is skipped. It returns how many rows it wrote.
func (c *Catalog) RecordCheckoutUse(ctx context.Context, uses map[string]int64) (int, error) {
	return c.recordCheckoutUse(ctx, uses, c.withTx)
}

// ErrWriterBusy reports a write that was not made because another write holds
// the store.
var ErrWriterBusy = errors.New("store_sqlite: another write holds the store")

// RecordCheckoutUseUnlessBusy is RecordCheckoutUse for a record that can wait:
// while another write holds the store it returns ErrWriterBusy at once. Queuing
// for its turn would make the copy of a committed base start over
// (withInitialCopyTx).
func (c *Catalog) RecordCheckoutUseUnlessBusy(ctx context.Context, uses map[string]int64) (int, error) {
	return c.recordCheckoutUse(ctx, uses, func(ctx context.Context, fn func(tx *sql.Tx) error) error {
		if !c.store.writeMu.TryLock() {
			return ErrWriterBusy
		}
		defer c.store.writeMu.Unlock()
		return c.txLocked(ctx, fn)
	})
}

func (c *Catalog) recordCheckoutUse(ctx context.Context, uses map[string]int64, withTx func(context.Context, func(tx *sql.Tx) error) error) (int, error) {
	if len(uses) == 0 {
		return 0, nil
	}
	ids := make([]string, 0, len(uses))
	for id := range uses {
		if err := requireCatalogID("checkout_id", id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	written := 0
	err := withTx(ctx, func(tx *sql.Tx) error {
		written = 0
		for _, id := range ids {
			result, err := tx.ExecContext(ctx, `
INSERT INTO checkout_use (checkout_id, incarnation, last_used_at)
SELECT checkout_id, incarnation, ? FROM checkouts WHERE checkout_id = ?
ON CONFLICT(checkout_id) DO UPDATE SET
	last_used_at = CASE WHEN checkout_use.incarnation = excluded.incarnation
		THEN MAX(checkout_use.last_used_at, excluded.last_used_at)
		ELSE excluded.last_used_at END,
	last_dirty_seen_at = CASE WHEN checkout_use.incarnation = excluded.incarnation
		THEN checkout_use.last_dirty_seen_at ELSE 0 END,
	dirty_fingerprint = CASE WHEN checkout_use.incarnation = excluded.incarnation
		THEN checkout_use.dirty_fingerprint ELSE '' END,
	incarnation = excluded.incarnation`, uses[id], id)
			if err != nil {
				return fmt.Errorf("record use of checkout %s: %w", id, err)
			}
			if n, err := result.RowsAffected(); err == nil && n > 0 {
				written++
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return written, nil
}

// RecordCheckoutDirtySeen persists the first time an idle scan saw a
// checkout's current uncommitted state, identified by fingerprint. A record of
// the same fingerprint keeps its earlier time; a new fingerprint replaces it.
func (c *Catalog) RecordCheckoutDirtySeen(ctx context.Context, checkoutID, fingerprint string, at int64) error {
	if err := requireCatalogID("checkout_id", checkoutID); err != nil {
		return err
	}
	return c.withTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
INSERT INTO checkout_use (checkout_id, incarnation, last_dirty_seen_at, dirty_fingerprint)
SELECT checkout_id, incarnation, ?, ? FROM checkouts WHERE checkout_id = ?
ON CONFLICT(checkout_id) DO UPDATE SET
	last_used_at = CASE WHEN checkout_use.incarnation = excluded.incarnation
		THEN checkout_use.last_used_at ELSE 0 END,
	last_dirty_seen_at = CASE WHEN checkout_use.incarnation = excluded.incarnation
		AND checkout_use.dirty_fingerprint = excluded.dirty_fingerprint
		THEN checkout_use.last_dirty_seen_at ELSE excluded.last_dirty_seen_at END,
	dirty_fingerprint = excluded.dirty_fingerprint,
	incarnation = excluded.incarnation`, at, fingerprint, checkoutID)
		return err
	})
}
