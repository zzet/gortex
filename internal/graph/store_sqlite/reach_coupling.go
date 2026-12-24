package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"github.com/zzet/gortex/internal/graph"
)

// repoCouplingPageEdges is how many edges one page of the whole-store coupling
// read visits.
const repoCouplingPageEdges = 20000

// repoCouplingPageEndSQL finds the last edge id of the page after an id, in
// the generation index alone.
const repoCouplingPageEndSQL = `
SELECT id FROM edges INDEXED BY edges_by_generation
WHERE view_gen = ? AND id > ? ORDER BY id LIMIT 1 OFFSET ?`

// repoCouplingPairsSQL lists the distinct (source, target) repository pairs an
// edge of one page, a range of edge ids, joins. An empty prefix stands for
// nodes no repository owns; such a target counts only when it has edges of its
// own, since only then can a path run through it from one repository into
// another. Edges of one repository are skipped before the node joins. The
// generation index names the page's rows in table order and skips those of
// every other generation.
const repoCouplingPairsSQL = `
SELECT DISTINCT nf.repo_prefix, nt.repo_prefix
FROM edges e INDEXED BY edges_by_generation` + repoCouplingEndsSQL + `
WHERE e.view_gen = ? AND e.id > ? AND e.id <= ?
  AND NOT ` + repoCouplingOwnLinkSQL + `
  AND nf.repo_prefix <> nt.repo_prefix
  AND (nt.repo_prefix <> '' OR EXISTS (
       SELECT 1 FROM edges o WHERE o.view_gen = e.view_gen AND o.from_id = e.to_id))`

// repoCouplingEndsSQL joins the two nodes of an edge e. CROSS JOIN and the
// primary key keep each of them one seek per edge under any statistics; the
// planner may otherwise read every node of the generation, as it did in the
// cross-repository candidate query.
const repoCouplingEndsSQL = `
CROSS JOIN nodes nf INDEXED BY ` + nodesPrimaryKeyIndexName + ` ON nf.id = e.from_id AND nf.view_gen = e.view_gen
CROSS JOIN nodes nt INDEXED BY ` + nodesPrimaryKeyIndexName + ` ON nt.id = e.to_id AND nt.view_gen = e.view_gen`

// repoCouplingOwnLinkSQL holds for an edge e whose two ends one repository
// owns, judged by their IDs: they share a plain leading "<prefix>/" segment.
// Nodes no repository owns have none, since their IDs start with a namespace
// such as "dep::". A repository's name may contain a slash itself, and then the
// segment does not tell "team/api" from "team/web", so it says nothing while
// the store has such a name. Every query looks for one again, by seeking from
// each name to the next.
const repoCouplingOwnLinkSQL = `(instr(e.from_id, '/') > 1
       AND instr(substr(e.from_id, 1, instr(e.from_id, '/')), ':') = 0
       AND substr(e.to_id, 1, instr(e.from_id, '/')) = substr(e.from_id, 1, instr(e.from_id, '/'))
       AND NOT EXISTS (WITH RECURSIVE ` + repoPrefixWalkSQL + `
            SELECT 1 FROM next_prefix WHERE instr(p, '/') > 0))`

// repoCouplingPairsForFilesSQL is repoCouplingPairsSQL over the edges sited in
// a list of files or incident to their nodes. Those of one repository are
// skipped before the node joins; what joins two is kept in joined, which both
// parts of the result read. An unowned node with an edge into the frontier may
// have just gained its first one, so the repositories with edges into it are
// listed as coupled with it too. CROSS JOIN fixes the order of every join, from
// the files to their edges to the nodes: left to the planner, the last part
// started at every node of the generation, 10 s for one file of a store with
// 377,000 nodes.
const repoCouplingPairsForFilesSQL = `
WITH frontier(id) AS (
  SELECT e.id FROM edges e
  WHERE e.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))
  UNION
  SELECT e.id FROM nodes n CROSS JOIN edges e ON e.from_id = n.id AND e.view_gen = n.view_gen
  WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))
  UNION
  SELECT e.id FROM nodes n CROSS JOIN edges e ON e.to_id = n.id AND e.view_gen = n.view_gen
  WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))
),
joined(from_id, to_id, from_repo, to_repo) AS MATERIALIZED (
  SELECT e.from_id, e.to_id, nf.repo_prefix, nt.repo_prefix
  FROM frontier f CROSS JOIN edges e ON e.id = f.id` + repoCouplingEndsSQL + `
  WHERE e.view_gen = ? AND NOT ` + repoCouplingOwnLinkSQL + `
    AND nf.repo_prefix <> nt.repo_prefix
)
SELECT from_repo, to_repo FROM joined j
WHERE j.to_repo <> '' OR EXISTS (SELECT 1 FROM edges o WHERE o.view_gen = ? AND o.from_id = j.to_id)
UNION
SELECT ni.repo_prefix, ''
FROM joined j
CROSS JOIN edges i ON i.to_id = j.from_id AND i.view_gen = ?
CROSS JOIN nodes ni INDEXED BY ` + nodesPrimaryKeyIndexName + ` ON ni.id = i.from_id AND ni.view_gen = i.view_gen
WHERE j.from_repo = '' AND ni.repo_prefix <> ''`

