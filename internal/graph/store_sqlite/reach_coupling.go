package store_sqlite

import (
	"context"
	"database/sql"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// repoCouplingPageRows is how many rows one page of the whole-store coupling
// read returns.
const repoCouplingPageRows = 20000

const (
	// symbolReposSQL reads the key and the repository of the nodes that have
	// edges, by node id.
	symbolReposSQL = `
SELECT n.id, s.key, n.repo_prefix
FROM nodes n INDEXED BY nodes_by_generation
CROSS JOIN symbol_ids s ON s.text = n.id
WHERE n.view_gen = ? AND n.id > ? ORDER BY n.id LIMIT ?`

	// joinedSymbolsSQL reads which symbols the edges join, by source, in an index
	// that holds both keys.
	joinedSymbolsSQL = `
SELECT DISTINCT from_key, to_key FROM edges INDEXED BY edges_by_from_to
WHERE view_gen = ? AND (from_key, to_key) > (?, ?) ORDER BY from_key, to_key LIMIT ?`
)

// repoCouplingEndsSQL joins the IDs and the nodes of the two ends of an edge e.
// CROSS JOIN and the primary keys keep each of them one seek per edge under any
// statistics; the planner may otherwise read every node of the generation, as it
// did in the cross-repository candidate query.
const repoCouplingEndsSQL = `
CROSS JOIN symbol_ids sf ON sf.key = e.from_key
CROSS JOIN symbol_ids st ON st.key = e.to_key
CROSS JOIN nodes nf INDEXED BY ` + nodesPrimaryKeyIndexName + ` ON nf.id = sf.text AND nf.view_gen = e.view_gen
CROSS JOIN nodes nt INDEXED BY ` + nodesPrimaryKeyIndexName + ` ON nt.id = st.text AND nt.view_gen = e.view_gen`

// repoCouplingOwnLinkSQL holds for an edge whose two ends one repository owns,
// judged by their IDs: they share a plain leading "<prefix>/" segment. Nodes no
// repository owns have none, since their IDs start with a namespace such as
// "dep::". A repository's name may contain a slash itself, and then the segment
// does not tell "team/api" from "team/web", so it says nothing while the store
// has such a name. Every query looks for one again, by seeking from each name to
// the next.
const repoCouplingOwnLinkSQL = `(instr(sf.text, '/') > 1
       AND instr(substr(sf.text, 1, instr(sf.text, '/')), ':') = 0
       AND substr(st.text, 1, instr(sf.text, '/')) = substr(sf.text, 1, instr(sf.text, '/'))
       AND NOT EXISTS (WITH RECURSIVE ` + repoPrefixWalkSQL + `
            SELECT 1 FROM next_prefix WHERE instr(p, '/') > 0))`

// repoCouplingPairsForFilesSQL lists the repository pairs of the edges sited in
// a list of files or incident to their nodes. Those of one repository are
// skipped before the node joins; what joins two is kept in joined, which both
// parts of the result read. An unowned node with an edge into the frontier may
// have just gained its first one, so the repositories with edges into it are
// listed as coupled with it too.
//
// CROSS JOIN fixes the order of every join, from the files to their edges to
// the nodes, and every table is read by the index it names, or by row id. Left
// to the planner, the last part started at every node of the generation, 10 s
// for one file of a store with 377,000 nodes; and with the statistics of a store
// that was nearly empty when it was measured, it read every edge of the store
// for each unowned node, and once more for the files.
const repoCouplingPairsForFilesSQL = `
WITH frontier(id) AS (
  SELECT e.id FROM edges e` + edgesByFileHint + `
  WHERE e.file_key IN (SELECT key FROM edge_paths WHERE text IN (SELECT CAST(value AS TEXT) FROM json_each(?))) AND e.view_gen = ?
  UNION
  SELECT e.id FROM nodes n INDEXED BY nodes_by_file
  CROSS JOIN edges e` + edgesByFromHint + ` ON e.from_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = n.view_gen
  WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))
  UNION
  SELECT e.id FROM nodes n INDEXED BY nodes_by_file
  CROSS JOIN edges e` + edgesByToHint + ` ON e.to_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = n.view_gen
  WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))
),
joined(from_key, to_key, from_repo, to_repo) AS MATERIALIZED (
  SELECT e.from_key, e.to_key, nf.repo_prefix, nt.repo_prefix
  FROM frontier f CROSS JOIN edges e NOT INDEXED ON e.id = f.id` + repoCouplingEndsSQL + `
  WHERE e.view_gen = ? AND NOT ` + repoCouplingOwnLinkSQL + `
    AND nf.repo_prefix <> nt.repo_prefix
)
SELECT from_repo, to_repo FROM joined j
WHERE j.to_repo <> '' OR EXISTS (
      SELECT 1 FROM edges o` + edgesByFromHint + ` WHERE o.view_gen = ? AND o.from_key = j.to_key)
UNION
SELECT ni.repo_prefix, ''
FROM (SELECT DISTINCT from_key FROM joined WHERE from_repo = '') j
CROSS JOIN edges i` + edgesByToHint + ` ON i.to_key = j.from_key AND i.view_gen = ?
CROSS JOIN symbol_ids si ON si.key = i.from_key
CROSS JOIN nodes ni INDEXED BY ` + nodesPrimaryKeyIndexName + ` ON ni.id = si.text AND ni.view_gen = i.view_gen
WHERE ni.repo_prefix <> ''`

// repoCouplingFirstTwoSQL pairs the first two repositories of the store, in any
// generation, with the empty prefix. In a store with one repository only its
// edges with unowned nodes can make a pair, so this one covers them all, and no
// edge has to be read. It is reported whether or not such an edge exists: a
// second repository that is linked with an unowned node later then counts as
// coupled with the first, whose edges nobody has read.
const repoCouplingFirstTwoSQL = `
WITH RECURSIVE ` + repoPrefixWalkSQL + `
SELECT p, '' FROM next_prefix WHERE p IS NOT NULL LIMIT 2`

// RepoCouplingPairs reports which repositories the graph's edges join, so the
// reach index can tell which repositories a mutation of one may affect. An empty
// prefix stands for nodes no repository owns; such a target counts only when it
// has edges of its own, since only then can a path run through it from one
// repository into another.
//
// It reads the repository of every symbol and then the symbols every edge of the
// handle's generation joins, in pages that each take their own snapshot, so a
// long read holds back neither the WAL nor a connection of the interactive pool.
// It can miss what is written meanwhile: the mutation that wrote it reports it
// through RepoCouplingPairsForFiles, as it would beside a single snapshot. A
// store with one repository is answered without reading its edges.
func (s *Store) RepoCouplingPairs(ctx context.Context) ([][2]string, error) {
	return s.repoCouplingPairsPaged(ctx, repoCouplingPageRows)
}

func (s *Store) repoCouplingPairsPaged(ctx context.Context, pageRows int) ([][2]string, error) {
	db := s.WithReadContext(graph.WithBackgroundReadPool(ctx)).readPool()
	if first, err := repoCouplingPairs(ctx, db, repoCouplingFirstTwoSQL); err != nil || len(first) < 2 {
		return first, err
	}
	var last int64
	if err := db.QueryRowContext(ctx, `SELECT coalesce(max(key), 0) FROM symbol_ids`).Scan(&last); err != nil {
		return nil, err
	}

	// repoOf holds a number for the repository of each symbol, 0 for one that is
	// no node of this generation.
	var (
		repoOf  = make([]int32, last+1)
		names   = []string{""}
		numbers = make(map[string]int32)
	)
	for id, rows := "", pageRows; rows == pageRows; {
		var (
			key  int64
			repo string
			err  error
		)
		rows, err = scanPage(ctx, db, symbolReposSQL, []any{s.viewGen, id, pageRows}, []any{&id, &key, &repo}, func() {
			number, known := numbers[repo]
			if !known {
				number = int32(len(names))
				numbers[repo], names = number, append(names, repo)
			}
			if key <= last {
				repoOf[key] = number
			}
		})
		if err != nil {
			return nil, err
		}
	}

	var (
		joined  = make(map[[2]int32]struct{})
		sources = newKeySet(last)
		into    = make(map[int64][]int32) // the repositories with edges into a node nobody owns
	)
	for from, to, rows := int64(0), int64(0), pageRows; rows == pageRows; {
		var err error
		rows, err = scanPage(ctx, db, joinedSymbolsSQL, []any{s.viewGen, from, to, pageRows}, []any{&from, &to}, func() {
			if from > last || to > last {
				return
			}
			sources.add(from)
			source, target := repoOf[from], repoOf[to]
			switch {
			case source == target || source == 0 || target == 0:
			case names[target] != "":
				joined[[2]int32{source, target}] = struct{}{}
			case !slices.Contains(into[to], source):
				into[to] = append(into[to], source)
			}
		})
		if err != nil {
			return nil, err
		}
	}
	for target, repos := range into {
		if sources.has(target) {
			for _, source := range repos {
				joined[[2]int32{source, repoOf[target]}] = struct{}{}
			}
		}
	}
	pairs := make([][2]string, 0, len(joined))
	for pair := range joined {
		pairs = append(pairs, [2]string{names[pair[0]], names[pair[1]]})
	}
	return pairs, nil
}

// scanPage scans each row of a query into the targets, calls yield for it, and
// returns the number of rows.
func scanPage(ctx context.Context, db *sql.DB, query string, args, targets []any, yield func()) (int, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		if err := rows.Scan(targets...); err != nil {
			return 0, err
		}
		count++
		yield()
	}
	return count, rows.Err()
}

// RepoCouplingPairsForFiles is RepoCouplingPairs for the edges a mutation of
// the given files can have added or rebound.
func (s *Store) RepoCouplingPairsForFiles(ctx context.Context, files []string) ([][2]string, error) {
	scope, ok := projectionJSON(files)
	if !ok {
		return nil, nil
	}
	if first, err := repoCouplingPairs(ctx, s.db, repoCouplingFirstTwoSQL); err != nil || len(first) < 2 {
		return first, err
	}
	return repoCouplingPairs(ctx, s.db, repoCouplingPairsForFilesSQL, scope, s.viewGen, scope, scope, s.viewGen, s.viewGen, s.viewGen)
}

func repoCouplingPairs(ctx context.Context, db *sql.DB, query string, args ...any) ([][2]string, error) {
	rows, err := readIndexed(query, func(query string) (*sql.Rows, error) { return db.QueryContext(ctx, query, args...) })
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
