package store_sqlite

import (
	"context"
	"database/sql"

	"github.com/zzet/gortex/internal/graph"
)

// EvictBareOwnerMutableWithRestubs replaces generation zero under the same witness used to plan surviving callers.
func (s *Store) EvictBareOwnerMutableWithRestubs(ctx context.Context, expected BareOwnerTransition, witness PayloadInputRevision, batches [][]graph.EdgeReindex) (bool, error) {
	if expected.Phase != BareOwnerRebuilding || expected.OperatorRequired {
		return false, bareOwnerStale("mutable eviction requires the rebuilding owner")
	}
	return s.purgeRepoWithRestubsContext(ctx, expected.Graph.RepoPrefix, witness, batches, false, &expected)
}

func clearBareOwnerMutableRows(ctx context.Context, tx *sql.Tx, expected BareOwnerTransition) error {
	prefix := expected.Graph.RepoPrefix
	for _, column := range []string{"from_key", "to_key"} {
		if _, err := countEdgeWrite(tx.ExecContext(ctx, `DELETE FROM edges WHERE view_gen=0 AND `+column+` IN (SELECT key FROM symbol_ids WHERE text IN (SELECT id FROM nodes WHERE repo_prefix=? AND view_gen=0))`, prefix)); err != nil {
			return err
		}
	}
	if _, err := countNodeWrite(tx.ExecContext(ctx, `DELETE FROM nodes WHERE repo_prefix=? AND view_gen=0`, prefix)); err != nil {
		return err
	}
	if _, err := countSymbolFTSWrite(tx.ExecContext(ctx, deleteSymbolFTSForRepoSQL, 0, prefix)); err != nil {
		return err
	}
	if _, err := deleteContentFTSByOwnershipTx(tx, contentOwnerByRepo, 0, prefix); err != nil {
		return err
	}
	for _, sidecar := range viewGenSidecars {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+sidecar.table+` WHERE repo_prefix=? AND view_gen=0`, prefix); err != nil {
			return err
		}
	}
	// These mutable contract inputs and receipts live alongside immutable generation masks.
	for _, table := range []string{"generation_contract_work", "generation_contract_input_state", "generation_contract_boundary_receipt", "generation_contract_boundary_keys", "generation_contract_boundary_baseline"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE repo_prefix=? AND view_gen=0`, prefix); err != nil {
			return err
		}
	}
	// A repeated rebuild invalidates the previous receipt in the same commit as its payload.
	if _, err := tx.ExecContext(ctx, `UPDATE bare_owner_transitions SET mutable_receipt='' WHERE graph_id=?`, expected.Graph.GraphID); err != nil {
		return err
	}
	return nil
}