// repoCouplingReposSQL pairs every repository of one generation with itself.
const repoCouplingReposSQL = `SELECT p, p FROM (` + repoPrefixesSQL + `)`

// RepoCouplingPairs reports which repositories the graph's edges join, so the
// reach index can tell which repositories a mutation of one may affect. Each
// repository is also paired with itself, which makes one that nothing joins
// known. It reads every edge of the handle's generation, in pages that each take
// their own snapshot, so a long read holds back neither the WAL nor a connection
// of the interactive pool. Edge ids only grow: an edge written during the read is
// on a later page, or the mutation that wrote it reports it through
// RepoCouplingPairsForFiles, as it would beside a single snapshot.
//
// The edges of a store with one repository are not read. They can join it only
// with the nodes no repository owns, and that is reported whether or not they
// do: a second repository linked with such a node later then counts as coupled
// with the first.
func (s *Store) RepoCouplingPairs(ctx context.Context) ([][2]string, error) {
	return s.repoCouplingPairsPaged(ctx, repoCouplingPageEdges)
}

func (s *Store) repoCouplingPairsPaged(ctx context.Context, pageEdges int) ([][2]string, error) {
	db := s.WithReadContext(graph.WithBackgroundReadPool(ctx)).readPool()
	pairs, err := repoCouplingPairs(ctx, db, repoCouplingReposSQL, s.viewGen)
	if err != nil {
		return nil, err
	}
	if len(pairs) == 1 {
		return append(pairs, [2]string{pairs[0][0], ""}), nil
	}
	seen := make(map[[2]string]struct{})
	for after, last := int64(0), false; !last; {
		var end int64
		err := db.QueryRowContext(ctx, repoCouplingPageEndSQL, s.viewGen, after, pageEdges-1).Scan(&end)
		if errors.Is(err, sql.ErrNoRows) {
			end, last = math.MaxInt64, true
		} else if err != nil {
			return nil, err
		}
		page, err := repoCouplingPairs(ctx, db, repoCouplingPairsSQL, s.viewGen, after, end)
		if err != nil {
			return nil, err
		}
		for _, pair := range page {
			if _, dup := seen[pair]; !dup {
				seen[pair] = struct{}{}
				pairs = append(pairs, pair)
			}
		}
		after = end
	}
	return pairs, nil
}

// RepoCouplingPairsForFiles is RepoCouplingPairs for the edges a mutation of
// the given files can have added or rebound, without the pairs of a repository
// with itself.
func (s *Store) RepoCouplingPairsForFiles(ctx context.Context, files []string) ([][2]string, error) {
	scope, ok := projectionJSON(files)
	if !ok {
		return nil, nil
	}
	return repoCouplingPairs(ctx, s.db, repoCouplingPairsForFilesSQL, scope, scope, scope, s.viewGen, s.viewGen, s.viewGen)
}

func repoCouplingPairs(ctx context.Context, db *sql.DB, query string, args ...any) ([][2]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pairs [][2]string
	for rows.Next() {
		var pair [2]string
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			return nil, err
		}
		pairs = append(pairs, pair)
	}
	return pairs, rows.Err()
}

// NodeReadsDetached reports that reads stay consistent without ResolveMutex:
// each one runs on its own SQLite snapshot and returns decoded copies, never
// the rows a resolver pass is rewriting.
func (s *Store) NodeReadsDetached() bool {
	return true
}
