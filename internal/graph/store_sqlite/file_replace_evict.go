package store_sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// FileReplacement is the new content of a set of files.
type FileReplacement struct {
	// Paths are the files. NodeIDs names further prior nodes to evict with
	// them, and LegacyPaths other spellings their edges were recorded under.
	Paths, NodeIDs, LegacyPaths []string
	// Nodes and Edges are what AddBatch would be given: the files' own rows
	// and every incoming edge that must survive.
	Nodes []*graph.Node
	Edges []*graph.Edge
	// Keep lists those of Edges that enter the files from outside and are
	// known unchanged. Each must target one of Nodes.
	Keep []*graph.Edge
	// Moves take references from other files off nodes that do not come back,
	// before the eviction would delete them.
	Moves []graph.EdgeReindex
	// ClearAliasFence clears FenceRepo's TS alias digest in the same
	// transaction. It is explicit because a single-repo prefix is "".
	ClearAliasFence bool
	FenceRepo       string
	// Target is a file whose committed node change the caller wants reported.
	Target string
}

// ReplaceFiles evicts files and writes their new rows in one transaction, so
// no reader, failed write or crash finds a file without its rows, or with part
// of them. The kept incoming edges are left in place.
//
// A refused eviction that carries the alias fence returns its error; any other
// storage failure panics, as AddBatch does. Either way nothing was written.
func (s *Store) ReplaceFiles(next FileReplacement) (targetChanged bool, err error) {
	paths := uniqueEvictPaths(next.Paths)
	pathsJSON, ok := projectionJSON(paths)
	if len(paths) == 0 || !ok || !slices.ContainsFunc(next.Nodes, func(n *graph.Node) bool {
		return n != nil && n.ID != "" && !graph.IsProxyNode(n)
	}) {
		return false, errors.New("store_sqlite: a file replacement needs files and their nodes")
	}
	var (
		done    eviction
		moved   appliedMoves
		evicted bool
	)
	stats, err := s.addBatchAfterContext(context.Background(), next.Nodes, next.Edges, next.Target, &batchPrelude{
		write: func(ctx context.Context, tx *sql.Tx) error {
			var err error
			if moved, err = s.moveEdgesTx(ctx, tx, next.Moves); err != nil {
				return err
			}
			done, err = s.evictTx(ctx, tx, evictFilesPredicate, pathsJSON, evictThisGeneration, next.ClearAliasFence, next.FenceRepo, next)
			evicted = err == nil
			return err
		},
		committed: func() {
			s.finishMovesLocked(next.Moves, moved)
			s.finishEvictionLocked(done)
		},
	})
	if err != nil && (evicted || !next.ClearAliasFence) {
		panicOnFatal(err)
	}
	return stats.targetNodeChanged, err
}

// appliedMoves is what a committed set of edge moves still has to publish.
type appliedMoves struct {
	stats   sqliteReindexSetStats
	receipt *sqliteReindexReceipt
}

// moveEdgesTx is ReindexEdges inside a caller's transaction that itself
// changes nodes, and so invalidates the analysis on its own.
func (s *Store) moveEdgesTx(ctx context.Context, tx *sql.Tx, moves []graph.EdgeReindex) (done appliedMoves, err error) {
	mutations, err := sqliteReindexMutations(moves)
	if err != nil || len(mutations) == 0 {
		return done, err
	}
	limit := s.sqliteBatchVariableLimitLocked() // cached: the batch probed it before its transaction
	done.receipt = s.prepareSQLiteReindexReceiptTx(tx, moves)
	done.stats, err = s.applySQLiteReindexSetTx(ctx, tx, mutations, &limit, done.receipt, true)
	return done, err
}

func (s *Store) finishMovesLocked(moves []graph.EdgeReindex, done appliedMoves) {
	if done.stats.updatedRows+done.stats.deletedRows+done.stats.insertedRows == 0 {
		return
	}
	for _, m := range moves {
		if m.Edge != nil && graph.IsUnresolvedTarget(m.Edge.To) {
			s.unresolvedInserts.Add(1)
		}
	}
	noteReindexWrites(done.stats)
	s.noteEdgeEndpointRewriteLocked(true)
	s.publishSQLiteReindexReceiptLocked(done.receipt)
}

// removeDetachedEdgesTx removes the edges recorded in the files whose source
// is no node of theirs: a dataflow edge keyed from a call's placeholder, or
// from the stub the placeholder was moved to. The eviction goes by node and so
// misses them.
func (s *Store) removeDetachedEdgesTx(ctx context.Context, tx *sql.Tx, paths []string) (int, error) {
	pathsJSON, ok := projectionJSON(paths)
	if !ok {
		return 0, errors.New("store_sqlite: invalid replacement paths")
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, from_id FROM edges WHERE file_path IN (SELECT value FROM json_each(?)) AND +view_gen = ?`, pathsJSON, s.viewGen)
	if err != nil {
		return 0, err
	}
	defer rows.Close() //nolint:errcheck // closed explicitly below on success
	var doomed []int64
	for rows.Next() {
		var id int64
		var from string
		if err := rows.Scan(&id, &from); err != nil {
			return 0, err
		}
		if strings.Contains(from, graph.UnresolvedMarker) || graph.IsStub(from) {
			doomed = append(doomed, id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(doomed) == 0 {
		return 0, err
	}
	result, err := execJSON(ctx, tx, `DELETE FROM edges WHERE id IN (SELECT value FROM json_each(?))`, doomed)
	if err != nil {
		return 0, err
	}
	return countedRows(countEdgeWrite(result, nil))
}

func execJSON(ctx context.Context, tx *sql.Tx, query string, payload any, args ...any) (sql.Result, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return tx.ExecContext(ctx, query, append([]any{string(raw)}, args...)...)
}

func countedRows(result sql.Result, err error) (int, error) {
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}
