package store_sqlite

import (
	"database/sql"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

var _ graph.SemanticNodeStampWriter = (*Store)(nil)

const (
	semanticNodeStampParamsPerRow = 4
	// Four values per row plus one trailing generation binding; 240 rows use
	// 961 host parameters, leaving headroom below SQLite's conservative
	// 999-variable limit.
	semanticNodeStampChunkSize = 240
)

// semanticNodeStampMatchTableSQL holds one chunk's stamps joined to the nodes
// they reach, on the writer connection. The update reads it by primary key.
// A CTE would do the same job in one statement, but its correlated lookup is a
// scan of the chunk per updated node, and comparing TEXT ids that way made the
// whole path slower than the UPDATE ... FROM it replaces.
const semanticNodeStampMatchTableSQL = `CREATE TEMP TABLE IF NOT EXISTS semantic_node_stamp_matches (
	node_id         TEXT PRIMARY KEY,
	semantic_type   TEXT,
	return_type     TEXT,
	semantic_source TEXT,
	enriched        INTEGER NOT NULL,
	changed         INTEGER NOT NULL
) WITHOUT ROWID`

const (
	semanticNodeStampClearSQL    = `DELETE FROM temp.semantic_node_stamp_matches`
	semanticNodeStampEnrichedSQL = `SELECT COUNT(*) FROM temp.semantic_node_stamp_matches WHERE enriched`
	// semanticNodeStampUpdateSQL binds the generation. It reaches nodes only
	// through the (id, view_gen) primary key, for the ids the chunk changes.
	semanticNodeStampUpdateSQL = `UPDATE ` + nodesByIDSource + `
SET (semantic_type, return_type, semantic_source) = (
	SELECT m.semantic_type, m.return_type, m.semantic_source
	FROM temp.semantic_node_stamp_matches AS m
	WHERE m.node_id = nodes.id
)
WHERE id IN (SELECT node_id FROM temp.semantic_node_stamp_matches WHERE changed)
  AND view_gen = ?`
)

type semanticNodeStampStats struct {
	enriched    int
	changedRows int
	statements  int
}

// PersistSemanticNodeStamps applies compiler-derived type stamps without
// fetching or rewriting complete node rows. Its return value preserves the
// provider coverage contract: existing nodes with a non-empty SemanticType are
// counted even when their persisted value was already identical.
func (s *Store) PersistSemanticNodeStamps(stamps []graph.SemanticNodeStamp) int {
	stats, err := s.persistSemanticNodeStamps(stamps)
	if err != nil {
		panicOnFatal(err)
		return 0
	}
	return stats.enriched
}

func (s *Store) persistSemanticNodeStamps(stamps []graph.SemanticNodeStamp) (semanticNodeStampStats, error) {
	var stats semanticNodeStampStats
	if len(stamps) == 0 {
		return stats, nil
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	for txStart := 0; txStart < len(stamps); txStart += reindexChunkSize {
		txEnd := minInt(txStart+reindexChunkSize, len(stamps))
		tx, err := s.beginWrite()
		if err != nil {
			return stats, err
		}
		if _, err := tx.Exec(semanticNodeStampMatchTableSQL); err != nil {
			_ = tx.Rollback()
			return stats, err
		}
		txEnriched := 0
		txChanged := 0
		for start := txStart; start < txEnd; start += semanticNodeStampChunkSize {
			end := minInt(start+semanticNodeStampChunkSize, txEnd)
			matchQuery, args := semanticNodeStampMatchStatement(s.viewGen, stamps[start:end])
			if len(args) == 0 {
				continue
			}
			enriched, changed, err := applySemanticNodeStampChunk(tx, s.viewGen, matchQuery, args)
			// One coverage read and one update per chunk; filling and
			// clearing the match table ride with the update.
			stats.statements += 2
			if err != nil {
				_ = tx.Rollback()
				return stats, err
			}
			txEnriched += enriched
			txChanged += changed
		}

		invalidatedAnalysis := false
		if txChanged > 0 && s.analysisGenerationPresent {
			if err := s.invalidateAnalysisViewTx(tx); err != nil {
				_ = tx.Rollback()
				return stats, err
			}
			invalidatedAnalysis = true
		}
		if err := tx.Commit(); err != nil {
			return stats, err
		}
		stats.enriched += txEnriched
		stats.changedRows += txChanged
		if invalidatedAnalysis {
			s.analysisGenerationPresent = s.analysisLatchRemaining
		}
		s.finishAnalysisMutationLocked(txChanged > 0)
	}
	return stats, nil
}

// applySemanticNodeStampChunk fills the match table with one chunk, counts the
// chunk's coverage, applies its changes and clears the table again, returning
// its pages (writer_temp_scratch.go). On error the caller rolls tx back, which
// also discards anything staged.
func applySemanticNodeStampChunk(tx *sql.Tx, viewGen int64, matchQuery string, args []any) (enriched, changed int, err error) {
	if _, err := tx.Exec(matchQuery, args...); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRow(semanticNodeStampEnrichedSQL).Scan(&enriched); err != nil {
		return 0, 0, err
	}
	result, err := countNodeWrite(tx.Exec(semanticNodeStampUpdateSQL, viewGen))
	if err != nil {
		return 0, 0, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, 0, err
	}
	if err := clearTempScratch(tx, semanticNodeStampClearSQL); err != nil {
		return 0, 0, err
	}
	return enriched, int(affected), nil
}

// semanticNodeStampMatchStatement fills the match table from one chunk: every
// stamp whose node exists in the generation, with the values the update
// writes, whether it counts toward coverage (a non-empty SemanticType), and
// whether it changes the row. Empty type fields preserve their columns;
// semantic_source changes only when at least one type is set.
//
// The VALUES rows drive (CROSS JOIN) and each probes the (id, view_gen)
// primary key once. A plain join or UPDATE ... FROM was reordered under empty
// or stale sqlite_stat1 to scan nodes_by_generation (view_gen=?), every node of
// the generation, once per chunk. Coverage and the update both read the rows
// this statement matched in the writing handle's generation, so a count can
// never report coverage the update did not reach.
func semanticNodeStampMatchStatement(viewGen int64, stamps []graph.SemanticNodeStamp) (string, []any) {
	updates := make([]graph.SemanticNodeStamp, 0, len(stamps))
	positions := make(map[string]int, len(stamps))
	for _, stamp := range stamps {
		if stamp.NodeID == "" || (stamp.SemanticType == "" && stamp.ReturnType == "") {
			continue
		}
		if pos, ok := positions[stamp.NodeID]; ok {
			updates[pos] = stamp
			continue
		}
		positions[stamp.NodeID] = len(updates)
		updates = append(updates, stamp)
	}
	if len(updates) == 0 {
		return "", nil
	}

	var values strings.Builder
	values.Grow(len(updates) * len("(?,?,?,?),"))
	args := make([]any, 0, len(updates)*semanticNodeStampParamsPerRow+1)
	for i, stamp := range updates {
		if i > 0 {
			values.WriteByte(',')
		}
		values.WriteString("(?,?,?,?)")
		args = append(args, stamp.NodeID, stamp.SemanticType, stamp.ReturnType, stamp.SemanticSource)
	}
	args = append(args, viewGen)

	query := `WITH updates(node_id, semantic_type, return_type, semantic_source) AS (VALUES ` + values.String() + `)
INSERT INTO temp.semantic_node_stamp_matches(node_id, semantic_type, return_type, semantic_source, enriched, changed)
SELECT u.node_id,
	CASE WHEN u.semantic_type <> '' THEN u.semantic_type ELSE n.semantic_type END,
	CASE WHEN u.return_type <> '' THEN u.return_type ELSE n.return_type END,
	u.semantic_source,
	u.semantic_type <> '',
	(u.semantic_type <> '' AND n.semantic_type IS NOT u.semantic_type)
		OR (u.return_type <> '' AND n.return_type IS NOT u.return_type)
		OR n.semantic_source IS NOT u.semantic_source
FROM updates AS u
CROSS JOIN nodes AS n INDEXED BY ` + nodesPrimaryKeyIndexName + `
  ON n.id = u.node_id AND n.view_gen = ?`
	return query, args
}
