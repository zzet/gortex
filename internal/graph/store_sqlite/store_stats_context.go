package store_sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/zzet/gortex/internal/graph"
)

func (s *Store) nodeCountContext(ctx context.Context) (int, error) {
	if w := s.effectiveWithdrawn(); w != nil {
		notIn, wArgs := w.notInSQL("repo_prefix")
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM nodes WHERE view_gen = ? AND `+notIn, append([]any{s.viewGen}, wArgs...)...).Scan(&n); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return 0, ctxErr
			}
			return 0, err
		}
		return n, ctx.Err()
	}
	stmt := s.stmtNodeCount
	if s.viewGen > baseViewGeneration {
		stmt = s.stmtGenerationNodeCount
	}
	var n int
	if err := stmt.QueryRowContext(ctx, s.viewGen).Scan(&n); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return n, nil
}

func (s *Store) edgeCountContext(ctx context.Context) (int, error) {
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeNotWithdrawnSQL("from_id", "to_id", "view_gen")
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM edges WHERE view_gen = ? AND `+edgePred, append([]any{s.viewGen}, wArgs...)...).Scan(&n); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return 0, ctxErr
			}
			return 0, err
		}
		return n, ctx.Err()
	}
	stmt := s.stmtEdgeCount
	if s.viewGen > baseViewGeneration {
		stmt = s.stmtGenerationEdgeCount
	}
	var n int
	if err := stmt.QueryRowContext(ctx, s.viewGen).Scan(&n); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return n, nil
}

// countsFromRowCountersContext reads both totals at the exact physical handle
// generation. Installation/seeding remains background work; unavailable
// counters use the original exact queries rather than stale index-state sums.
func (s *Store) countsFromRowCountersContext(ctx context.Context) (nodes, edges int, ok bool, err error) {
	if s.effectiveWithdrawn() != nil || !s.rowCountersReady.Load() {
		return 0, 0, false, nil
	}
	err = s.db.QueryRowContext(ctx, `SELECT nodes, edges FROM `+rowCountsTable+` WHERE view_gen = ?`, s.viewGen).Scan(&nodes, &edges)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, 0, false, ctxErr
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, true, nil
	}
	if isNoSuchTableErr(err) {
		s.rowCountersReady.Store(false)
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, err
	}
	return nodes, edges, true, nil
}

func (s *Store) scanStatsRowsContext(ctx context.Context, stmt *sql.Stmt, put func(string, int)) error {
	rows, err := stmt.QueryContext(ctx, s.viewGen)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var key string
		var n int
		if err := rows.Scan(&key, &n); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
		put(key, n)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return nil
}

// StatsContext returns an all-or-nothing histogram and totals under ctx.
// It never returns a partial GraphStats: a deadline or row error discards all
// accumulated fields so callers cannot render a short histogram as a real one.
func (s *Store) StatsContext(ctx context.Context) (graph.GraphStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return graph.GraphStats{}, err
	}
	st := graph.GraphStats{ByKind: map[string]int{}, ByLanguage: map[string]int{}}
	nodes, edges, ok, err := s.countsFromRowCountersContext(ctx)
	if err != nil {
		return graph.GraphStats{}, err
	}
	if !ok {
		if nodes, err = s.nodeCountContext(ctx); err != nil {
			return graph.GraphStats{}, err
		}
		if edges, err = s.edgeCountContext(ctx); err != nil {
			return graph.GraphStats{}, err
		}
	}
	st.TotalNodes, st.TotalEdges = nodes, edges
	if w := s.effectiveWithdrawn(); w != nil {
		notIn, wArgs := w.notInSQL("repo_prefix")
		qArgs := append([]any{s.viewGen}, wArgs...)
		scanFiltered := func(col string, put func(string, int)) error {
			rows, qErr := s.db.QueryContext(ctx, `SELECT `+col+`, COUNT(*) FROM nodes WHERE view_gen = ? AND `+notIn+` GROUP BY `+col, qArgs...)
			if qErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				return qErr
			}
			defer rows.Close()
			for rows.Next() {
				if err := ctx.Err(); err != nil {
					return err
				}
				var key string
				var n int
				if scanErr := rows.Scan(&key, &n); scanErr != nil {
					if ctxErr := ctx.Err(); ctxErr != nil {
						return ctxErr
					}
					return scanErr
				}
				put(key, n)
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return rows.Err()
		}
		if err := scanFiltered("kind", func(key string, n int) { st.ByKind[key] = n }); err != nil {
			return graph.GraphStats{}, err
		}
		if err := scanFiltered("language", func(key string, n int) { st.ByLanguage[key] = n }); err != nil {
			return graph.GraphStats{}, err
		}
		return st, ctx.Err()
	}
	if err := s.scanStatsRowsContext(ctx, s.stmtStatsByKind, func(key string, n int) { st.ByKind[key] = n }); err != nil {
		return graph.GraphStats{}, err
	}
	if err := s.scanStatsRowsContext(ctx, s.stmtStatsByLanguage, func(key string, n int) { st.ByLanguage[key] = n }); err != nil {
		return graph.GraphStats{}, err
	}
	if err := ctx.Err(); err != nil {
		return graph.GraphStats{}, err
	}
	return st, nil
}
