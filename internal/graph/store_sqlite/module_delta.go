package store_sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/zzet/gortex/internal/graph"
)

// ImportWriteRevision is a conservative invalidation token for cached lists
// of candidate import IDs. It covers all repositories and views on this store.
func (s *Store) ImportWriteRevision() uint64 { return s.importWrites.Load() }

func (s *Store) noteImportWrites(nodes []*graph.Node) {
	for _, node := range nodes {
		if node != nil && node.Kind == graph.KindImport {
			s.importWrites.Add(1)
			return
		}
	}
}

// ReplaceModuleVersion moves a single manifest-owned module and its verified
// incoming references in the same transaction. A changed frontier rolls back.
func (s *Store) ReplaceModuleVersion(old string, next *graph.Node, moves []graph.EdgeReindex) error {
	if next == nil || next.ID == "" || next.Kind != graph.KindModule || old == "" || old == next.ID || next.FilePath == "" || len(moves) == 0 {
		return errors.New("invalid module replacement")
	}
	for _, m := range moves {
		if m.Edge == nil || m.Edge.Kind != graph.EdgeDependsOnModule || m.OldTo != old || m.Edge.To != next.ID || m.OldFrom != m.Edge.From {
			return errors.New("invalid module reference")
		}
	}
	var moved appliedMoves
	_, err := s.addBatchAfterContext(context.Background(), []*graph.Node{next}, nil, "", &batchPrelude{
		write: func(ctx context.Context, tx *sql.Tx) error {
			var err error
			moved, err = s.moveEdgesTx(ctx, tx, moves)
			if err != nil {
				return err
			}
			result, err := countNodeWrite(tx.ExecContext(ctx, `DELETE FROM nodes WHERE id=? AND kind=? AND file_path=? AND view_gen=?
 AND NOT EXISTS (SELECT 1 FROM nodes WHERE id=? AND view_gen=?)
 AND NOT EXISTS (SELECT 1 FROM edges WHERE view_gen=? AND from_key=(SELECT key FROM symbol_ids WHERE text=?))
 AND NOT EXISTS (SELECT 1 FROM edges WHERE view_gen=? AND to_key=(SELECT key FROM symbol_ids WHERE text=?))`, old, string(graph.KindModule), next.FilePath, s.viewGen, next.ID, s.viewGen, s.viewGen, old, s.viewGen, old))
			if err != nil {
				return err
			}
			if count, err := result.RowsAffected(); err != nil || count != 1 {
				return errors.New("module replacement frontier changed")
			}
			return nil
		},
		committed: func() {
			s.finishMovesLocked(moves, moved)
			delta := newSQLiteMutationReceiptAccumulator()
			recordSQLiteEvictedNode(delta, old, string(graph.KindModule), next.Name, next.QualName, next.FilePath)
			s.mergeMutationReceiptLocked(delta)
		},
	})
	return err
}
