package store_sqlite

import "context"

// Recognize the original untagged withdrawal too. Tag each new observation
// so a Git probe outside the writer cannot clear a later report of loss.
const missingRefBlobs = "the object store no longer holds this view's blobs"
const missingRefBlobsPattern = missingRefBlobs + " #????????????????"
const missingRefBlobsSQL = `(state = 'unavailable' AND (reason = ? OR reason GLOB ?))`

// WithdrawRefSource never replaces an independent failure with a recoverable one.
func (c *Catalog) WithdrawRefSource(ctx context.Context, generationID int64) error {
	return c.execGuarded(ctx, "ref source snapshot", `
UPDATE generation_producer_completeness SET state = 'unavailable', reason = ? || ' #' || hex(randomblob(8))
 WHERE view_gen = ? AND producer = 'source.snapshot' AND (state = 'complete' OR `+missingRefBlobsSQL+`)`,
		missingRefBlobs, generationID, missingRefBlobs, missingRefBlobsPattern)
}

// RefSourceWithdrawal returns the guard for this ref's missing objects. An
// empty guard means a peer already restored the producer or the denial came
// from a lower layer. Neither case warrants a Git probe.
func (c *Catalog) RefSourceWithdrawal(ctx context.Context, generationID int64, treeOID string) (string, error) {
	var guard string
	err := c.store.db.QueryRowContext(ctx, `
SELECT CASE WHEN state = 'complete' THEN '' ELSE reason END FROM generation_producer_completeness
 WHERE view_gen = ? AND producer = 'source.snapshot' AND (state = 'complete' OR `+missingRefBlobsSQL+`)
   AND EXISTS (SELECT 1 FROM view_generations WHERE generation_id = view_gen AND owner_kind = 'ref_view' AND tree_oid = ?)`,
		generationID, missingRefBlobs, missingRefBlobsPattern, treeOID).Scan(&guard)
	return guard, err
}

// RestoreRefSource lifts only the withdrawal observed before verifying the tree.
func (c *Catalog) RestoreRefSource(ctx context.Context, generationID int64, guard string) error {
	return c.execGuarded(ctx, "ref source withdrawal", `
UPDATE generation_producer_completeness SET state = 'complete', reason = ''
 WHERE view_gen = ? AND producer = 'source.snapshot' AND reason = ? AND `+missingRefBlobsSQL,
		generationID, guard, missingRefBlobs, missingRefBlobsPattern)
}
