package store_sqlite

import (
	"database/sql"
	"iter"

	"github.com/zzet/gortex/internal/graph"
)

const dependencyModuleHighWaterSQL = `SELECT id FROM nodes
WHERE id >= 'dep::' AND id < 'dep:;' AND kind = ? AND view_gen = ?
ORDER BY id DESC LIMIT 1`

const dependencyModulePageSQL = `SELECT id, repo_prefix FROM nodes
WHERE id >= 'dep::' AND id < 'dep:;' AND id > ? AND id <= ? AND kind = ? AND view_gen = ?
ORDER BY id LIMIT ?`

// DependencyModuleIdentitiesSeq bounds both the initial probe and every page
// to the dependency ID namespace. Pages close before yielding to a resolver.
func (s *Store) DependencyModuleIdentitiesSeq() iter.Seq[graph.RepoNodeIdentity] {
	generation := s.viewGen
	return func(yield func(graph.RepoNodeIdentity) bool) {
		var high string
		err := s.db.QueryRow(dependencyModuleHighWaterSQL, graph.KindContract, generation).Scan(&high)
		if err == sql.ErrNoRows {
			return
		}
		if err != nil {
			panicOnFatal(err)
			return
		}
		after := ""
		for {
			rows, err := s.db.Query(dependencyModulePageSQL, after, high, graph.KindContract, generation, resolverProjectionPageSize)
			if err != nil {
				panicOnFatal(err)
				return
			}
			page := make([]graph.RepoNodeIdentity, 0, resolverProjectionPageSize)
			for rows.Next() {
				var node graph.RepoNodeIdentity
				if err := rows.Scan(&node.ID, &node.RepoPrefix); err != nil {
					_ = rows.Close()
					panicOnFatal(err)
					return
				}
				page = append(page, node)
			}
			rowErr := rows.Err()
			closeErr := rows.Close()
			if rowErr != nil {
				panicOnFatal(rowErr)
				return
			}
			if closeErr != nil {
				panicOnFatal(closeErr)
				return
			}
			for _, node := range page {
				if !yield(node) {
					return
				}
			}
			if len(page) < resolverProjectionPageSize {
				return
			}
			after = page[len(page)-1].ID
			if after == high {
				return
			}
		}
	}
}
